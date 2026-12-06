package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func fullBoardToolSet() map[string]bool {
	return map[string]bool{
		"music_settings":        true,
		"notes":                 true,
		"set_led_strip":         true,
		"ringing_alarm":         true,
		"set_alarm":             true,
		"set_timer":             true,
		"schedule":              true,
		"list_schedule":         true,
		"cancel_scheduled":      true,
		"acknowledge_reminders": true,
		"save_to_memory":        true,
		"get_weather":           true,
		"switch_profile":        true,
		"device_info":           true,
		"end_session":           true,
		"answer_agent":          true,
	}
}

func TestGroupedToolDeclarations_AllAvailable(t *testing.T) {
	avail := toolAvail{
		musicTools: true,
		btTool:     true,
		boardTools: fullBoardToolSet(),
	}
	decls, covered := groupedToolDeclarations(avail)
	if len(decls) != 3 {
		t.Fatalf("got %d grouped declarations, want 3", len(decls))
	}

	byName := map[string]map[string]any{}
	for _, d := range decls {
		name := d["name"].(string)
		byName[name] = d
		params := d["parameters"].(map[string]any)
		if params["type"] != "OBJECT" {
			t.Errorf("%s parameters.type = %v, want OBJECT", name, params["type"])
		}
		req := params["required"].([]string)
		if !slices.Equal(req, []string{"action"}) {
			t.Errorf("%s required = %v, want [action]", name, req)
		}
		props := params["properties"].(map[string]any)
		for pk, pv := range props {
			pm := pv.(map[string]any)
			typ, _ := pm["type"].(string)
			if typ == "OBJECT" || typ == "ARRAY" {
				t.Errorf("%s property %s has nested type %s", name, pk, typ)
			}
		}
	}

	wantMusicActions := []string{"play", "pause", "resume", "stop", "next", "previous", "output", "status", "settings"}
	gotMusicActions := byName["music"]["parameters"].(map[string]any)["properties"].(map[string]any)["action"].(map[string]any)["enum"].([]string)
	if !slices.Equal(gotMusicActions, wantMusicActions) {
		t.Errorf("music actions = %v, want %v", gotMusicActions, wantMusicActions)
	}

	wantDeviceActions := []string{"volume", "led", "info", "bluetooth_status", "bluetooth_scan", "bluetooth_connect", "bluetooth_disconnect"}
	gotDeviceActions := byName["device"]["parameters"].(map[string]any)["properties"].(map[string]any)["action"].(map[string]any)["enum"].([]string)
	if !slices.Equal(gotDeviceActions, wantDeviceActions) {
		t.Errorf("device actions = %v, want %v", gotDeviceActions, wantDeviceActions)
	}

	wantSchedActions := []string{"alarm", "timer", "reminder", "list", "cancel", "stop_ringing", "snooze", "heard"}
	gotSchedActions := byName["schedule"]["parameters"].(map[string]any)["properties"].(map[string]any)["action"].(map[string]any)["enum"].([]string)
	if !slices.Equal(gotSchedActions, wantSchedActions) {
		t.Errorf("schedule actions = %v, want %v", gotSchedActions, wantSchedActions)
	}

	for _, tool := range []string{"play", "playback", "music_output", "music_status", "music_settings",
		"volume", "set_led_strip", "device_info", "bluetooth",
		"set_alarm", "set_timer", "schedule", "list_schedule", "cancel_scheduled", "ringing_alarm", "acknowledge_reminders"} {
		if !covered[tool] {
			t.Errorf("expected %q to be in covered set", tool)
		}
	}
	for _, tool := range []string{"notes", "get_weather", "switch_profile", "end_session", "answer_agent"} {
		if covered[tool] {
			t.Errorf("did not expect %q to be covered", tool)
		}
	}
}

func TestGroupedToolDeclarations_PartialAvailability(t *testing.T) {
	// Only board device_info and set_alarm, no musicTools, no btTool.
	avail := toolAvail{
		musicTools: false,
		btTool:     false,
		boardTools: map[string]bool{
			"device_info": true,
			"set_alarm":   true,
		},
	}
	decls, covered := groupedToolDeclarations(avail)
	if len(decls) != 2 {
		t.Fatalf("got %d declarations, want 2 (music omitted)", len(decls))
	}
	if decls[0]["name"] != "device" || decls[1]["name"] != "schedule" {
		t.Fatalf("unexpected declaration names: %v, %v", decls[0]["name"], decls[1]["name"])
	}
	devActions := decls[0]["parameters"].(map[string]any)["properties"].(map[string]any)["action"].(map[string]any)["enum"].([]string)
	if !slices.Equal(devActions, []string{"info"}) {
		t.Errorf("device actions = %v, want [info]", devActions)
	}
	schedActions := decls[1]["parameters"].(map[string]any)["properties"].(map[string]any)["action"].(map[string]any)["enum"].([]string)
	if !slices.Equal(schedActions, []string{"alarm"}) {
		t.Errorf("schedule actions = %v, want [alarm]", schedActions)
	}
	if !covered["device_info"] || !covered["set_alarm"] || covered["play"] || covered["bluetooth"] {
		t.Errorf("unexpected covered set: %v", covered)
	}
}

func TestDecodeGroupedCall(t *testing.T) {
	avail := toolAvail{
		musicTools: true,
		btTool:     true,
		boardTools: fullBoardToolSet(),
	}

	tests := []struct {
		name     string
		group    string
		args     string
		wantTool string
		wantArgs map[string]any
		wantErr  string
	}{
		{
			name:     "schedule alarm",
			group:    "schedule",
			args:     `{"action":"alarm","hour":7,"minute":0,"days":"weekdays"}`,
			wantTool: "set_alarm",
			wantArgs: map[string]any{"hour": float64(7), "minute": float64(0), "days": "weekdays"},
		},
		{
			name:     "schedule snooze",
			group:    "schedule",
			args:     `{"action":"snooze"}`,
			wantTool: "ringing_alarm",
			wantArgs: map[string]any{"action": "snooze"},
		},
		{
			name:     "schedule stop_ringing",
			group:    "schedule",
			args:     `{"action":"stop_ringing"}`,
			wantTool: "ringing_alarm",
			wantArgs: map[string]any{"action": "stop"},
		},
		{
			name:     "schedule timer",
			group:    "schedule",
			args:     `{"action":"timer","seconds":300,"label":"tea"}`,
			wantTool: "set_timer",
			wantArgs: map[string]any{"seconds": float64(300), "label": "tea"},
		},
		{
			name:     "schedule reminder",
			group:    "schedule",
			args:     `{"action":"reminder","text":"call mom","in_minutes":15,"kind":"reminder"}`,
			wantTool: "schedule",
			wantArgs: map[string]any{"text": "call mom", "in_minutes": float64(15), "kind": "reminder"},
		},
		{
			name:     "schedule list",
			group:    "schedule",
			args:     `{"action":"list"}`,
			wantTool: "list_schedule",
			wantArgs: map[string]any{},
		},
		{
			name:     "schedule cancel",
			group:    "schedule",
			args:     `{"action":"cancel","kind":"alarm","id":2}`,
			wantTool: "cancel_scheduled",
			wantArgs: map[string]any{"kind": "alarm", "id": float64(2)},
		},
		{
			name:     "schedule heard",
			group:    "schedule",
			args:     `{"action":"heard"}`,
			wantTool: "acknowledge_reminders",
			wantArgs: map[string]any{},
		},
		{
			name:     "device led with zero channel",
			group:    "device",
			args:     `{"action":"led","r":255,"g":0,"b":128}`,
			wantTool: "set_led_strip",
			wantArgs: map[string]any{"r": float64(255), "g": float64(0), "b": float64(128)},
		},
		{
			name:     "device volume zero",
			group:    "device",
			args:     `{"action":"volume","level":0}`,
			wantTool: "volume",
			wantArgs: map[string]any{"level": float64(0)},
		},
		{
			name:     "device info",
			group:    "device",
			args:     `{"action":"info"}`,
			wantTool: "device_info",
			wantArgs: map[string]any{},
		},
		{
			name:     "device bluetooth_connect",
			group:    "device",
			args:     `{"action":"bluetooth_connect","device":"tribit"}`,
			wantTool: "bluetooth",
			wantArgs: map[string]any{"action": "connect", "device": "tribit"},
		},
		{
			name:     "device bluetooth_disconnect",
			group:    "device",
			args:     `{"action":"bluetooth_disconnect"}`,
			wantTool: "bluetooth",
			wantArgs: map[string]any{"action": "disconnect"},
		},
		{
			name:     "music play",
			group:    "music",
			args:     `{"action":"play","query":"lofi beats","when":"next","level":50}`,
			wantTool: "play",
			wantArgs: map[string]any{"query": "lofi beats", "when": "next"},
		},
		{
			name:     "music pause",
			group:    "music",
			args:     `{"action":"pause"}`,
			wantTool: "playback",
			wantArgs: map[string]any{"action": "pause"},
		},
		{
			name:     "music output",
			group:    "music",
			args:     `{"action":"output","target":"living room"}`,
			wantTool: "music_output",
			wantArgs: map[string]any{"target": "living room"},
		},
		{
			name:     "music status",
			group:    "music",
			args:     `{"action":"status"}`,
			wantTool: "music_status",
			wantArgs: map[string]any{},
		},
		{
			name:     "music settings",
			group:    "music",
			args:     `{"action":"settings","autoplay":"off"}`,
			wantTool: "music_settings",
			wantArgs: map[string]any{"autoplay": "off"},
		},
		{
			name:    "missing action",
			group:   "music",
			args:    `{}`,
			wantErr: "action is required",
		},
		{
			name:    "unknown action",
			group:   "music",
			args:    `{"action":"shuffle"}`,
			wantErr: `unknown music action "shuffle"`,
		},
		{
			name:    "missing required query",
			group:   "music",
			args:    `{"action":"play"}`,
			wantErr: "music play requires query",
		},
		{
			name:    "missing required led channel",
			group:   "device",
			args:    `{"action":"led","r":10,"g":20}`,
			wantErr: "device led requires b",
		},
		{
			name:    "missing required bluetooth device",
			group:   "device",
			args:    `{"action":"bluetooth_connect"}`,
			wantErr: "device bluetooth_connect requires device",
		},
		{
			name:    "missing required alarm minute",
			group:   "schedule",
			args:    `{"action":"alarm","hour":7}`,
			wantErr: "schedule alarm requires minute",
		},
		{
			name:    "invalid cancel kind",
			group:   "schedule",
			args:    `{"action":"cancel","kind":"action","id":1}`,
			wantErr: "kind must be one of: alarm, reminder",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dec, errMsg := decodeGroupedCall(tc.group, json.RawMessage(tc.args), avail)
			if tc.wantErr != "" {
				if !strings.Contains(errMsg, tc.wantErr) {
					t.Fatalf("errMsg = %q, want substring %q", errMsg, tc.wantErr)
				}
				return
			}
			if errMsg != "" {
				t.Fatalf("unexpected error: %s", errMsg)
			}
			if dec.Tool != tc.wantTool {
				t.Errorf("tool = %q, want %q", dec.Tool, tc.wantTool)
			}
			var gotArgs map[string]any
			if err := json.Unmarshal(dec.Args, &gotArgs); err != nil {
				t.Fatalf("unmarshal dec.Args: %v", err)
			}
			if len(gotArgs) != len(tc.wantArgs) {
				t.Fatalf("args = %v, want %v", gotArgs, tc.wantArgs)
			}
			for k, wv := range tc.wantArgs {
				if gotArgs[k] != wv {
					t.Errorf("arg %s = %v (%T), want %v (%T)", k, gotArgs[k], gotArgs[k], wv, wv)
				}
			}
		})
	}
}

func TestDecodeGroupedCall_UnavailableAction(t *testing.T) {
	avail := toolAvail{
		musicTools: false,
		btTool:     false,
		boardTools: map[string]bool{"device_info": true},
	}
	_, errMsg := decodeGroupedCall("device", json.RawMessage(`{"action":"bluetooth_status"}`), avail)
	if !strings.Contains(errMsg, "not available") {
		t.Fatalf("errMsg = %q, want 'not available'", errMsg)
	}
}

func loadWaveshareBoardSetup(t *testing.T) map[string]any {
	t.Helper()
	p := filepath.Join("..", "..", "..", "..", "waveshare", "components", "tool_registry", "schema", "gemini_skills_schema.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		// Fallback to minimal declarations if waveshare sibling repo is unavailable.
		var decls []any
		for _, name := range []string{
			"play", "playback", "volume", "music_settings", "music_output", "notes",
			"set_led_strip", "ringing_alarm", "set_alarm", "set_timer", "schedule",
			"list_schedule", "cancel_scheduled", "acknowledge_reminders", "save_to_memory",
			"get_weather", "switch_profile", "music_status", "device_info", "end_session", "answer_agent",
		} {
			decls = append(decls, map[string]any{"name": name, "parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}})
		}
		return map[string]any{
			"model": "models/gemini-test-live",
			"tools": []any{map[string]any{"functionDeclarations": decls}},
		}
	}
	var decls []any
	if err := json.Unmarshal(raw, &decls); err != nil {
		t.Fatalf("unmarshal waveshare schema: %v", err)
	}
	return map[string]any{
		"model": "models/gemini-test-live",
		"tools": []any{map[string]any{"functionDeclarations": decls}},
	}
}

func declNamesAndBytes(t *testing.T, setupBytes []byte) ([]string, int) {
	t.Helper()
	var msg struct {
		Setup struct {
			Tools []struct {
				FunctionDeclarations []map[string]any `json:"functionDeclarations"`
			} `json:"tools"`
		} `json:"setup"`
	}
	if err := json.Unmarshal(setupBytes, &msg); err != nil {
		t.Fatalf("unmarshal setup: %v", err)
	}
	var names []string
	var declBytes int
	for _, tItem := range msg.Setup.Tools {
		if len(tItem.FunctionDeclarations) > 0 {
			b, _ := json.Marshal(tItem.FunctionDeclarations)
			declBytes += len(b)
		}
		for _, d := range tItem.FunctionDeclarations {
			names = append(names, d["name"].(string))
		}
	}
	return names, declBytes
}

func TestBuildSetup_GroupedTools(t *testing.T) {
	boardSetup := loadWaveshareBoardSetup(t)
	btURL, _ := url.Parse("http://127.0.0.1:8390")

	build := func(grouped bool) ([]string, int, int) {
		h := New(Config{
			GeminiKey:    "k",
			BluetoothAPI: btURL,
			GroupedTools: grouped,
		})
		v := h.voiceFor("board-1")
		v.start = sessionStartMsg{Setup: boardSetup}
		v.musicTools = true
		v.btTool = true
		v.boardTools = declaredNames(boardSetup)
		for n := range musicToolNames {
			delete(v.boardTools, n)
		}
		delete(v.boardTools, "bluetooth")

		data, _ := v.buildSetupLocked()
		names, declBytes := declNamesAndBytes(t, data)
		return names, declBytes, len(data)
	}

	offNames, offDeclBytes, offSetupBytes := build(false)
	onNames, onDeclBytes, onSetupBytes := build(true)

	t.Logf("GroupedTools=false: %d tools, %d decl bytes, %d setup bytes", len(offNames), offDeclBytes, offSetupBytes)
	t.Logf("GroupedTools=true:  %d tools, %d decl bytes, %d setup bytes", len(onNames), onDeclBytes, onSetupBytes)

	if len(onNames) >= len(offNames) {
		t.Fatalf("expected fewer tools with GroupedTools=true: got %d vs %d", len(onNames), len(offNames))
	}

	onSet := map[string]bool{}
	for _, n := range onNames {
		onSet[n] = true
	}
	for _, g := range []string{"music", "device", "schedule"} {
		if !onSet[g] {
			t.Errorf("expected grouped tool %q in setup", g)
		}
	}
	for _, replaced := range []string{
		"play", "playback", "music_output", "music_status", "music_settings",
		"volume", "set_led_strip", "device_info", "bluetooth",
		"set_alarm", "set_timer", "list_schedule", "cancel_scheduled", "ringing_alarm", "acknowledge_reminders",
	} {
		if onSet[replaced] {
			t.Errorf("separate tool %q should not be in grouped setup", replaced)
		}
	}
	for _, kept := range []string{"notes", "get_weather", "switch_profile", "end_session", "answer_agent"} {
		if !onSet[kept] {
			t.Errorf("ungrouped tool %q should still be in grouped setup", kept)
		}
	}

	offSet := map[string]bool{}
	for _, n := range offNames {
		offSet[n] = true
	}
	for _, g := range []string{"music", "device"} {
		if offSet[g] {
			t.Errorf("grouped tool %q should not appear when GroupedTools=false", g)
		}
	}
}

func TestVoiceGroupedBoardToolEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var mu sync.Mutex
	var toolResps []map[string]any
	done := make(chan struct{}, 2)

	srvG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		send := func(v any) { _ = conn.Write(r.Context(), websocket.MessageBinary, mustJSON(v)) }
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var m map[string]any
			json.Unmarshal(data, &m)
			switch {
			case m["setup"] != nil:
				send(map[string]any{"setupComplete": map[string]any{}})
			case m["toolResponse"] != nil:
				tr := m["toolResponse"].(map[string]any)
				fr := tr["functionResponses"].([]any)[0].(map[string]any)
				mu.Lock()
				toolResps = append(toolResps, fr)
				mu.Unlock()
				done <- struct{}{}
				send(map[string]any{"serverContent": map[string]any{"turnComplete": true}})
			default:
				ri, _ := m["realtimeInput"].(map[string]any)
				switch ri["text"] {
				case "alarm":
					send(map[string]any{"toolCall": map[string]any{"functionCalls": []any{
						map[string]any{
							"id":   "g1",
							"name": "schedule",
							"args": map[string]any{"action": "alarm", "hour": 7, "minute": 30, "days": "weekdays"},
						},
					}}})
				case "bad_led":
					send(map[string]any{"toolCall": map[string]any{"functionCalls": []any{
						map[string]any{
							"id":   "g2",
							"name": "device",
							"args": map[string]any{"action": "led", "r": 255},
						},
					}}})
				}
			}
		}
	}))
	t.Cleanup(srvG.Close)

	h := New(Config{
		Version:      "test",
		Tokens:       []string{testToken},
		GeminiKey:    "gemini-key",
		GeminiURL:    "ws" + strings.TrimPrefix(srvG.URL, "http"),
		VoiceLead:    50 * time.Millisecond,
		GroupedTools: true,
	})
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)

	conn, _ := connectBoard(t, ctx, srv.URL, nil, testToken)
	br := &boardReader{t: t, conn: conn}

	setup := map[string]any{
		"model": "models/gemini-test-live",
		"tools": []any{map[string]any{"functionDeclarations": []any{
			map[string]any{"name": "set_alarm"},
			map[string]any{"name": "set_led_strip"},
			map[string]any{"name": "device_info"},
			map[string]any{"name": "notes"},
		}}},
	}
	write(t, ctx, conn, map[string]any{"type": "session_start", "setup": setup})
	br.next(ctx, "session_ready")

	// 1. Valid grouped board tool call -> board gets real name & args, Gemini gets grouped response name.
	write(t, ctx, conn, map[string]any{"type": "text_turn", "text": "alarm"})
	call := br.next(ctx, "tool_call")
	if call["id"] != "g1" || call["name"] != "set_alarm" {
		t.Fatalf("board tool_call = %v, want id=g1 name=set_alarm", call)
	}
	args, _ := call["args"].(map[string]any)
	if args["hour"] != float64(7) || args["minute"] != float64(30) || args["days"] != "weekdays" || args["action"] != nil {
		t.Fatalf("board tool_call args = %v", args)
	}
	write(t, ctx, conn, map[string]any{"type": "tool_response", "id": "g1", "result": map[string]any{"status": "ok", "id": 1}})
	br.next(ctx, "turn_complete")
	<-done

	// 2. Missing required args -> hub answers Gemini directly with error, nothing sent to board.
	write(t, ctx, conn, map[string]any{"type": "text_turn", "text": "bad_led"})
	br.next(ctx, "turn_complete")
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(toolResps) != 2 {
		t.Fatalf("got %d toolResponses, want 2: %v", len(toolResps), toolResps)
	}
	if toolResps[0]["id"] != "g1" || toolResps[0]["name"] != "schedule" {
		t.Errorf("resp[0] = %v, want id=g1 name=schedule", toolResps[0])
	}
	out0 := toolResps[0]["response"].(map[string]any)["output"].(map[string]any)
	if out0["status"] != "ok" {
		t.Errorf("resp[0] output = %v, want status=ok", out0)
	}
	if toolResps[1]["id"] != "g2" || toolResps[1]["name"] != "device" {
		t.Errorf("resp[1] = %v, want id=g2 name=device", toolResps[1])
	}
	out1 := toolResps[1]["response"].(map[string]any)["output"].(map[string]any)
	if out1["status"] != "error" {
		t.Errorf("resp[1] output = %v, want status=error", out1)
	}
}
