package hub

// A voice session's Gemini Live side: the setup, the connection, its
// messages, and the tool calls Gemini makes.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"nexus/pkg/hub/bluetooth"
	"nexus/pkg/hub/recap"
	"nexus/pkg/hub/toolset"

	"github.com/coder/websocket"
)

// ─────────────────────────────────────────────────────────────────────────────
// The Gemini connection
// ─────────────────────────────────────────────────────────────────────────────

func (v *voiceSession) connectLocked() {
	v.tries++
	setup, gc := v.buildSetupLocked()
	ctx, cancel := context.WithCancel(context.Background())
	gc.cancel = cancel
	v.gc = gc
	go v.runGemini(ctx, gc, setup)
}

// buildSetupLocked adds the hub's parts to the board's setup: Google Search
// (or the MCP search), the MCP tools and the resumption handle.
func (v *voiceSession) buildSetupLocked() ([]byte, *geminiConn) {
	setup := cloneJSON(v.start.Setup)
	model := modelName(setup)
	gc := &geminiConn{model: model}
	gc.search = v.start.WebSearch && strings.Contains(model, "2.5") && !v.searchRefused[model]

	tools, _ := setup["tools"].([]any)
	var first map[string]any
	if len(tools) > 0 {
		first, _ = tools[0].(map[string]any)
	}
	if first == nil {
		first = map[string]any{}
		tools = append([]any{first}, tools...)
	}
	decls, _ := first["functionDeclarations"].([]any)
	if v.h.cfg.GroupedTools {
		groupedDecls, covered := groupedToolDeclarations(v.toolAvailLocked())
		kept := decls[:0]
		for _, d := range decls {
			dm, _ := d.(map[string]any)
			name := fmt.Sprint(dm["name"])
			if dm == nil || (!covered[name] && !isGroupedTool(name)) {
				kept = append(kept, d)
			}
		}
		decls = append(kept, groupedDeclsToAny(groupedDecls)...)
	} else {
		if v.musicTools {
			kept := decls[:0]
			for _, d := range decls {
				if dm, _ := d.(map[string]any); dm == nil || !musicToolNames[fmt.Sprint(dm["name"])] {
					kept = append(kept, d)
				}
			}
			decls = kept
			for _, d := range musicToolDeclarations() {
				decls = append(decls, d)
			}
			kept = decls[:0]
			for _, d := range decls {
				if dm, _ := d.(map[string]any); dm == nil || dm["name"] != volumeToolName {
					kept = append(kept, d)
				}
			}
			decls = append(kept, volumeToolDeclaration())
		}
		if v.btTool {
			kept := decls[:0]
			for _, d := range decls {
				if dm, _ := d.(map[string]any); dm == nil || dm["name"] != bluetooth.ToolName {
					kept = append(kept, d)
				}
			}
			decls = append(kept, bluetooth.ToolDeclaration())
		}
	}
	if v.agentTools {
		// The board may declare them too, from nexus-pet's MCP (standalone
		// mode, design 5a): the hub's own take their place.
		kept := decls[:0]
		for _, d := range decls {
			if dm, _ := d.(map[string]any); dm == nil || !agentVoiceToolNames[fmt.Sprint(dm["name"])] {
				kept = append(kept, d)
			}
		}
		decls = kept
		for _, d := range agentVoiceToolDeclarations() {
			decls = append(decls, d)
		}
	}
	if v.h.cfg.Memory != nil && v.h.cfg.MCP.Has(memoryToolName) {
		// The hub's memory replaces the board's: only one at a time.
		kept := decls[:0]
		for _, d := range decls {
			if dm, _ := d.(map[string]any); dm == nil || dm["name"] != boardMemoryTool {
				kept = append(kept, d)
			}
		}
		decls = kept
		dropBoardMemory(setup)
		text := memoryInstruction
		if v.h.cfg.Recaps != nil {
			text = memoryInstructionRecaps
		}
		if sum := v.h.cfg.Memory.Summary(memorySummaryBytes); sum != "" {
			text += " What you remember so far:\n" + sum
		}
		addInstruction(setup, text)
	}
	_, v.boardWantsOut = v.start.Setup["outputAudioTranscription"]
	if v.h.cfg.Recaps != nil {
		// The transcript needs the replies' text even when the board
		// doesn't show it (then it isn't sent on).
		setup["outputAudioTranscription"] = map[string]any{}
		if _, ok := setup["inputAudioTranscription"]; !ok {
			setup["inputAudioTranscription"] = map[string]any{}
		}
		if text := v.h.cfg.Recaps.Context(recapsShown, recapsWithin); text != "" {
			addInstruction(setup, text)
		}
	}
	if gc.search {
		// get_weather is the fallback for models without search.
		kept := decls[:0]
		for _, d := range decls {
			if dm, _ := d.(map[string]any); dm == nil || dm["name"] != "get_weather" {
				kept = append(kept, d)
			}
		}
		decls = kept
		tools = append(tools, map[string]any{"googleSearch": map[string]any{}})
		addInstruction(setup, searchInstruction)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	for _, d := range v.h.cfg.MCP.Declarations(ctx, v.boardTools, gc.search) {
		decls = append(decls, d)
	}
	cancel()
	first["functionDeclarations"] = decls
	setup["tools"] = tools

	resumption := map[string]any{}
	resumeFor := time.Duration(v.start.ResumeMin) * time.Minute
	if v.handle != "" && (v.forceResume || (resumeFor > 0 && time.Since(v.handleAt) < resumeFor)) {
		resumption["handle"] = v.handle
		gc.resuming = true
	}
	v.forceResume = false
	setup["sessionResumption"] = resumption

	data, _ := json.Marshal(map[string]any{"setup": setup})
	v.log.Info("Gemini setup", "model", model, "search", gc.search, "tools", len(decls),
		"resume", gc.resuming, "bytes", len(data))
	return data, gc
}

func (v *voiceSession) runGemini(ctx context.Context, gc *geminiConn, setup []byte) {
	dctx, cancel := context.WithTimeout(ctx, geminiDialTimeout)
	hdr := http.Header{}
	// The key goes in a header, not the URL: dial errors quote the URL.
	hdr.Set("x-goog-api-key", v.h.cfg.GeminiKey)
	ws, _, err := websocket.Dial(dctx, v.h.cfg.GeminiURL, &websocket.DialOptions{HTTPHeader: hdr})
	cancel()
	if err != nil {
		v.onGeminiClosed(gc, err)
		return
	}
	ws.SetReadLimit(geminiReadLimit)
	v.mu.Lock()
	gc.ws = ws
	gc.connected = time.Now()
	stale := v.gc != gc
	v.mu.Unlock()
	if stale {
		ws.Close(websocket.StatusNormalClosure, "")
		return
	}
	if err := ws.Write(ctx, websocket.MessageText, setup); err != nil {
		v.onGeminiClosed(gc, err)
		return
	}
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			v.onGeminiClosed(gc, err)
			return
		}
		v.onGemini(gc, data)
	}
}

type geminiMsg struct {
	SetupComplete *json.RawMessage `json:"setupComplete"`
	ServerContent *struct {
		ModelTurn *struct {
			Parts []struct {
				InlineData *struct {
					Data string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"modelTurn"`
		TurnComplete        bool                   `json:"turnComplete"`
		Interrupted         bool                   `json:"interrupted"`
		InputTranscription  *struct{ Text string } `json:"inputTranscription"`
		OutputTranscription *struct{ Text string } `json:"outputTranscription"`
	} `json:"serverContent"`
	ToolCall *struct {
		FunctionCalls []struct {
			ID   string          `json:"id"`
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		} `json:"functionCalls"`
	} `json:"toolCall"`
	SessionResumptionUpdate *struct {
		NewHandle string `json:"newHandle"`
		Resumable bool   `json:"resumable"`
	} `json:"sessionResumptionUpdate"`
	GoAway *struct {
		TimeLeft string `json:"timeLeft"`
	} `json:"goAway"`
	Error *json.RawMessage `json:"error"`
}

func (v *voiceSession) onGemini(gc *geminiConn, data []byte) {
	var m geminiMsg
	if err := json.Unmarshal(data, &m); err != nil {
		v.log.Warn("Unreadable Gemini message", "bytes", len(data))
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.gc != gc {
		return
	}
	if m.SetupComplete != nil {
		gc.ready = true
		v.log.Info("Gemini setup complete", "resumed", gc.resuming,
			"ms", time.Since(gc.connected).Milliseconds())
		if v.active {
			v.announceLocked()
			v.flushPendingLocked()
		}
	}
	if u := m.SessionResumptionUpdate; u != nil && u.Resumable && u.NewHandle != "" {
		v.handle = u.NewHandle
		v.handleAt = time.Now()
	}
	if sc := m.ServerContent; sc != nil {
		if sc.InputTranscription != nil && sc.InputTranscription.Text != "" {
			v.owed = true
			v.tr.Add(recap.User, sc.InputTranscription.Text)
			v.sendBoardLocked(map[string]any{"type": "transcription", "role": "user", "text": sc.InputTranscription.Text})
		}
		if sc.ModelTurn != nil {
			for _, p := range sc.ModelTurn.Parts {
				if p.InlineData == nil || p.InlineData.Data == "" {
					continue
				}
				pcm, err := base64.StdEncoding.DecodeString(p.InlineData.Data)
				if err != nil {
					v.log.Warn("Bad audio in a Gemini message", "err", err)
					continue
				}
				v.noteAudioLocked(len(pcm))
				v.outputting = true
				v.owed = false
				if v.active && !v.dropReply && v.b != nil {
					v.b.voiceQ.pushPCM(pcm)
				}
			}
		}
		if sc.OutputTranscription != nil && sc.OutputTranscription.Text != "" && !v.dropReply {
			v.tr.Add(recap.Assistant, sc.OutputTranscription.Text)
			if v.boardWantsOut || v.h.cfg.Recaps == nil {
				v.sendBoardLocked(map[string]any{"type": "transcription", "role": "model", "text": sc.OutputTranscription.Text})
			}
		}
		if sc.Interrupted {
			v.log.Info("Reply interrupted (Gemini)")
			v.logReplyLocked("interrupted")
			v.dropReply = false
			if v.b != nil {
				v.b.voiceQ.flush()
				if v.active {
					v.b.voiceQ.pushText(mustJSON(map[string]any{"type": "interrupted"}))
				}
			}
		}
		if sc.TurnComplete {
			v.logReplyLocked("complete")
			v.endSent = false
			v.dropReply = false
			v.outputting = false
			v.owed = false
			if v.handle != "" {
				v.handleAt = time.Now()
			}
			if v.active && v.b != nil {
				v.b.voiceQ.pushText(mustJSON(map[string]any{"type": "turn_complete"}))
			}
			if v.handoff {
				v.handOffLocked()
			}
		}
	}
	if tc := m.ToolCall; tc != nil {
		v.outputting = true
		for _, fc := range tc.FunctionCalls {
			if fc.ID == "" {
				continue
			}
			if v.h.cfg.GroupedTools && isGroupedTool(fc.Name) {
				if gc.groupedNames == nil {
					gc.groupedNames = map[string]string{}
				}
				gc.groupedNames[fc.ID] = fc.Name
				dec, errMsg := decodeGroupedCall(fc.Name, fc.Args, v.toolAvailLocked())
				if errMsg != "" {
					go v.sendToolResponse(gc, fc.ID, toolError(errMsg))
					continue
				}
				fc.Name = dec.Tool
				fc.Args = dec.Args
			}
			v.tr.AddTool(fc.Name + " " + string(fc.Args))
			if v.musicTools && musicToolNames[fc.Name] {
				v.sendBoardLocked(map[string]any{"type": "reply_owed", "name": fc.Name, "kind": "music"})
				go v.callMusic(gc, fc.ID, fc.Name, fc.Args)
				continue
			}
			if v.musicTools && fc.Name == volumeToolName {
				v.callVolumeLocked(gc, fc.ID, fc.Args)
				continue
			}
			if v.btTool && fc.Name == bluetooth.ToolName {
				v.sendBoardLocked(map[string]any{"type": "reply_owed", "name": fc.Name, "kind": "bluetooth"})
				go v.callBluetooth(gc, fc.ID, fc.Args)
				continue
			}
			if v.agentTools && agentVoiceToolNames[fc.Name] {
				v.sendBoardLocked(map[string]any{"type": "reply_owed", "name": fc.Name, "kind": "other"})
				go v.callAgentTool(gc, fc.ID, fc.Name, fc.Args)
				continue
			}
			if !v.boardTools[fc.Name] && v.h.cfg.MCP.Has(fc.Name) {
				v.sendBoardLocked(map[string]any{"type": "reply_owed", "name": fc.Name, "kind": mcpToolKind(fc.Name)})
				go v.callMCP(gc, fc.ID, fc.Name, fc.Args)
				continue
			}
			args := fc.Args
			if len(args) == 0 {
				args = json.RawMessage("{}")
			}
			v.sendBoardLocked(map[string]any{"type": "tool_call", "id": fc.ID, "name": fc.Name, "args": args})
		}
	}
	if m.GoAway != nil {
		v.log.Info("Gemini goAway; handing off at the next turn end", "time_left", m.GoAway.TimeLeft)
		v.handoff = true
		if !v.owed && !v.outputting {
			v.handOffLocked()
		}
	}
	if m.Error != nil {
		v.log.Error("Gemini error message", "error", string(*m.Error))
		if v.active {
			v.sendBoardLocked(map[string]any{"type": "session_error", "reason": "gemini error: " + string(*m.Error)})
			v.active = false
		}
		v.closeGeminiLocked()
	}
}

func (v *voiceSession) onGeminiClosed(gc *geminiConn, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.gc != gc || gc.replaced {
		return
	}
	v.gc = nil
	gc.cancel()
	code := websocket.CloseStatus(err)
	reason := errText(err)
	v.log.Info("Gemini connection closed", "reason", reason, "ready", gc.ready)
	retry := false
	switch {
	case !gc.ready && gc.search && strings.Contains(reason, "quota"):
		v.log.Warn("Google Search refused (no quota); retrying without it", "model", gc.model)
		v.searchRefused[gc.model] = true
		retry = true
	case !gc.ready && gc.resuming && code != -1:
		v.log.Warn("Resumption refused; starting fresh")
		v.handle = ""
		retry = true
	case v.handoff:
		v.forceResume = true
		retry = true
	}
	if code == websocket.StatusInternalError {
		v.handle = ""
	}
	if v.handle != "" {
		v.handleAt = time.Now()
	}
	if retry && v.active && v.tries < maxConnectTries {
		v.handoff = false
		v.connectLocked()
		return
	}
	v.handoff = false
	if v.active {
		// Gemini's close code and reason as they came: the board sorts them
		// into kinds (quota, auth, model, network).
		v.sendBoardLocked(map[string]any{"type": "session_error", "reason": reason, "code": code})
		v.active = false
	}
}

// mcpToolKind: what an MCP tool does, for the board's progress display.
func mcpToolKind(name string) string {
	switch {
	case strings.Contains(name, "search"), strings.Contains(name, "news"):
		return "search"
	case strings.Contains(name, "weather"):
		return "info"
	}
	return "other"
}

// handOffLocked moves the session to a new connection resuming the same
// conversation (after goAway). Mic audio is held meanwhile.
func (v *voiceSession) handOffLocked() {
	v.handoff = false
	if v.handle == "" || !v.active {
		v.closeGeminiLocked()
		return
	}
	v.log.Info("Handing the session to a new Gemini connection")
	v.closeGeminiLocked()
	v.forceResume = true
	v.connectLocked()
}

func (v *voiceSession) closeGeminiLocked() {
	gc := v.gc
	v.gc = nil
	if v.parkTimer != nil {
		v.parkTimer.Stop()
		v.parkTimer = nil
	}
	if gc == nil {
		return
	}
	gc.replaced = true
	if v.handle != "" {
		v.handleAt = time.Now()
	}
	go func() {
		if gc.ws != nil {
			gc.ws.Close(websocket.StatusNormalClosure, "")
		}
		gc.cancel()
	}()
}

func (v *voiceSession) sendToolResponse(gc *geminiConn, id string, result json.RawMessage) {
	if len(result) == 0 || !json.Valid(result) {
		result = json.RawMessage("{}")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if gc == nil || v.gc != gc {
		v.log.Warn("Tool response for a closed connection", "id", id)
		return
	}
	v.tr.AddTool("result: " + string(result))
	fr := map[string]any{"id": id, "response": map[string]any{"output": result}}
	if name := gc.groupedNames[id]; name != "" {
		fr["name"] = name
		delete(gc.groupedNames, id)
	}
	v.writeGeminiLocked(map[string]any{"toolResponse": map[string]any{"functionResponses": []any{fr}}})
}

func (v *voiceSession) callMCP(gc *geminiConn, id, name string, args json.RawMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), toolset.CallTimeout)
	defer cancel()
	t0 := time.Now()
	res := v.h.cfg.MCP.Call(ctx, name, args)
	v.log.Info("MCP tool", "name", name, "ms", time.Since(t0).Milliseconds(), "bytes", len(res))
	v.sendToolResponse(gc, id, res)
}

// callBluetooth runs the bluetooth tool. Unlike a music command it keeps
// the session open: a status or scan is usually followed by "connect that".
func (v *voiceSession) callBluetooth(gc *geminiConn, id string, args json.RawMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), bluetooth.ToolTimeout)
	defer cancel()
	t0 := time.Now()
	res := v.h.bt.Call(ctx, args)
	v.log.Info("Bluetooth tool", "args", string(args), "ms", time.Since(t0).Milliseconds(), "result", string(res))
	v.sendToolResponse(gc, id, res)
}

func (v *voiceSession) callMusic(gc *geminiConn, id, name string, args json.RawMessage) {
	v.mu.Lock()
	from := v.b
	v.mu.Unlock()
	t0 := time.Now()
	res := v.h.music.toolCall(from, name, args)
	v.log.Info("Music tool", "name", name, "ms", time.Since(t0).Milliseconds(), "result", string(res))
	var st struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(res, &st) == nil && st.Status == "success" && musicToolActs(name, args) {
		// As in direct mode, a music command ends the session once the reply
		// has played (the music may be on another speaker the mic can hear).
		v.mu.Lock()
		if v.active && !v.endSent {
			v.endSent = true
			v.sendBoardLocked(map[string]any{"type": "end_after_reply"})
		}
		v.mu.Unlock()
	}
	v.sendToolResponse(gc, id, res)
}

// callVolumeLocked runs the volume tool: a hub speaker's volume the hub
// sets; the board's own goes on to the board's volume tool, as before. What
// goes to the board (reply_owed, tool_call) goes now, in order with what
// Gemini sends next: a reply_owed after the answer has started leaves the
// board waiting for another answer.
func (v *voiceSession) callVolumeLocked(gc *geminiConn, id string, args json.RawMessage) {
	var a struct {
		Level  *float64 `json:"level"`
		Target string   `json:"target"`
	}
	json.Unmarshal(args, &a)
	if a.Level == nil {
		go v.sendToolResponse(gc, id, toolError("level is required"))
		return
	}
	level := int(math.Round(*a.Level))
	to, err := v.h.music.volumeTarget(v.b, a.Target)
	switch {
	case err != nil:
		go v.sendToolResponse(gc, id, toolError(err.Error()))
	case to != nil:
		v.sendBoardLocked(map[string]any{"type": "reply_owed", "name": volumeToolName, "kind": "music"})
		go func() {
			res := v.h.music.volumeTool(to, level)
			v.log.Info("Volume tool", "speaker", to.id, "result", string(res))
			// A music command, as play and music_output: the session ends
			// once the reply has played (the mic hears the music).
			v.mu.Lock()
			if v.active && !v.endSent {
				v.endSent = true
				v.sendBoardLocked(map[string]any{"type": "end_after_reply"})
			}
			v.mu.Unlock()
			v.sendToolResponse(gc, id, res)
		}()
	case v.boardTools[volumeToolName]:
		v.sendBoardLocked(map[string]any{"type": "tool_call", "id": id, "name": volumeToolName,
			"args": map[string]any{"level": level}})
	default:
		go v.sendToolResponse(gc, id, toolError("this device's volume can't be set by voice"))
	}
}

func modelName(setup map[string]any) string {
	s, _ := setup["model"].(string)
	return s
}

func declaredNames(setup map[string]any) map[string]bool {
	names := map[string]bool{}
	tools, _ := setup["tools"].([]any)
	for _, t := range tools {
		tm, _ := t.(map[string]any)
		decls, _ := tm["functionDeclarations"].([]any)
		for _, d := range decls {
			if dm, _ := d.(map[string]any); dm != nil {
				if n, _ := dm["name"].(string); n != "" {
					names[n] = true
				}
			}
		}
	}
	return names
}

// dropBoardMemory takes the board's memory file out of its instructions.
func dropBoardMemory(setup map[string]any) {
	si, _ := setup["systemInstruction"].(map[string]any)
	parts, _ := si["parts"].([]any)
	for _, p := range parts {
		pm, _ := p.(map[string]any)
		text, _ := pm["text"].(string)
		start := strings.Index(text, boardMemoryHeading)
		if start < 0 {
			continue
		}
		end := len(text)
		if i := strings.Index(text[start:], boardAfterMemory); i >= 0 {
			end = start + i + 2 // keep the section after it, less one blank line
		}
		pm["text"] = strings.TrimSpace(strings.TrimRight(text[:start], "\n") + "\n\n" + text[end:])
	}
}

func addInstruction(setup map[string]any, text string) {
	si, _ := setup["systemInstruction"].(map[string]any)
	if si == nil {
		si = map[string]any{}
		setup["systemInstruction"] = si
	}
	parts, _ := si["parts"].([]any)
	if len(parts) > 0 {
		if p, _ := parts[0].(map[string]any); p != nil {
			if t, _ := p["text"].(string); t != "" {
				p["text"] = t + "\n\n" + text
				return
			}
		}
	}
	si["parts"] = append([]any{map[string]any{"text": text}}, parts...)
}

func cloneJSON(m map[string]any) map[string]any {
	data, _ := json.Marshal(m)
	var out map[string]any
	json.Unmarshal(data, &out)
	return out
}
