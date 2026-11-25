package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// fakeHub speaks the hub's side of the agent role: welcome with room tools,
// agent_result for every agent_call, and it records what it got.
type fakeHub struct {
	t     *testing.T
	tools []roomTool
	mu    sync.Mutex
	hello map[string]any
	calls []map[string]any
	stats []map[string]any
	acks  []map[string]any
	conns int
	push  chan []byte // messages to send to the agent
}

func (f *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := r.Context()
	_, data, err := conn.Read(ctx)
	if err != nil {
		return
	}
	f.mu.Lock()
	f.conns++
	_ = json.Unmarshal(data, &f.hello)
	f.mu.Unlock()
	welcome, _ := json.Marshal(map[string]any{"type": "welcome", "hub": "nexus-hub test", "proto": 2, "room_tools": f.tools})
	_ = conn.Write(ctx, websocket.MessageText, welcome)
	if f.push != nil {
		go func() {
			for m := range f.push {
				_ = conn.Write(ctx, websocket.MessageText, m)
			}
		}()
	}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		f.mu.Lock()
		switch m["type"] {
		case "agent_call":
			f.calls = append(f.calls, m)
		case "agent_status":
			f.stats = append(f.stats, m)
		case "agent_ack":
			f.acks = append(f.acks, m)
		}
		f.mu.Unlock()
		if m["type"] == "agent_call" {
			args, _ := json.Marshal(m["args"])
			res, _ := json.Marshal(map[string]any{"type": "agent_result", "id": m["id"],
				"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "queued: " + string(args)}}, "isError": false}})
			_ = conn.Write(ctx, websocket.MessageText, res)
		}
	}
}

func startPet(t *testing.T, f *fakeHub) (*hubLink, *mcpBridge, context.Context) {
	link, bridge, ctx, _ := startPetListening(t, f)
	return link, bridge, ctx
}

func startPetListening(t *testing.T, f *fakeHub) (*hubLink, *mcpBridge, context.Context, *listeners) {
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	link := newHubLink(linkConfig{HubURL: "ws" + strings.TrimPrefix(srv.URL, "http") + edgePath,
		ID: "agent-test", Name: "Claude", App: "claude-code", Interrupt: "none", Token: "tok", Version: "test"}, log)
	bridge := newMCPBridge(link, "test", instructionsFor("listen", "Claude"), log)
	ls := newListeners()
	link.onMessage = ls.deliver
	go link.run(ctx)
	if !link.waitReady(5 * time.Second) {
		t.Fatal("no welcome")
	}
	return link, bridge, ctx, ls
}

var notifyTool = roomTool{Name: "notify", Description: "Say something on the board", Risk: "read",
	InputSchema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`)}

func TestHelloAndTools(t *testing.T) {
	f := &fakeHub{t: t, tools: []roomTool{notifyTool}}
	_, bridge, ctx := startPet(t, f)

	f.mu.Lock()
	hello := f.hello
	f.mu.Unlock()
	if hello["kind"] != "agent" || hello["id"] != "agent-test" || hello["name"] != "Claude" || hello["token"] != "tok" {
		t.Fatalf("hello %v", hello)
	}
	if role, _ := hello["roles"].(map[string]any)["agent"].(map[string]any); role["app"] != "claude-code" || role["interrupt"] != "none" {
		t.Fatalf("agent role %v", hello["roles"])
	}

	ct, st := mcp.NewInMemoryTransports()
	go bridge.server.Run(ctx, st)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "notify" {
		t.Fatalf("tools %+v err %v", list, err)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "notify", Arguments: map[string]any{"text": "Tests pass"}})
	if err != nil || res.IsError {
		t.Fatalf("call %+v err %v", res, err)
	}
	if got := res.Content[0].(*mcp.TextContent).Text; got != `queued: {"text":"Tests pass"}` {
		t.Fatalf("result text %q", got)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 1 || f.calls[0]["tool"] != "notify" {
		t.Fatalf("calls %v", f.calls)
	}
}

func TestToolsFollowTheHub(t *testing.T) {
	f := &fakeHub{t: t, tools: []roomTool{notifyTool, {Name: "set_status", Risk: "read"}}}
	_, bridge, _ := startPet(t, f)
	bridge.setTools([]roomTool{notifyTool}) // a later welcome without set_status
	bridge.mu.Lock()
	defer bridge.mu.Unlock()
	if !bridge.names["notify"] || bridge.names["set_status"] || len(bridge.names) != 1 {
		t.Fatalf("names %v", bridge.names)
	}
}

func TestCallWithoutHub(t *testing.T) {
	link := newHubLink(linkConfig{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := link.call(context.Background(), "notify", nil); err != errNoHub {
		t.Fatalf("err %v", err)
	}
}

func TestLocalSocketForHooks(t *testing.T) {
	f := &fakeHub{t: t, tools: []roomTool{notifyTool}}
	link, _, ctx := startPet(t, f)
	path := filepath.Join(t.TempDir(), "agent-test.sock")
	go serveLocal(ctx, path, link, newListeners(), slog.New(slog.NewTextHandler(io.Discard, nil))) // no listeners here
	var reply localReply
	var err error
	for i := 0; i < 50; i++ { // the listener starts in a goroutine
		if reply, err = askLocal(path, localRequest{Op: "notify", Text: "Claude needs you", Level: "needs_answer"}); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || !reply.OK || !strings.Contains(reply.Text, `"level":"needs_answer"`) {
		t.Fatalf("notify reply %+v err %v", reply, err)
	}
	if reply, err = askLocal(path, localRequest{Op: "status", Line: "Running tests", State: "working"}); err != nil || !reply.OK {
		t.Fatalf("status reply %+v err %v", reply, err)
	}
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.stats) != 1 || f.stats[0]["line"] != "Running tests" || f.stats[0]["state"] != "working" {
		t.Fatalf("status messages %v", f.stats)
	}
	if _, err := askLocal(filepath.Join(t.TempDir(), "none.sock"), localRequest{Op: "status"}); err == nil {
		t.Fatal("expected an error with no mcp running")
	}
}

// syncBuffer collects listen's output across goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for " + what)
}

func TestMessageReachesListener(t *testing.T) {
	f := &fakeHub{t: t, tools: []roomTool{notifyTool}, push: make(chan []byte, 4)}
	link, _, ctx, ls := startPetListening(t, f)
	path := filepath.Join(t.TempDir(), "agent-test.sock")
	go serveLocal(ctx, path, link, ls, slog.New(slog.NewTextHandler(io.Discard, nil)))

	ackCount := func() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.acks) }

	// Nobody listening yet: the hub hears listening=false.
	f.push <- []byte(`{"type":"agent_message","id":"m1","text":"Check the build"}`)
	waitFor(t, "the first ack", func() bool { return ackCount() == 1 })

	out := &syncBuffer{}
	lctx, stopListen := context.WithCancel(ctx)
	defer stopListen()
	go listen(lctx, path, out, io.Discard)
	waitFor(t, "the listener", func() bool { return ls.count() == 1 })

	f.push <- []byte(`{"type":"agent_message","id":"m2","text":"Check why the dashboard build is slow"}`)
	waitFor(t, "the second ack", func() bool { return ackCount() == 2 })
	waitFor(t, "the printed line", func() bool { return strings.Contains(out.String(), "\n") })

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.acks[0]["id"] != "m1" || f.acks[0]["listening"] != false {
		t.Fatalf("first ack %v", f.acks[0])
	}
	if f.acks[1]["id"] != "m2" || f.acks[1]["listening"] != true {
		t.Fatalf("second ack %v", f.acks[1])
	}
	want := `[Pluto] Message from the user, by voice through the board: Check why the dashboard build is slow` + "\n"
	if out.String() != want {
		t.Fatalf("listen printed %q", out.String())
	}
}

func TestTypeIntoPane(t *testing.T) {
	var got [][]string
	oldRun, oldPause := tmuxRun, typePause
	tmuxRun = func(args ...string) ([]byte, error) { got = append(got, args); return nil, nil }
	typePause = 0
	t.Cleanup(func() { tmuxRun, typePause = oldRun, oldPause })

	if err := typeIntoPane("%7", agentMessage{ID: "m1", Text: "Check the build\nthen push"}); err != nil {
		t.Fatal(err)
	}
	want := `[Pluto] Message from the user, by voice through the board: Check the build then push`
	if len(got) != 2 || strings.Join(got[0], " ") != "send-keys -t %7 -l "+want || strings.Join(got[1], " ") != "send-keys -t %7 Enter" {
		t.Fatalf("tmux calls %q", got)
	}
}

func TestFindPaneFromAncestors(t *testing.T) {
	t.Setenv("TMUX_PANE", "")
	oldRun := tmuxRun
	t.Cleanup(func() { tmuxRun = oldRun })
	gp := parentPID(os.Getppid()) // the test binary's grandparent stands in for the pane's shell
	if gp <= 1 {
		t.Skip("no grandparent process")
	}
	tmuxRun = func(args ...string) ([]byte, error) {
		return []byte("99999999 %1\n" + strconv.Itoa(gp) + " %42\n"), nil
	}
	if p, err := findPane(); err != nil || p != "%42" {
		t.Fatalf("pane %q err %v", p, err)
	}
	t.Setenv("TMUX_PANE", "%3")
	if p, _ := findPane(); p != "%3" {
		t.Fatalf("pane %q, want $TMUX_PANE", p)
	}
}

func TestListenOrTypeFallsBackToThePane(t *testing.T) {
	var typed int
	fail := false
	oldRun, oldPause := tmuxRun, typePause
	tmuxRun = func(args ...string) ([]byte, error) {
		if fail {
			return nil, io.ErrClosedPipe
		}
		typed++
		return nil, nil
	}
	typePause = 0
	t.Cleanup(func() { tmuxRun, typePause = oldRun, oldPause })
	deliver := listenOrType(newListeners(), "%7", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !deliver(agentMessage{ID: "m1", Text: "hi"}) || typed != 2 {
		t.Fatalf("no listener: typed %d calls", typed)
	}
	fail = true
	if deliver(agentMessage{ID: "m2", Text: "hi"}) {
		t.Fatal("a failed send-keys counted as delivered")
	}
}

func TestDropEventJSON(t *testing.T) {
	got := dropEventJSON([]string{"Tests", `{"type":"agent-turn-complete","last-assistant-message":"OK"}`, "pass", "{not json"})
	if strings.Join(got, " ") != "Tests pass {not json" {
		t.Fatalf("%q", got)
	}
}
