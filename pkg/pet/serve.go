package pet

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"nexus/pkg/pluto"
)

// The board's Gemini reaches this agent without the hub (design 5a): nexus-pet
// serves tell_agent and agent_status as an MCP server over HTTP, which the
// board adds as its agent_mcp_url (Bearer: the agent token). With the hub up
// the hub declares its own and drops these (the board may still list them).

type Server struct {
	Name    string
	Token   string
	Version string
	Deliver func(AgentMessage) bool
	Stop    func() bool // nil: can't interrupt
	Room    *DirectRoom
	seq     atomic.Uint64
}

func (p *Server) handler() http.Handler {
	v := p.Version
	if v == "" {
		v = "dev"
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "nexus-pet", Version: v}, nil)
	server.AddTool(&mcp.Tool{Name: pluto.TellAgentName, Description: pluto.TellAgentDescription, InputSchema: pluto.TellAgentSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return jsonResult(p.tellAgent(req.Params.Arguments)), nil
		})
	server.AddTool(&mcp.Tool{Name: pluto.AgentStatusName, Description: pluto.AgentStatusDescription, InputSchema: pluto.AgentStatusSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return jsonResult(p.agentStatus(req.Params.Arguments)), nil
		})
	server.AddTool(&mcp.Tool{Name: pluto.StopAgentName, Description: pluto.StopAgentDescription, InputSchema: pluto.StopAgentSchema},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return jsonResult(p.stopAgent(req.Params.Arguments)), nil
		})
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{JSONResponse: true, DisableLocalhostProtection: true})
	mux := http.NewServeMux()
	authed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if p.Token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(p.Token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		stream.ServeHTTP(w, r)
	})
	mux.Handle("/mcp", authed)
	mux.Handle("/mcp/", authed)
	return mux
}

func jsonResult(v map[string]any) *mcp.CallToolResult {
	data, _ := json.Marshal(v)
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(data)}}}
}

func (p *Server) tellAgent(args json.RawMessage) map[string]any {
	var a pluto.TellAgentArgs
	_ = json.Unmarshal(args, &a)
	if strings.TrimSpace(a.Text) == "" {
		return map[string]any{"status": "error", "detail": "text is empty"}
	}
	if n := strings.TrimSpace(a.Agent); n != "" && !strings.EqualFold(n, p.Name) {
		return map[string]any{"status": "error", "detail": "only " + p.Name + " is reachable from here, not " + n}
	}
	id := "d" + strconv.FormatUint(p.seq.Add(1), 10)
	if p.Deliver(AgentMessage{ID: id, Text: a.Text, Verbatim: a.Verbatim}) {
		return map[string]any{"status": "delivered", "agent": p.Name}
	}
	return map[string]any{"status": "not_listening", "agent": p.Name,
		"detail": p.Name + " is online, but its session is not taking messages (no nexus-pet listen running, and no tmux pane to type into)"}
}

func (p *Server) stopAgent(args json.RawMessage) map[string]any {
	var a struct {
		Agent string `json:"agent"`
	}
	_ = json.Unmarshal(args, &a)
	if n := strings.TrimSpace(a.Agent); n != "" && !strings.EqualFold(n, p.Name) {
		return map[string]any{"status": "error", "detail": "only " + p.Name + " is reachable from here, not " + n}
	}
	if p.Stop == nil || !p.Stop() {
		return map[string]any{"status": "cannot_interrupt", "agent": p.Name,
			"detail": p.Name + "'s session doesn't run in tmux, so it can't be interrupted from here"}
	}
	return map[string]any{"status": "stopping", "agent": p.Name}
}

func (p *Server) agentStatus(args json.RawMessage) map[string]any {
	var a struct {
		Agent string `json:"agent"`
	}
	_ = json.Unmarshal(args, &a)
	if n := strings.TrimSpace(a.Agent); n != "" && !strings.EqualFold(n, p.Name) {
		return map[string]any{"status": "error", "detail": "only " + p.Name + " is reachable from here, not " + n}
	}
	line, state, since := p.Room.status()
	out := map[string]any{"agent": p.Name, "online": true, "state": state, "state_since": agoText(time.Since(since))}
	if line != "" {
		out["doing"] = line
	}
	return out
}

func agoText(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "less than a minute ago"
	case d < 2*time.Minute:
		return "a minute ago"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + " minutes ago"
	}
	return strconv.Itoa(int(d.Hours())) + " hours ago"
}

// ServeHTTP serves until ctx ends. When the address is taken (another
// session of this agent serves it), it tries again every 10 s, so the next
// session takes over when that one exits.
func (p *Server) ServeHTTP(ctx context.Context, addr string, log *slog.Logger) {
	srv := &http.Server{Handler: p.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	warned := false
	for ctx.Err() == nil {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			if !warned {
				log.Warn("Agent MCP for the board not served yet; retrying", "addr", addr, "err", err)
				warned = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
			continue
		}
		log.Info("Serving the agent MCP for the board", "addr", ln.Addr().String(), "path", "/mcp")
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Warn("Agent MCP server stopped", "err", err)
		}
		return
	}
}
