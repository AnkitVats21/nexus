// Package pluto holds what the hub and nexus-pet share for Pluto (design
// sections 4.2 and 5a): the room tools an agent gets (one table, run against
// a Room: through the hub, or straight to the board) and the agent tools the
// voice assistant gets.
package pluto

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// capabilities is the plain-language page agents read to learn what the room
// can do. It is also served by the hub at /hub/capabilities.
//
//go:embed capabilities.md
var capabilities string

// Capabilities returns that page.
func Capabilities() string { return capabilities }

type Risk string

const (
	RiskRead    Risk = "read"
	RiskAct     Risk = "act"
	RiskOutward Risk = "outward"
)

// Room is where a room tool runs: the hub (for a connected agent) or
// nexus-pet on its own (standalone, straight to the board).
type Room interface {
	// Board is the base URL of the board's HTTP API, or why there is none.
	Board() (*url.URL, error)
	// Source is the agent's name, said with what it announces ("Claude").
	Source() string
	// SetStatus records the agent's status line and state.
	SetStatus(line, state string) error
}

// ValidState reports an agent state set_status accepts.
func ValidState(s string) bool {
	switch s {
	case "idle", "working", "waiting", "done", "failed":
		return true
	}
	return false
}

const maxAnnounceTextBytes = 600

var (
	HTTPClient   = &http.Client{Timeout: 5 * time.Second}
	PollInterval = 1 * time.Second
	WaitTimeout  = 90 * time.Second
)

// Content is one content item in an MCP CallToolResult.
type Content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Result matches the MCP CallToolResult shape passed through by nexus-pet.
type Result struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError"`
}

func Text(text string) Result {
	return Result{
		Content: []Content{{Type: "text", Text: text}},
		IsError: false,
	}
}

func Error(text string) Result {
	return Result{
		Content: []Content{{Type: "text", Text: text}},
		IsError: true,
	}
}

// Tool is a room tool: the hub offers them to agents in welcome.room_tools,
// and nexus-pet runs them itself when there is no hub.
type Tool struct {
	Name, Description string
	Schema            json.RawMessage
	Risk              Risk
	Run               func(ctx context.Context, r Room, args json.RawMessage) Result
}

var Tools = []Tool{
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
		Name: "ask",
		Description: "Ask the user a yes-or-no question on the board and wait for the answer (up to timeout_s, default 300). " +
			"Use it before something you shouldn't do without them: risk outward (push, send, deploy, delete, spend) can only be " +
			"approved with a key on the board, never by voice; read or act can also be answered by voice. Returns approved, " +
			"denied, timeout (take it as no), or not_asked (the board couldn't say it). Write one plain spoken question.",
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"question": {"type": "string", "description": "The question, one plain spoken sentence (max 600 bytes)."},
				"risk": {"type": "string", "enum": ["read", "act", "outward"], "description": "outward: approved by a key only. Default read."},
				"timeout_s": {"type": "integer", "description": "Seconds to wait for the answer after it was asked (default 300, max 600)."}
			},
			"required": ["question"]
		}`),
		Risk: RiskRead,
		Run:  runAsk,
	},
	{
		Name: "reply",
		Description: "Speak to the user over the open voice line (they opened it to talk with you directly). Use it instead of notify while a line is open: " +
			"one to three short spoken sentences, no code, paths, URLs or markdown. Returns line_closed when no line is open (then use notify).",
		Schema: json.RawMessage(`{
			"type": "object",
			"properties": {"text": {"type": "string", "description": "What to say, spoken aloud right away (max 600 bytes)."}},
			"required": ["text"]
		}`),
		Risk: RiskRead,
		Run:  runReply,
	},
	{
		Name:        "capabilities",
		Description: "Read what the Nexus room can do: who does what (the board, the hub, the voice assistant, you), the board's abilities and API, and how to do common things such as playing music. Read it when asked for something you are unsure the room supports.",
		Schema:      json.RawMessage(`{"type": "object", "properties": {}}`),
		Risk:        RiskRead,
		Run: func(context.Context, Room, json.RawMessage) Result {
			return Text(capabilities)
		},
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

// Decls are the tools as welcome.room_tools lists them.
func Decls() []map[string]any {
	out := make([]map[string]any, len(Tools))
	for i, t := range Tools {
		out[i] = map[string]any{
			"name":         t.Name,
			"description":  t.Description,
			"input_schema": t.Schema,
			"risk":         t.Risk,
		}
	}
	return out
}

// Lookup finds a tool by name.
func Lookup(name string) (Tool, bool) {
	for _, t := range Tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// LineRoom is a Room that can speak over the voice line (the hub's, not nexus-pet standalone).
type LineRoom interface {
	// Say speaks text on the open line; false when no line is open.
	Say(text string) bool
}

func runReply(_ context.Context, r Room, args json.RawMessage) Result {
	var p struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(args, &p) != nil || strings.TrimSpace(p.Text) == "" {
		return Error("text is required")
	}
	if len(p.Text) > 600 {
		return Error("text is over 600 bytes: say less")
	}
	lr, ok := r.(LineRoom)
	if !ok || !lr.Say(p.Text) {
		return Text("line_closed: no voice line is open; use notify to speak on the board")
	}
	return Text("spoken")
}

func runNotify(ctx context.Context, r Room, args json.RawMessage) Result {
	var p struct {
		Text     string `json:"text"`
		Level    string `json:"level"`
		Verbatim bool   `json:"verbatim"`
		Wait     bool   `json:"wait"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return Error("invalid arguments: " + err.Error())
	}
	if p.Level == "" {
		p.Level = "info"
	}
	switch p.Level {
	case "info", "done", "needs_answer", "failed", "urgent":
	default:
		return Error("invalid level: " + p.Level)
	}
	return postAnnounce(ctx, r, p.Text, p.Level, p.Verbatim, p.Wait)
}

func runAnnounce(ctx context.Context, r Room, args json.RawMessage) Result {
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return Error("invalid arguments: " + err.Error())
	}
	return postAnnounce(ctx, r, p.Text, "urgent", false, false)
}

func runSayVerbatim(ctx context.Context, r Room, args json.RawMessage) Result {
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return Error("invalid arguments: " + err.Error())
	}
	return postAnnounce(ctx, r, p.Text, "info", true, false)
}

// AskWaitMax bounds an ask call: the longest answer timeout, plus the time
// to get the question said.
const AskWaitMax = 12 * time.Minute

func runAsk(ctx context.Context, r Room, args json.RawMessage) Result {
	var p struct {
		Question string `json:"question"`
		Risk     string `json:"risk"`
		TimeoutS int    `json:"timeout_s"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return Error("invalid arguments: " + err.Error())
	}
	if p.Risk == "" {
		p.Risk = string(RiskRead)
	}
	switch Risk(p.Risk) {
	case RiskRead, RiskAct, RiskOutward:
	default:
		return Error("invalid risk: " + p.Risk)
	}
	if strings.TrimSpace(p.Question) == "" {
		return Error("question is required")
	}
	if len(p.Question) > maxAnnounceTextBytes {
		return Error(fmt.Sprintf("question too long (%d bytes, max %d)", len(p.Question), maxAnnounceTextBytes))
	}
	apiBase, err := r.Board()
	if err != nil {
		return Error(err.Error())
	}
	ask := map[string]any{"risk": p.Risk}
	if p.TimeoutS > 0 {
		ask["timeout_s"] = p.TimeoutS
	}
	payload, _ := json.Marshal(map[string]any{"text": p.Question, "source": r.Source(), "level": "needs_answer", "ask": ask})
	body, err := boardRequest(ctx, http.MethodPost, apiBase.String()+"/api/announce", payload)
	if err != nil {
		return Error(err.Error())
	}
	var res struct {
		ID json.Number `json:"id"`
	}
	if err := json.Unmarshal(body, &res); err != nil || res.ID == "" {
		return Error("bad board response: " + string(body))
	}
	id := res.ID.String()
	ctx, cancel := context.WithTimeout(ctx, AskWaitMax)
	defer cancel()
	tick := time.NewTicker(PollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			// The agent gave up (or the wait ran out): withdraw the question.
			dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _ = boardRequest(dctx, http.MethodDelete, apiBase.String()+"/api/announce/"+url.PathEscape(id), nil)
			dcancel()
			return Text("timeout")
		case <-tick.C:
			body, err := boardRequest(ctx, http.MethodGet, apiBase.String()+"/api/announce/"+url.PathEscape(id), nil)
			if err != nil {
				continue // a missed poll; the board keeps the answer
			}
			var st struct {
				Status string `json:"status"`
				Answer string `json:"answer"`
				By     string `json:"by"`
			}
			if json.Unmarshal(body, &st) != nil {
				continue
			}
			switch {
			case st.Answer == "approved" || st.Answer == "denied":
				return Text(st.Answer + " (by " + st.By + ")")
			case st.Answer == "timeout" || st.Answer == "cancelled":
				return Text(st.Answer)
			case st.Status == "chimed" || st.Status == "skipped" || st.Status == "cancelled":
				return Text("not_asked (" + st.Status + ": the board couldn't say it)")
			}
		}
	}
}

// boardRequest sends one request to the board's API and returns the body of
// a 2xx answer.
func boardRequest(ctx context.Context, method, u string, payload []byte) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("board request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("board returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

func runSetStatus(_ context.Context, r Room, args json.RawMessage) Result {
	var p struct {
		Line  string `json:"line"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return Error("invalid arguments: " + err.Error())
	}
	if strings.TrimSpace(p.Line) == "" {
		return Error("line is required")
	}
	if p.State != "" && !ValidState(p.State) {
		return Error("invalid state: " + p.State)
	}
	if err := r.SetStatus(p.Line, p.State); err != nil {
		return Error(err.Error())
	}
	return Text("ok")
}

func postAnnounce(ctx context.Context, r Room, text, level string, verbatim, wait bool) Result {
	if strings.TrimSpace(text) == "" {
		return Error("text is required")
	}
	if len(text) > maxAnnounceTextBytes {
		return Error(fmt.Sprintf("text too long (%d bytes, max %d)", len(text), maxAnnounceTextBytes))
	}
	apiBase, err := r.Board()
	if err != nil {
		return Error(err.Error())
	}
	source := r.Source()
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
		return Error("request error: " + err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := HTTPClient.Do(req)
	cancel()
	if err != nil {
		return Error("board request failed: " + err.Error())
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Error(fmt.Sprintf("board returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
	}

	var res struct {
		ID     any    `json:"id"`
		Status string `json:"status"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&res); err != nil {
		return Error("bad board response: " + err.Error())
	}
	if res.Status == "" {
		res.Status = "queued"
	}
	if !wait || isTerminalAnnounceStatus(res.Status) {
		if wait {
			return Text(res.Status)
		}
		return Text(fmt.Sprintf("%s (id %v)", res.Status, res.ID))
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

func pollAnnounce(ctx context.Context, apiBase *url.URL, id, lastStatus string) Result {
	deadline := time.NewTimer(WaitTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(PollInterval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return Error("cancelled")
		case <-deadline.C:
			return Text(fmt.Sprintf("still %s after %d s", lastStatus, int(WaitTimeout.Seconds())))
		case <-tick.C:
			reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, apiBase.String()+"/api/announce/"+url.PathEscape(id), nil)
			if err != nil {
				cancel()
				return Error("request error: " + err.Error())
			}
			resp, err := HTTPClient.Do(req)
			cancel()
			if err != nil {
				return Error("board poll failed: " + err.Error())
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return Error(fmt.Sprintf("board returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
			}
			var st struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(body, &st); err != nil {
				return Error("bad board response: " + err.Error())
			}
			if st.Status != "" {
				lastStatus = st.Status
			}
			if isTerminalAnnounceStatus(lastStatus) {
				return Text(lastStatus)
			}
		}
	}
}
