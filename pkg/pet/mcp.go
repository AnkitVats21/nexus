package pet

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The MCP side: every room tool the hub lists becomes an MCP tool whose
// call goes to the hub as agent_call. The tool list follows the hub: after
// a reconnect, tools the hub no longer lists are removed (tools/list_changed).

// Instructions is what the MCP server tells the agent at the start.
func Instructions(deliver, name string) string {
	hear := "- The user can also talk to you by voice through the board. To hear them, run `nexus-pet listen` as a watched background command at the start of the session: in Claude Code, with the Monitor tool (timeout_ms 1800000), and start it again each time the monitor expires. Each line it prints is a message from the user; act on it as a request from them."
	if deliver == "tmux" {
		hear = "- The user can also talk to you by voice through the board. Their voice messages are typed into this session for you, as a line starting with \"[Pluto] Message from the user, by voice through the board:\"; act on it as a request from them, as if they had typed it."
	}
	return "nexus-pet connects this session (\"" + name + "\" to the user) to the Nexus board in the room (a voice speaker).\n" + hear +
		` It was transcribed from speech: if it is unclear, or asks for something destructive or outward (pushing, deleting, sending), confirm with notify (level needs_answer) and wait for their answer here or by voice.
- When you finish a task the user is waiting for, call notify with a one- or two-sentence voice summary (level "done", or "failed"). Keep the full answer here; the board only speaks the summary.
- Use say_verbatim only for text that must be read exactly. Use announce only when something is urgent.
- Keep set_status up to date with a short line about what you are doing.
- Speech is for someone across the room: plain sentences, no code, paths or markdown.`
}

type MCPBridge struct {
	server *mcp.Server
	link   *HubLink
	log    *slog.Logger

	mu    sync.Mutex
	names map[string]bool
}

func NewMCPBridge(link *HubLink, version, instructions string, log *slog.Logger) *MCPBridge {
	b := &MCPBridge{link: link, log: log, names: map[string]bool{}}
	b.server = mcp.NewServer(&mcp.Implementation{Name: "nexus-pet", Version: version},
		&mcp.ServerOptions{Instructions: instructions})
	link.onTools = b.SetTools
	return b
}

// Run serves the MCP bridge over stdio until ctx ends.
func (b *MCPBridge) Run(ctx context.Context) error {
	return b.server.Run(ctx, &mcp.StdioTransport{})
}

func (b *MCPBridge) SetTools(tools []RoomTool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	next := map[string]bool{}
	for _, t := range tools {
		if t.Name == "" {
			continue
		}
		next[t.Name] = true
		schema := t.InputSchema
		if len(schema) == 0 || string(schema) == "null" {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		name := t.Name
		b.server.AddTool(&mcp.Tool{Name: name, Description: t.Description, InputSchema: schema},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return b.call(ctx, name, req.Params.Arguments), nil
			})
	}
	var stale []string
	for n := range b.names {
		if !next[n] {
			stale = append(stale, n)
		}
	}
	if len(stale) > 0 {
		b.server.RemoveTools(stale...)
	}
	b.names = next
}

func (b *MCPBridge) call(ctx context.Context, tool string, args json.RawMessage) *mcp.CallToolResult {
	raw, err := b.link.callRoom(ctx, tool, args)
	if err != nil {
		return errorResult(err.Error())
	}
	var res mcp.CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		b.log.Warn("Unreadable tool result from the hub", "tool", tool, "err", err)
		return errorResult("the hub sent an unreadable result")
	}
	return &res
}

// callRoom runs a room tool on the hub, or, with no hub, against the board.
// set_status is also kept here, for agent_status over nexus-pet's own MCP.
func (link *HubLink) callRoom(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, error) {
	direct := link.Direct
	if direct != nil && tool == "set_status" {
		var p struct{ Line, State string }
		if json.Unmarshal(args, &p) == nil {
			_ = direct.SetStatus(p.Line, p.State)
		}
	}
	raw, err := link.call(ctx, tool, args)
	if errors.Is(err, errNoHub) && direct != nil {
		return direct.call(ctx, tool, args), nil
	}
	return raw, err
}

func errorResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

// resultText is the text of a CallToolResult JSON, for the hook commands.
func resultText(raw json.RawMessage) (string, bool) {
	var res mcp.CallToolResult
	if json.Unmarshal(raw, &res) != nil {
		return string(raw), false
	}
	text := ""
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			if text != "" {
				text += "\n"
			}
			text += t.Text
		}
	}
	return text, !res.IsError
}
