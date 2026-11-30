package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"nexus/pkg/pluto"
)

const testAgentToken = "test-agent-token"

type fakeBoardAPI struct {
	mu       sync.Mutex
	posts    []map[string]any
	statuses []string
	pollIdx  int
	postErr  int
	postBody string
}

func newFakeBoardAPI(t *testing.T) (*fakeBoardAPI, *httptest.Server) {
	t.Helper()
	fb := &fakeBoardAPI{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/announce":
			fb.mu.Lock()
			errCode := fb.postErr
			errBody := fb.postBody
			fb.mu.Unlock()
			if errCode != 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(errCode)
				w.Write([]byte(errBody))
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, `{"error":"bad json"}`, http.StatusBadRequest)
				return
			}
			fb.mu.Lock()
			fb.posts = append(fb.posts, body)
			id := len(fb.posts) + 6 // first id is 7
			fb.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"id": id, "status": "queued"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/announce/"):
			fb.mu.Lock()
			st := "queued"
			if len(fb.statuses) > 0 {
				if fb.pollIdx < len(fb.statuses) {
					st = fb.statuses[fb.pollIdx]
					fb.pollIdx++
				} else {
					st = fb.statuses[len(fb.statuses)-1]
				}
			}
			fb.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"status": st})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return fb, srv
}

func newAgentTestHub(t *testing.T) (*Hub, *httptest.Server) {
	t.Helper()
	h := New(Config{
		Version:     "test",
		Tokens:      []string{testToken},
		AgentTokens: []string{testAgentToken},
	})
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)
	return h, srv
}

func connectAgent(t *testing.T, ctx context.Context, hubURL, id, name, token string) (*websocket.Conn, map[string]any) {
	t.Helper()
	conn := dial(t, ctx, "ws"+strings.TrimPrefix(hubURL, "http")+EdgePath)
	write(t, ctx, conn, map[string]any{
		"type":  "hello",
		"proto": 2,
		"id":    id,
		"name":  name,
		"kind":  "agent",
		"token": token,
		"roles": map[string]any{
			"agent": map[string]any{"app": "claude-code", "interrupt": "tmux"},
		},
	})
	return conn, read(t, ctx, conn)
}

func getHubStatus(t *testing.T, hubURL string) map[string]any {
	t.Helper()
	resp, err := http.Get(hubURL + "/hub/status")
	if err != nil {
		t.Fatalf("GET /hub/status: %v", err)
	}
	defer resp.Body.Close()
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode /hub/status: %v", err)
	}
	return m
}

func TestAgentWelcomeTools(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srv := newAgentTestHub(t)

	conn, welcome := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	if welcome["type"] != "welcome" || welcome["proto"] != float64(2) {
		t.Fatalf("welcome: %v", welcome)
	}
	tools, ok := welcome["room_tools"].([]any)
	if !ok || len(tools) != 7 {
		t.Fatalf("room_tools: %v", welcome["room_tools"])
	}
	want := map[string]bool{"notify": false, "announce": false, "say_verbatim": false, "ask": false, "set_status": false, "capabilities": false, "reply": false}
	for _, raw := range tools {
		tool := raw.(map[string]any)
		name, _ := tool["name"].(string)
		if _, exists := want[name]; !exists {
			t.Fatalf("unexpected tool %q", name)
		}
		want[name] = true
		if tool["risk"] != "read" {
			t.Fatalf("tool %s risk = %v, want read", name, tool["risk"])
		}
		if _, ok := tool["input_schema"].(map[string]any); !ok {
			t.Fatalf("tool %s missing input_schema: %v", name, tool["input_schema"])
		}
	}
	for name, seen := range want {
		if !seen {
			t.Fatalf("missing tool %q in welcome", name)
		}
	}
}

func TestAgentAndBoardTokenIsolation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srv := newAgentTestHub(t)

	// Agent using board token must be rejected.
	ac, reply := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testToken)
	if reply["type"] != "rejected" {
		t.Fatalf("agent with board token: got %v, want rejected", reply)
	}
	if _, _, err := ac.Read(ctx); websocket.CloseStatus(err) != closeRejected {
		t.Fatalf("agent close status = %v, want %v", websocket.CloseStatus(err), closeRejected)
	}

	// Board using agent token must be rejected.
	bc, reply := connectBoard(t, ctx, srv.URL, nil, testAgentToken)
	if reply["type"] != "rejected" {
		t.Fatalf("board with agent token: got %v, want rejected", reply)
	}
	if _, _, err := bc.Read(ctx); websocket.CloseStatus(err) != closeRejected {
		t.Fatalf("board close status = %v, want %v", websocket.CloseStatus(err), closeRejected)
	}
}

func TestAgentNotifyAndVariants(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srv := newAgentTestHub(t)
	fb, boardHTTP := newFakeBoardAPI(t)

	boardConn, bw := connectBoard(t, ctx, srv.URL, boardHTTP, testToken)
	if bw["type"] != "welcome" {
		t.Fatalf("board welcome: %v", bw)
	}
	defer boardConn.Close(websocket.StatusNormalClosure, "done")

	ac, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	defer ac.Close(websocket.StatusNormalClosure, "done")

	// notify
	write(t, ctx, ac, map[string]any{
		"type": "agent_call", "id": "c1", "tool": "notify",
		"args": map[string]any{"text": "tests passed"},
	})
	res := read(t, ctx, ac)
	if res["type"] != "agent_result" || res["id"] != "c1" {
		t.Fatalf("agent_result: %v", res)
	}
	result := res["result"].(map[string]any)
	if result["isError"] != false {
		t.Fatalf("isError = %v, want false: %v", result["isError"], result)
	}
	text := result["content"].([]any)[0].(map[string]any)["text"].(string)
	if text != "queued (id 7)" {
		t.Fatalf("text = %q, want %q", text, "queued (id 7)")
	}

	fb.mu.Lock()
	if len(fb.posts) != 1 {
		fb.mu.Unlock()
		t.Fatalf("posts = %d, want 1", len(fb.posts))
	}
	p := fb.posts[0]
	fb.mu.Unlock()
	if p["text"] != "tests passed" || p["source"] != "Claude" || p["level"] != "info" || p["verbatim"] != false {
		t.Fatalf("board got post %v", p)
	}

	// announce -> level=urgent; say_verbatim -> verbatim=true
	write(t, ctx, ac, map[string]any{"type": "agent_call", "id": "c2", "tool": "announce", "args": map[string]any{"text": "build broken"}})
	r2 := read(t, ctx, ac)
	if r2["result"].(map[string]any)["isError"] != false {
		t.Fatalf("announce failed: %v", r2)
	}
	write(t, ctx, ac, map[string]any{"type": "agent_call", "id": "c3", "tool": "say_verbatim", "args": map[string]any{"text": "hello room"}})
	r3 := read(t, ctx, ac)
	if r3["result"].(map[string]any)["isError"] != false {
		t.Fatalf("say_verbatim failed: %v", r3)
	}

	fb.mu.Lock()
	if len(fb.posts) != 3 {
		fb.mu.Unlock()
		t.Fatalf("posts = %d, want 3", len(fb.posts))
	}
	p2, p3 := fb.posts[1], fb.posts[2]
	fb.mu.Unlock()
	if p2["level"] != "urgent" || p3["verbatim"] != true || p3["level"] != "info" {
		t.Fatalf("unexpected variant posts: p2=%v p3=%v", p2, p3)
	}

	// Board 503 -> isError: true with status and body
	fb.mu.Lock()
	fb.postErr = http.StatusServiceUnavailable
	fb.postBody = `{"error":"queue full"}`
	fb.mu.Unlock()
	write(t, ctx, ac, map[string]any{"type": "agent_call", "id": "c4", "tool": "notify", "args": map[string]any{"text": "hi"}})
	r4 := read(t, ctx, ac)["result"].(map[string]any)
	if r4["isError"] != true {
		t.Fatalf("503 should be isError:true, got %v", r4)
	}
	errTxt := r4["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(errTxt, "503") || !strings.Contains(errTxt, "queue full") {
		t.Fatalf("503 error text = %q", errTxt)
	}
}

func TestAgentNotifyWait(t *testing.T) {
	origPoll := pluto.PollInterval
	pluto.PollInterval = 20 * time.Millisecond
	t.Cleanup(func() { pluto.PollInterval = origPoll })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srv := newAgentTestHub(t)
	fb, boardHTTP := newFakeBoardAPI(t)
	fb.statuses = []string{"queued", "spoken"}

	boardConn, _ := connectBoard(t, ctx, srv.URL, boardHTTP, testToken)
	defer boardConn.Close(websocket.StatusNormalClosure, "done")

	ac, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	defer ac.Close(websocket.StatusNormalClosure, "done")

	write(t, ctx, ac, map[string]any{
		"type": "agent_call", "id": "w1", "tool": "notify",
		"args": map[string]any{"text": "done", "wait": true},
	})
	res := read(t, ctx, ac)["result"].(map[string]any)
	if res["isError"] != false {
		t.Fatalf("wait failed: %v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if text != "spoken" {
		t.Fatalf("text = %q, want spoken", text)
	}
}

func TestAgentNotifyNoBoard(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srv := newAgentTestHub(t)

	ac, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	defer ac.Close(websocket.StatusNormalClosure, "done")

	write(t, ctx, ac, map[string]any{
		"type": "agent_call", "id": "nb1", "tool": "notify",
		"args": map[string]any{"text": "hello"},
	})
	res := read(t, ctx, ac)["result"].(map[string]any)
	if res["isError"] != true {
		t.Fatalf("expected isError:true, got %v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if text != "the board is not connected to the hub" {
		t.Fatalf("text = %q", text)
	}
}

func TestAgentStatusAndRegistry(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srv := newAgentTestHub(t)

	ac, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	defer ac.Close(websocket.StatusNormalClosure, "done")

	write(t, ctx, ac, map[string]any{"type": "agent_status", "line": "running tests", "state": "working"})
	// Also send an invalid state; state should stay "working".
	write(t, ctx, ac, map[string]any{"type": "agent_status", "line": "still running", "state": "bogus"})

	// set_status tool call
	write(t, ctx, ac, map[string]any{
		"type": "agent_call", "id": "s1", "tool": "set_status",
		"args": map[string]any{"line": "all green", "state": "done"},
	})
	res := read(t, ctx, ac)["result"].(map[string]any)
	if res["isError"] != false || res["content"].([]any)[0].(map[string]any)["text"] != "ok" {
		t.Fatalf("set_status result: %v", res)
	}

	st := getHubStatus(t, srv.URL)
	agents := st["agents"].([]any)
	if len(agents) != 1 {
		t.Fatalf("agents = %v", agents)
	}
	a := agents[0].(map[string]any)
	if a["id"] != "agent-claude" || a["name"] != "Claude" || a["app"] != "claude-code" ||
		a["online"] != true || a["state"] != "done" || a["line"] != "all green" {
		t.Fatalf("agent status = %v", a)
	}
	if _, err := time.Parse(time.RFC3339, fmt.Sprint(a["last_seen"])); err != nil {
		t.Fatalf("bad last_seen %v: %v", a["last_seen"], err)
	}
}

func TestAgentReconnectAndDrop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srv := newAgentTestHub(t)

	c1, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	c2, w2 := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	if w2["type"] != "welcome" {
		t.Fatalf("second connect welcome: %v", w2)
	}
	if _, _, err := c1.Read(ctx); websocket.CloseStatus(err) != closeReplaced {
		t.Fatalf("first conn close status = %v, want %v", websocket.CloseStatus(err), closeReplaced)
	}

	// Close second connection and wait for hub to mark it offline.
	c2.Close(websocket.StatusNormalClosure, "bye")
	deadline := time.Now().Add(2 * time.Second)
	for {
		st := getHubStatus(t, srv.URL)
		agents := st["agents"].([]any)
		a := agents[0].(map[string]any)
		if a["online"] == false {
			if _, err := time.Parse(time.RFC3339, fmt.Sprint(a["last_seen"])); err != nil {
				t.Fatalf("last_seen missing/invalid after drop: %v", a["last_seen"])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent still online after drop: %v", a)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
