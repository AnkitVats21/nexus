package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type echoArgs struct {
	Text  string `json:"text"`
	Limit int    `json:"limit,omitempty"`
}

// upstream is a fake MCP server with three tools; stop ends it.
func upstream(t *testing.T) (mcp.Transport, context.CancelFunc) {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
	echo := func(_ context.Context, _ *mcp.CallToolRequest, a *echoArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("%s/%d", a.Text, a.Limit)}}}, nil, nil
	}
	mcp.AddTool(srv, &mcp.Tool{Name: "echo", Description: "Echoes"}, echo)
	mcp.AddTool(srv, &mcp.Tool{Name: "secret", Description: "Not listed"}, echo)
	mcp.AddTool(srv, &mcp.Tool{Name: "weather", Description: "Clashes with a built-in"}, echo)
	ct, st := mcp.NewInMemoryTransports()
	ctx, stop := context.WithCancel(context.Background())
	go srv.Run(ctx, st)
	return ct, stop
}

// front is the gateway's own server, and a client connected to it.
func front(t *testing.T) (*mcp.Server, func() *mcp.ClientSession) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "nexus-mcp", Version: "1"}, nil)
	return srv, func() *mcp.ClientSession {
		ct, st := mcp.NewInMemoryTransports()
		go srv.Run(context.Background(), st)
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		return cs
	}
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	var names []string
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, tool.Name)
	}
	sort.Strings(names)
	return names
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestGatewayOffersListedToolsAndForwardsCalls(t *testing.T) {
	srv, connect := front(t)
	g := New(srv, func(name string) bool { return name == "weather" }, nil)
	transport, stop := upstream(t)
	defer stop()
	g.connect = func(Server) (mcp.Transport, error) { return transport, nil }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g.Start(ctx, Config{Servers: []Server{{
		Name:    "fake",
		Command: []string{"unused"},
		Tools: map[string]Tool{
			"echo":    {As: "fake_echo", Description: "Echoes text", Force: map[string]any{"limit": 7}},
			"weather": {},
			"missing": {},
		},
	}}})
	waitFor(t, "the tools", func() bool { return len(g.Offered()["fake"]) > 0 })

	cs := connect()
	// Only the listed tool, renamed; "secret" isn't listed, "weather" is
	// a built-in's name, "missing" isn't on the server.
	if got := strings.Join(toolNames(t, cs), ","); got != "fake_echo" {
		t.Fatalf("tools: %s", got)
	}
	for tool := range cs.Tools(ctx, nil) {
		if tool.Description != "Echoes text" {
			t.Errorf("description %q", tool.Description)
		}
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake_echo", Arguments: map[string]any{"text": "hi", "limit": 1}})
	if err != nil {
		t.Fatal(err)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; res.IsError || text != "hi/7" {
		t.Fatalf("call: %v %q", res.IsError, text)
	}
}

func TestGatewayWithdrawsToolsOfAStoppedServer(t *testing.T) {
	srv, connect := front(t)
	g := New(srv, nil, nil)
	transport, stop := upstream(t)
	g.connect = func(Server) (mcp.Transport, error) { return transport, nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g.Start(ctx, Config{Servers: []Server{{Name: "fake", Command: []string{"x"}, Tools: map[string]Tool{"echo": {}}}}})
	waitFor(t, "the tools", func() bool { return len(g.Offered()["fake"]) == 1 })

	stop()
	waitFor(t, "the tools to go", func() bool { return len(g.Offered()["fake"]) == 0 })
	if got := toolNames(t, connect()); len(got) != 0 {
		t.Fatalf("tools after the server stopped: %v", got)
	}
}

func TestConfigCheck(t *testing.T) {
	for _, tc := range []struct {
		cfg  string
		want string
	}{
		{`{"servers":[{"name":"a","command":["x"],"tools":{"t":{}}}]}`, ""},
		{`{"servers":[{"command":["x"],"tools":{"t":{}}}]}`, "no name"},
		{`{"servers":[{"name":"a","tools":{"t":{}}}]}`, "no command"},
		{`{"servers":[{"name":"a","command":["x"]}]}`, "no tools"},
		{`{"servers":[{"name":"a","command":["x"],"tools":{"t":{}}},{"name":"b","command":["y"],"tools":{"u":{"as":"t"}}}]}`, "offered by both"},
	} {
		var cfg Config
		if err := json.Unmarshal([]byte(tc.cfg), &cfg); err != nil {
			t.Fatal(err)
		}
		err := cfg.check()
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: got %v, want %q", tc.cfg, err, tc.want)
		}
	}
}

func TestObjectSchema(t *testing.T) {
	if m, ok := objectSchema(nil); !ok || m["type"] != "object" {
		t.Fatal("nil schema")
	}
	if m, ok := objectSchema(map[string]any{"properties": map[string]any{}}); !ok || m["type"] != "object" {
		t.Fatal("schema without a type")
	}
	if _, ok := objectSchema(map[string]any{"type": "string"}); ok {
		t.Fatal("string schema accepted")
	}
}
