package hub

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestBluetoothProxy(t *testing.T) {
	var gotPath, gotBody string
	orbit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath, gotBody = r.Method+" "+r.URL.Path, string(b)
		w.Write([]byte(`{"status":"ok"}`))
	}))
	api, _ := url.Parse(orbit.URL)
	srv := httptest.NewServer(New(Config{BluetoothAPI: api}).Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/hub/bluetooth")
	if err != nil || resp.StatusCode != 200 || gotPath != "GET /bluetooth" {
		t.Fatalf("get: %v %v %q", err, resp, gotPath)
	}
	resp, _ = http.Post(srv.URL+"/hub/bluetooth/pair", "application/json", strings.NewReader(`{"mac":"x"}`))
	if resp.StatusCode != 200 || gotPath != "POST /bluetooth/pair" || gotBody != `{"mac":"x"}` {
		t.Fatalf("post: %d %q %q", resp.StatusCode, gotPath, gotBody)
	}

	var st map[string]any
	resp, _ = http.Get(srv.URL + "/hub/status")
	json.NewDecoder(resp.Body).Decode(&st)
	if st["bluetooth"] != true {
		t.Fatalf("status %v", st)
	}

	orbit.Close()
	resp, _ = http.Get(srv.URL + "/hub/bluetooth")
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("orbit down: %d", resp.StatusCode)
	}

	// Without the flag there is no route (the dashboard's index.html).
	plain := httptest.NewServer(New(Config{}).Handler())
	defer plain.Close()
	resp, _ = http.Get(plain.URL + "/hub/status")
	st = nil
	json.NewDecoder(resp.Body).Decode(&st)
	if st["bluetooth"] != false {
		t.Fatalf("status without: %v", st)
	}
}

// The hub offers the tool to Gemini in place of the board's, runs it and
// answers; the session stays open (no end_after_reply).
func TestVoiceBluetoothTool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g := newFakeGemini(t)
	orbit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"devices": []map[string]any{
				{"mac": "F4:4E:FD:4D:71:6C", "name": "Aavante Bar 1550", "paired": true, "connected": true, "audio": true},
				{"mac": "CB:4E:FC:8F:A9:0C", "name": "Tribit StormBox 2", "paired": true, "audio": true},
			},
		})
	}))
	defer orbit.Close()
	api, _ := url.Parse(orbit.URL)
	h := New(Config{Version: "test", Tokens: []string{testToken}, GeminiKey: "gemini-key",
		GeminiURL: g.url(), VoiceLead: 100 * time.Millisecond, Tracks: &fakeTracks{}, BluetoothAPI: api})
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()
	board := connectEdge(t, ctx, srv.URL, "board", boardRoles)

	setup := boardSetup()
	decls := setup["tools"].([]any)[0].(map[string]any)
	decls["functionDeclarations"] = append(decls["functionDeclarations"].([]any),
		map[string]any{"name": "bluetooth", "description": "the board's own"})
	write(t, ctx, board.conn, map[string]any{"type": "session_start", "setup": setup, "text": "bluetooth"})
	board.next(ctx, "session_ready")
	if m := board.next(ctx, "reply_owed", "tool_call"); m["type"] != "reply_owed" {
		t.Fatalf("got %v, want reply_owed (the hub runs it)", m)
	}
	if m := board.next(ctx, "turn_complete", "end_after_reply"); m["type"] != "turn_complete" {
		t.Fatalf("got %v: a bluetooth reply keeps the session", m)
	}

	_, setups, inputs := g.snapshot()
	var n int
	for _, d := range setups[0]["tools"].([]any)[0].(map[string]any)["functionDeclarations"].([]any) {
		if dm := d.(map[string]any); dm["name"] == "bluetooth" {
			n++
			if dm["description"] == "the board's own" {
				t.Fatalf("the board's bluetooth declaration was kept")
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d bluetooth declarations", n)
	}
	var answered bool
	for _, in := range inputs {
		if tr, _ := in["toolResponse"].(map[string]any); tr != nil {
			fr := tr["functionResponses"].([]any)[0].(map[string]any)
			out := fr["response"].(map[string]any)["output"].(map[string]any)
			conn, _ := out["connected"].([]any)
			answered = fr["id"] == "t4" && len(conn) == 1 && conn[0] == "Aavante Bar 1550"
		}
	}
	if !answered {
		t.Fatalf("no bluetooth answer to Gemini: %v", inputs)
	}
}
