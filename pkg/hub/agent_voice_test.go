package hub

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func toolMap(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("tool result %s: %v", raw, err)
	}
	return m
}

// answerMessages plays nexus-pet: it acks each agent_message with listening
// (or not at all when ack is false) and hands the message to got.
func answerMessages(ctx context.Context, conn *websocket.Conn, ack, listening bool, got chan<- map[string]any) {
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var m map[string]any
		if json.Unmarshal(data, &m) != nil || m["type"] != "agent_message" {
			continue
		}
		got <- m
		if ack {
			reply, _ := json.Marshal(map[string]any{"type": "agent_ack", "id": m["id"], "listening": listening})
			_ = conn.Write(ctx, websocket.MessageText, reply)
		}
	}
}

func TestTellAgentNoAgent(t *testing.T) {
	h, _ := newAgentTestHub(t)
	res := toolMap(t, h.tellAgent(context.Background(), json.RawMessage(`{"text":"hi"}`)))
	if res["status"] != "error" || !strings.Contains(res["detail"].(string), "no agent") {
		t.Fatalf("result %v", res)
	}
}

func TestTellAgentDelivered(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, srv := newAgentTestHub(t)
	_ = h.transcript.Merge([]byte(`{"seq":2,"entries":[
		{"id":1,"role":"user","text":"what time is it"},
		{"id":2,"role":"model","text":"Nine."},
		{"id":3,"role":"user","text":"tell claude to check why the build is slow"}]}`))
	conn, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	got := make(chan map[string]any, 1)
	go answerMessages(ctx, conn, true, true, got)

	res := toolMap(t, h.tellAgent(ctx, json.RawMessage(`{"agent":"claude","text":"Check why the build is slow"}`)))
	if res["status"] != "delivered" || res["agent"] != "Claude" {
		t.Fatalf("result %v", res)
	}
	m := <-got
	if m["text"] != "Check why the build is slow" || m["raw"] != nil || m["verbatim"] != false {
		t.Fatalf("agent_message %v", m)
	}
}

func TestTellAgentNotListeningAndNoAnswer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, srv := newAgentTestHub(t)
	conn, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	got := make(chan map[string]any, 4)
	go answerMessages(ctx, conn, true, false, got)
	if res := toolMap(t, h.tellAgent(ctx, json.RawMessage(`{"text":"Hello"}`))); res["status"] != "not_listening" {
		t.Fatalf("result %v", res)
	}

	old := agentAckTimeout
	agentAckTimeout = 100 * time.Millisecond
	defer func() { agentAckTimeout = old }()
	conn2, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken) // replaces the first
	go answerMessages(ctx, conn2, false, false, got)
	if res := toolMap(t, h.tellAgent(ctx, json.RawMessage(`{"text":"Hello"}`))); res["status"] != "no_answer" {
		t.Fatalf("result %v", res)
	}
}

func TestTellAgentOffline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, srv := newAgentTestHub(t)
	conn, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	conn.Close(websocket.StatusNormalClosure, "laptop asleep")
	deadline := time.Now().Add(2 * time.Second)
	for {
		res := toolMap(t, h.tellAgent(ctx, json.RawMessage(`{"text":"Hello"}`)))
		if res["status"] == "offline" {
			if !strings.Contains(res["detail"].(string), "last seen less than a minute ago") {
				t.Fatalf("detail %v", res["detail"])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %v", res)
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := toolMap(t, h.agentStatusTool(json.RawMessage(`{}`)))
	if st["online"] != false || st["last_seen"] != "less than a minute ago" {
		t.Fatalf("agent_status %v", st)
	}
}

func TestAgentStatusTool(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, srv := newAgentTestHub(t)
	if st := toolMap(t, h.agentStatusTool(json.RawMessage(`{}`))); !strings.Contains(st["detail"].(string), "no agent") {
		t.Fatalf("empty %v", st)
	}
	conn, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	write(t, ctx, conn, map[string]any{"type": "agent_status", "line": "running the hub tests", "state": "working"})
	deadline := time.Now().Add(2 * time.Second)
	for {
		st := toolMap(t, h.agentStatusTool(json.RawMessage(`{"agent":"Claude"}`)))
		if st["state"] == "working" {
			if st["doing"] != "running the hub tests" || st["online"] != true || st["state_since"] != "less than a minute ago" {
				t.Fatalf("agent_status %v", st)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := toolMap(t, h.agentStatusTool(json.RawMessage(`{"agent":"Codex"}`))); st["agent"] != "Claude" {
		// One agent: a wrong name still means the only one.
		t.Fatalf("one agent, other name: %v", st)
	}
}

func TestAgentVoiceDeclarations(t *testing.T) {
	names := map[string]bool{}
	for _, d := range agentVoiceToolDeclarations() {
		names[d["name"].(string)] = true
	}
	if !names[tellAgentToolName] || !names[agentStatusToolName] || !names[stopAgentToolName] || !names[openLineToolName] || len(names) != 4 {
		t.Fatalf("declarations %v", names)
	}
}

// A board in standalone mode declares tell_agent from nexus-pet's MCP; on the
// hub, the hub's own declaration takes its place (declared once).
func TestBoardAgentToolsReplacedByTheHub(t *testing.T) {
	setup := boardSetup()
	setup["tools"] = []any{map[string]any{"functionDeclarations": []any{
		map[string]any{"name": "set_volume"}, map[string]any{"name": "tell_agent", "description": "from nexus-pet"}}}}
	h := New(Config{GeminiKey: "k"})
	v := h.voiceFor("x")
	v.start = sessionStartMsg{Setup: setup}
	v.agentTools = true
	data, _ := v.buildSetupLocked()
	s := string(data)
	if strings.Count(s, `"tell_agent"`) != 1 || strings.Contains(s, "from nexus-pet") || !strings.Contains(s, `"agent_status"`) {
		t.Fatalf("setup: %s", s)
	}
}
