// Package gateway passes other MCP servers' tools on through nexus-mcp, so
// every client (the board, the hub) gets them from the one address and
// token. Each upstream server runs as a child process over stdio. Only the
// tools its config lists are offered, under the names it gives; a server
// that dies takes its tools away until it is running again.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	callTimeout = 30 * time.Second
	backoffMin  = 5 * time.Second
	backoffMax  = 5 * time.Minute
	// A server that ran this long before it stopped starts again from the
	// shortest wait.
	healthyRun = time.Minute
)

// Config is the gateway's file: the upstream servers.
type Config struct {
	Servers []Server `json:"servers"`
}

// Server is one upstream MCP server.
type Server struct {
	// Name, for the log and error messages.
	Name string `json:"name"`
	// Command and its arguments, e.g. ["npx", "-y", "@modelcontextprotocol/server-memory"].
	Command []string `json:"command"`
	// Env adds variables to the child's environment.
	Env map[string]string `json:"env,omitempty"`
	// EnvFiles adds variables read from files (secrets): name -> path.
	EnvFiles map[string]string `json:"env_files,omitempty"`
	// Tools offered, by the upstream name. A tool not listed is not offered.
	Tools map[string]Tool `json:"tools"`
}

// Tool says how one upstream tool is offered.
type Tool struct {
	// As is the offered name; empty: the upstream name.
	As string `json:"as,omitempty"`
	// Description replaces the upstream one; empty: keep it.
	Description string `json:"description,omitempty"`
	// Force sets argument values, whatever the caller sent.
	Force map[string]any `json:"force,omitempty"`
}

// Load reads a config file and checks it.
func Load(path string) (Config, error) {
	var cfg Config
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, cfg.check()
}

func (c Config) check() error {
	offered := map[string]string{}
	names := map[string]bool{}
	for i, s := range c.Servers {
		if s.Name == "" {
			return fmt.Errorf("server %d: no name", i+1)
		}
		if names[s.Name] {
			return fmt.Errorf("server %s: listed twice", s.Name)
		}
		names[s.Name] = true
		if len(s.Command) == 0 {
			return fmt.Errorf("server %s: no command", s.Name)
		}
		if len(s.Tools) == 0 {
			return fmt.Errorf("server %s: no tools listed (only listed tools are offered)", s.Name)
		}
		for up, t := range s.Tools {
			name := t.name(up)
			if other, ok := offered[name]; ok {
				return fmt.Errorf("tool %s: offered by both %s and %s", name, other, s.Name)
			}
			offered[name] = s.Name
		}
	}
	return nil
}

func (t Tool) name(upstream string) string {
	if t.As != "" {
		return t.As
	}
	return upstream
}

// Gateway runs the upstream servers and keeps their tools on an MCP server.
type Gateway struct {
	srv   *mcp.Server
	log   *slog.Logger
	taken func(name string) bool
	// connect opens a server's transport: its child process, or a fake in
	// tests.
	connect func(Server) (mcp.Transport, error)

	mu      sync.Mutex
	running map[string][]string // server -> the tool names it offers now
}

// New makes a gateway that adds tools to srv. taken reports names the
// server already has (its own tools): an upstream tool can't shadow them.
func New(srv *mcp.Server, taken func(string) bool, log *slog.Logger) *Gateway {
	if log == nil {
		log = slog.Default()
	}
	if taken == nil {
		taken = func(string) bool { return false }
	}
	return &Gateway{srv: srv, log: log, taken: taken, connect: command, running: map[string][]string{}}
}

// Start runs every server in cfg until ctx ends, restarting the ones that
// stop.
func (g *Gateway) Start(ctx context.Context, cfg Config) {
	for _, s := range cfg.Servers {
		go g.keep(ctx, s)
	}
}

// Offered lists the tools each server offers now (for the log and tests).
func (g *Gateway) Offered() map[string][]string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string][]string, len(g.running))
	for k, v := range g.running {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func (g *Gateway) keep(ctx context.Context, s Server) {
	wait := backoffMin
	for ctx.Err() == nil {
		started := time.Now()
		err := g.run(ctx, s)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) >= healthyRun {
			wait = backoffMin
		}
		g.log.Warn("MCP gateway: server stopped", "server", s.Name, "err", err, "restart_in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, backoffMax)
	}
}

// run connects to one server, offers its tools, and returns when it ends.
func (g *Gateway) run(ctx context.Context, s Server) error {
	t, err := g.connect(s)
	if err != nil {
		return err
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "nexus-mcp-gateway", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, t, nil)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer cs.Close()

	var upstream []*mcp.Tool
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("list tools: %w", err)
		}
		upstream = append(upstream, tool)
	}
	names := g.offer(s, cs, upstream)
	defer g.withdraw(s, names)

	done := make(chan error, 1)
	go func() { done <- cs.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			err = errors.New("the server closed the connection")
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// offer adds the listed tools of a running server; it returns their names.
func (g *Gateway) offer(s Server, cs *mcp.ClientSession, upstream []*mcp.Tool) []string {
	seen := map[string]bool{}
	var names []string
	for _, ut := range upstream {
		cfg, ok := s.Tools[ut.Name]
		if !ok {
			continue
		}
		seen[ut.Name] = true
		name := cfg.name(ut.Name)
		if g.taken(name) {
			g.log.Warn("MCP gateway: name taken by a built-in tool, not offered", "server", s.Name, "tool", name)
			continue
		}
		schema, ok := objectSchema(ut.InputSchema)
		if !ok {
			g.log.Warn("MCP gateway: tool's input schema is not an object, not offered", "server", s.Name, "tool", ut.Name)
			continue
		}
		desc := ut.Description
		if cfg.Description != "" {
			desc = cfg.Description
		}
		g.srv.AddTool(&mcp.Tool{Name: name, Description: desc, InputSchema: schema, Annotations: ut.Annotations},
			forward(s.Name, ut.Name, cfg.Force, cs))
		names = append(names, name)
	}
	for up := range s.Tools {
		if !seen[up] {
			g.log.Warn("MCP gateway: listed tool not found on the server", "server", s.Name, "tool", up)
		}
	}
	sort.Strings(names)
	g.mu.Lock()
	g.running[s.Name] = names
	g.mu.Unlock()
	g.log.Info("MCP gateway: server running", "server", s.Name, "tools", strings.Join(names, ","))
	return names
}

func (g *Gateway) withdraw(s Server, names []string) {
	g.srv.RemoveTools(names...)
	g.mu.Lock()
	delete(g.running, s.Name)
	g.mu.Unlock()
}

// forward calls the upstream tool with the caller's arguments.
func forward(server, upstream string, force map[string]any, cs *mcp.ClientSession) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := map[string]any{}
		if raw := req.Params.Arguments; len(raw) > 0 && string(raw) != "null" {
			if err := json.Unmarshal(raw, &args); err != nil {
				return failed("arguments are not a JSON object"), nil
			}
		}
		for k, v := range force {
			args[k] = v
		}
		ctx, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: upstream, Arguments: args})
		if err != nil {
			return failed(fmt.Sprintf("%s: %v", server, err)), nil
		}
		return res, nil
	}
}

func failed(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// objectSchema returns the schema as a JSON object of type "object" (what
// AddTool requires); a schema with no type gets it.
func objectSchema(schema any) (map[string]any, bool) {
	if schema == nil {
		return map[string]any{"type": "object"}, true
	}
	data, err := json.Marshal(schema)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	if json.Unmarshal(data, &m) != nil || m == nil {
		return nil, false
	}
	switch m["type"] {
	case nil:
		m["type"] = "object"
	case "object":
	default:
		return nil, false
	}
	return m, true
}

// command starts the server's process.
func command(s Server) (mcp.Transport, error) {
	cmd := exec.Command(s.Command[0], s.Command[1:]...)
	cmd.Env = os.Environ()
	for k, v := range s.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for k, path := range s.EnvFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		cmd.Env = append(cmd.Env, k+"="+strings.TrimSpace(string(data)))
	}
	cmd.Stderr = &logWriter{server: s.Name}
	return &mcp.CommandTransport{Command: cmd}, nil
}

// logWriter passes a child's stderr to the log, line by line.
type logWriter struct {
	server string
	buf    []byte
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	for {
		i := strings.IndexByte(string(w.buf), '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimSpace(string(w.buf[:i])); line != "" {
			slog.Info("MCP gateway: "+w.server, "stderr", line)
		}
		w.buf = w.buf[i+1:]
	}
	if len(w.buf) > 4096 {
		w.buf = w.buf[:0]
	}
	return len(p), nil
}
