package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Risk string

const (
	RiskRead    Risk = "read"
	RiskAct     Risk = "act"
	RiskOutward Risk = "outward"
)

const maxAnnounceTextBytes = 600

var (
	roomHTTPClient   = &http.Client{Timeout: 5 * time.Second}
	roomPollInterval = 1 * time.Second
	roomWaitTimeout  = 90 * time.Second
)

// RoomContent is one content item in an MCP CallToolResult.
type RoomContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// RoomResult matches the MCP CallToolResult shape passed through by nexus-pet.
type RoomResult struct {
	Content []RoomContent `json:"content"`
	IsError bool          `json:"isError"`
}

func roomText(text string) RoomResult {
	return RoomResult{
		Content: []RoomContent{{Type: "text", Text: text}},
		IsError: false,
	}
}

func roomError(text string) RoomResult {
	return RoomResult{
		Content: []RoomContent{{Type: "text", Text: text}},
		IsError: true,
	}
}

// RoomTool is a tool the hub offers to connected agents in welcome.room_tools.
type RoomTool struct {
	Name, Description string
	Schema            json.RawMessage
	Risk              Risk
	Run               func(ctx context.Context, a *agentEntry, args json.RawMessage) RoomResult
}

var roomTools = []RoomTool{
	{
		Name:        "notify",
		Description: "Say something on the Nexus board, the speaker in the user's room. Use it when a task the user is waiting for finishes (level done or failed) or when you need them (needs_answer). Write one or two plain spoken sentences: no code, paths, URLs or markdown. Returns at once with the queue status; wait=true waits until it was spoken (up to 90 s).",
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"text": {"type": "string", "description": "What to say: one or two plain spoken sentences (max 600 bytes)."},
				"level": {"type": "string", "enum": ["info", "done", "needs_answer", "failed", "urgent"], "description": "info (default), done, needs_answer, failed, or urgent (skips the board's timing rules)."},
				"verbatim": {"type": "boolean", "description": "Read the text exactly, word for word, instead of letting the board's voice phrase it."},
				"wait": {"type": "boolean", "description": "Wait until the board finishes speaking or handling it."}
			},
			"required": ["text"]
		}`),
		Risk: RiskRead,
		Run:  runNotify,
	},
	{
		Name:        "announce",
		Description: "Say something urgent on the board at once, past its timing rules (it may interrupt). Use rarely.",
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"text": {"type": "string", "description": "Urgent message to announce (max 600 bytes)."}
			},
			"required": ["text"]
		}`),
		Risk: RiskRead,
		Run:  runAnnounce,
	},
	{
		Name:        "say_verbatim",
		Description: "Have the board read the text exactly, word for word (a quote, a name, a short line).",
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"text": {"type": "string", "description": "Exact text to speak (max 600 bytes)."}
			},
			"required": ["text"]
		}`),
		Risk: RiskRead,
		Run:  runSayVerbatim,
	},
	{
		Name:        "set_status",
		Description: "Tell the hub what you are doing, in a short line (\"running the hub tests\"). Silent: nothing is spoken.",
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"line": {"type": "string", "description": "Short status line."},
				"state": {"type": "string", "enum": ["idle", "working", "waiting", "done", "failed"], "description": "Agent state."}
			},
			"required": ["line"]
		}`),
		Risk: RiskRead,
		Run:  runSetStatus,
	},
}

func roomToolDecls() []map[string]any {
	out := make([]map[string]any, len(roomTools))
	for i, t := range roomTools {
		out[i] = map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": t.Schema,
			"risk":         t.Risk,
		}
	}
	return out
}

func lookupRoomTool(name string) (RoomTool, bool) {
	for _, t := range roomTools {
		if t.Name == name {
			return t, true
		}
	}
	return RoomTool{}, false
}

func runNotify(ctx context.Context, a *agentEntry, args json.RawMessage) RoomResult {
	var p struct {
		Text     string `json:"text"`
		Level    string `json:"level"`
		Verbatim bool   `json:"verbatim"`
		Wait     bool   `json:"wait"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return roomError("invalid arguments: " + err.Error())
	}
	if p.Level == "" {
		p.Level = "info"
	}
	switch p.Level {
	case "info", "done", "needs_answer", "failed", "urgent":
	default:
		return roomError("invalid level: " + p.Level)
	}
	return postAnnounce(ctx, a, p.Text, p.Level, p.Verbatim, p.Wait)
}

func runAnnounce(ctx context.Context, a *agentEntry, args json.RawMessage) RoomResult {
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return roomError("invalid arguments: " + err.Error())
	}
	return postAnnounce(ctx, a, p.Text, "urgent", false, false)
}

func runSayVerbatim(ctx context.Context, a *agentEntry, args json.RawMessage) RoomResult {
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return roomError("invalid arguments: " + err.Error())
	}
	return postAnnounce(ctx, a, p.Text, "info", true, false)
}

func runSetStatus(_ context.Context, a *agentEntry, args json.RawMessage) RoomResult {
	var p struct {
		Line  string `json:"line"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return roomError("invalid arguments: " + err.Error())
	}
	if strings.TrimSpace(p.Line) == "" {
		return roomError("line is required")
	}
	if p.State != "" && !validAgentState(p.State) {
		return roomError("invalid state: " + p.State)
	}
	a.hub.updateAgentStatus(a, p.Line, p.State)
	return roomText("ok")
}

func (h *Hub) boardAPIBase() *url.URL {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.board == nil {
		return nil
	}
	return h.board.apiBase
}

func postAnnounce(ctx context.Context, a *agentEntry, text, level string, verbatim, wait bool) RoomResult {
	if strings.TrimSpace(text) == "" {
		return roomError("text is required")
	}
	if len(text) > maxAnnounceTextBytes {
		return roomError(fmt.Sprintf("text too long (%d bytes, max %d)", len(text), maxAnnounceTextBytes))
	}
	apiBase := a.hub.boardAPIBase()
	if apiBase == nil {
		return roomError("the board is not connected to the hub")
	}

	a.hub.mu.Lock()
	source := a.name // a reconnect may rename the agent
	a.hub.mu.Unlock()
	payload, _ := json.Marshal(map[string]any{
		"text":     text,
		"source":   source,
		"level":    level,
		"verbatim": verbatim,
	})
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, apiBase.String()+"/api/announce", bytes.NewReader(payload))
	if err != nil {
		cancel()
		return roomError("request error: " + err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := roomHTTPClient.Do(req)
	cancel()
	if err != nil {
		return roomError("board request failed: " + err.Error())
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return roomError(fmt.Sprintf("board returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
	}

	var res struct {
		ID     any    `json:"id"`
		Status string `json:"status"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&res); err != nil {
		return roomError("bad board response: " + err.Error())
	}
	if res.Status == "" {
		res.Status = "queued"
	}
	if !wait || isTerminalAnnounceStatus(res.Status) {
		if wait {
			return roomText(res.Status)
		}
		return roomText(fmt.Sprintf("%s (id %v)", res.Status, res.ID))
	}

	return pollAnnounce(ctx, apiBase, fmt.Sprintf("%v", res.ID), res.Status)
}

func isTerminalAnnounceStatus(status string) bool {
	switch status {
	case "spoken", "chimed", "skipped", "cancelled":
		return true
	}
	return false
}

func pollAnnounce(ctx context.Context, apiBase *url.URL, id, lastStatus string) RoomResult {
	deadline := time.NewTimer(roomWaitTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(roomPollInterval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return roomError("cancelled")
		case <-deadline.C:
			return roomText(fmt.Sprintf("still %s after %d s", lastStatus, int(roomWaitTimeout.Seconds())))
		case <-tick.C:
			reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, apiBase.String()+"/api/announce/"+url.PathEscape(id), nil)
			if err != nil {
				cancel()
				return roomError("request error: " + err.Error())
			}
			resp, err := roomHTTPClient.Do(req)
			cancel()
			if err != nil {
				return roomError("board poll failed: " + err.Error())
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return roomError(fmt.Sprintf("board returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
			}
			var st struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(body, &st); err != nil {
				return roomError("bad board response: " + err.Error())
			}
			if st.Status != "" {
				lastStatus = st.Status
			}
			if isTerminalAnnounceStatus(lastStatus) {
				return roomText(lastStatus)
			}
		}
	}
}
