package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeBoard answers /api/announce like the board's Announcer.
type fakeBoard struct {
	mu   sync.Mutex
	got  []map[string]any
	srv  *httptest.Server
	down bool
}

func newFakeBoard(t *testing.T) *fakeBoard {
	b := &fakeBoard{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/announce" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		b.mu.Lock()
		b.got = append(b.got, m)
		b.mu.Unlock()
		_, _ = w.Write([]byte(`{"id":7,"status":"queued"}`))
	}))
	t.Cleanup(b.srv.Close)
	return b
}

// With no hub, a room tool goes straight to the board, from the same table.
func TestDirectRoomWithoutHub(t *testing.T) {
	board := newFakeBoard(t)
	link := newHubLink(linkConfig{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	link.direct = newDirectRoom(board.srv.URL, "Codex")

	raw, err := link.callRoom(context.Background(), "notify", json.RawMessage(`{"text":"Tests pass","level":"done"}`))
	if err != nil {
		t.Fatal(err)
	}
	if text, ok := resultText(raw); !ok || !strings.HasPrefix(text, "queued") {
		t.Fatalf("result %s", raw)
	}
	board.mu.Lock()
	got := board.got
	board.mu.Unlock()
	if len(got) != 1 || got[0]["source"] != "Codex" || got[0]["level"] != "done" || got[0]["text"] != "Tests pass" {
		t.Fatalf("board got %v", got)
	}

	if _, err := link.callRoom(context.Background(), "set_status", json.RawMessage(`{"line":"Running the tests","state":"working"}`)); err != nil {
		t.Fatal(err)
	}
	if line, state, _ := link.direct.status(); line != "Running the tests" || state != "working" {
		t.Fatalf("status %q %q", line, state)
	}
	if names := len(localTools()); names < 4 {
		t.Fatalf("local tools %d", names)
	}
}

func TestBoardUnreachableIsAnError(t *testing.T) {
	link := newHubLink(linkConfig{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	link.direct = newDirectRoom("http://127.0.0.1:1", "Codex")
	raw, _ := link.callRoom(context.Background(), "notify", json.RawMessage(`{"text":"hi"}`))
	if _, ok := resultText(raw); ok {
		t.Fatalf("expected an error result, got %s", raw)
	}
}

// The board's Gemini (no hub) reaches the agent through nexus-pet's HTTP MCP.
func TestPetServerTellAgent(t *testing.T) {
	var delivered []agentMessage
	listening := true
	pet := &petServer{name: "Claude", token: "tok", room: newDirectRoom("", "Claude"),
		deliver: func(m agentMessage) bool { delivered = append(delivered, m); return listening }}
	_ = pet.room.SetStatus("Running the host tests", "working")
	srv := httptest.NewServer(pet.handler())
	t.Cleanup(srv.Close)

	// No token: refused.
	resp, err := http.Post(srv.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %v %v", resp.StatusCode, err)
	}
	resp.Body.Close()

	ctx := context.Background()
	tr := &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{"tok"}}}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "board"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 3 {
		t.Fatalf("tools %+v %v", list, err)
	}
	call := func(name string, args map[string]any) map[string]any {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out)
		return out
	}
	if out := call("tell_agent", map[string]any{"agent": "claude", "text": "Check the build"}); out["status"] != "delivered" {
		t.Fatalf("tell_agent %v", out)
	}
	if len(delivered) != 1 || delivered[0].Text != "Check the build" {
		t.Fatalf("delivered %v", delivered)
	}
	listening = false
	if out := call("tell_agent", map[string]any{"text": "Again"}); out["status"] != "not_listening" {
		t.Fatalf("tell_agent %v", out)
	}
	if out := call("tell_agent", map[string]any{"agent": "Codex", "text": "Hi"}); out["status"] != "error" {
		t.Fatalf("wrong agent %v", out)
	}
	if out := call("agent_status", nil); out["state"] != "working" || out["doing"] != "Running the host tests" || out["online"] != true {
		t.Fatalf("agent_status %v", out)
	}
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}
