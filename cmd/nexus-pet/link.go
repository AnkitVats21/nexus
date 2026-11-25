package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/grandcat/zeroconf"

	"nexus/pkg/pluto"
)

// The hub link: one WebSocket to nexus-hub as an edge with the agent role
// (docs/PROTOCOL.md, "Agents"). The hub lists its room tools in welcome;
// nexus-pet has no tool list of its own, so a new hub tool needs no change
// here.

const (
	hubProto    = 2
	edgePath    = "/hub/edge"
	callTimeout = pluto.AskWaitMax + time.Minute // ask waits for the user (notify with wait: 90 s)
	browseFor   = 3 * time.Second
)

type roomTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	Risk        string          `json:"risk"`
}

// agentMessage is the user talking to the agent, through Gemini on the hub.
type agentMessage struct {
	ID       string `json:"id"`
	Text     string `json:"text"`     // Gemini's version
	Verbatim bool   `json:"verbatim"` // dictated: pass on exactly
}

type linkConfig struct {
	HubURL    string // ws://host:port/hub/edge; empty: find the hub over mDNS
	ID, Name  string
	App       string
	Interrupt string
	Token     string
	Version   string
}

type hubLink struct {
	cfg linkConfig
	log *slog.Logger

	// onTools runs after each welcome with the hub's room tools.
	onTools func([]roomTool)
	// onMessage gets a message from the user (agent_message) and says
	// whether a listener took it; the hub hears that as agent_ack.
	onMessage func(agentMessage) bool
	// onStop interrupts the agent's turn (agent_stop); false if it can't.
	onStop func() bool
	// direct runs the room tools with no hub, straight to the board (nil:
	// hub only). Set before run.
	direct *directRoom

	mu      sync.Mutex
	conn    *websocket.Conn
	pending map[string]chan json.RawMessage
	seq     int
	ready   chan struct{} // closed at the first welcome
	once    sync.Once
}

func newHubLink(cfg linkConfig, log *slog.Logger) *hubLink {
	return &hubLink{cfg: cfg, log: log, pending: map[string]chan json.RawMessage{}, ready: make(chan struct{})}
}

var errNoHub = errors.New("not connected to the hub")

// run keeps the link up until ctx ends: find the hub, join, read, and on a
// drop try again (2 s, doubling to 30 s).
func (l *hubLink) run(ctx context.Context) {
	backoff := 2 * time.Second
	for ctx.Err() == nil {
		url, err := l.hubURL(ctx)
		if err == nil {
			err = l.session(ctx, url)
			if errors.Is(err, errRejected) {
				l.log.Error("The hub refused this agent; check the token file", "err", err)
				return
			}
			backoff = 2 * time.Second
		}
		if ctx.Err() != nil {
			return
		}
		l.log.Warn("Hub link down; retrying", "err", err, "in", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

var errRejected = errors.New("rejected by the hub")

func (l *hubLink) session(ctx context.Context, url string) error {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dialCtx, url, nil)
	cancel()
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	hello, _ := json.Marshal(map[string]any{
		"type": "hello", "proto": hubProto, "id": l.cfg.ID, "name": l.cfg.Name, "kind": "agent",
		"fw": "nexus-pet " + l.cfg.Version, "token": l.cfg.Token,
		"roles": map[string]any{"agent": map[string]any{"app": l.cfg.App, "interrupt": l.cfg.Interrupt}},
	})
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		return err
	}
	welcomeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, data, err := conn.Read(welcomeCtx)
	cancel()
	if err != nil {
		return err
	}
	var w struct {
		Type      string     `json:"type"`
		Hub       string     `json:"hub"`
		Reason    string     `json:"reason"`
		RoomTools []roomTool `json:"room_tools"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return fmt.Errorf("bad welcome: %w", err)
	}
	switch w.Type {
	case "welcome":
	case "rejected":
		return fmt.Errorf("%w: %s", errRejected, w.Reason)
	default:
		return fmt.Errorf("expected welcome, got %q", w.Type)
	}
	l.log.Info("Joined the hub", "url", url, "hub", w.Hub, "room_tools", len(w.RoomTools))
	if l.onTools != nil {
		l.onTools(w.RoomTools)
	}
	l.mu.Lock()
	l.conn = conn
	l.mu.Unlock()
	l.once.Do(func() { close(l.ready) })
	defer l.drop(conn)

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		l.handle(ctx, conn, data)
	}
}

func (l *hubLink) handle(ctx context.Context, conn *websocket.Conn, data []byte) {
	var m struct {
		Type   string          `json:"type"`
		ID     string          `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(data, &m) != nil {
		return
	}
	switch m.Type {
	case "agent_message":
		var msg agentMessage
		if json.Unmarshal(data, &msg) != nil {
			return
		}
		listening := l.onMessage != nil && l.onMessage(msg)
		l.log.Info("Message from the user", "id", msg.ID, "listening", listening)
		ack, _ := json.Marshal(map[string]any{"type": "agent_ack", "id": msg.ID, "listening": listening})
		_ = conn.Write(ctx, websocket.MessageText, ack)
	case "agent_stop":
		stopped := l.onStop != nil && l.onStop()
		l.log.Info("Stop from the user", "interrupted", stopped)
	case "agent_result":
		l.mu.Lock()
		ch := l.pending[m.ID]
		delete(l.pending, m.ID)
		l.mu.Unlock()
		if ch != nil {
			ch <- m.Result
		}
	default:
		l.log.Debug("Ignored hub message", "type", m.Type)
	}
}

// drop forgets the connection and fails the calls waiting on it.
func (l *hubLink) drop(conn *websocket.Conn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == conn {
		l.conn = nil
	}
	for id, ch := range l.pending {
		close(ch)
		delete(l.pending, id)
	}
}

// call runs a room tool on the hub and returns its MCP CallToolResult JSON.
func (l *hubLink) call(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, error) {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	l.mu.Lock()
	conn := l.conn
	if conn == nil {
		l.mu.Unlock()
		return nil, errNoHub
	}
	l.seq++
	id := strconv.Itoa(l.seq)
	ch := make(chan json.RawMessage, 1)
	l.pending[id] = ch
	l.mu.Unlock()

	msg, _ := json.Marshal(map[string]any{"type": "agent_call", "id": id, "tool": tool, "args": args})
	if err := conn.Write(ctx, websocket.MessageText, msg); err != nil {
		l.forget(id)
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	select {
	case res, ok := <-ch:
		if !ok {
			return nil, errors.New("the hub link dropped during the call")
		}
		return res, nil
	case <-ctx.Done():
		l.forget(id)
		return nil, ctx.Err()
	}
}

func (l *hubLink) forget(id string) {
	l.mu.Lock()
	delete(l.pending, id)
	l.mu.Unlock()
}

// status tells the hub what the agent is doing; no reply.
func (l *hubLink) status(ctx context.Context, line, state string) error {
	l.mu.Lock()
	conn := l.conn
	l.mu.Unlock()
	if conn == nil {
		return errNoHub
	}
	msg, _ := json.Marshal(map[string]any{"type": "agent_status", "line": line, "state": state})
	return conn.Write(ctx, websocket.MessageText, msg)
}

// waitReady waits for the first welcome, at most d.
func (l *hubLink) waitReady(d time.Duration) bool {
	select {
	case <-l.ready:
		return true
	case <-time.After(d):
		return false
	}
}

func (l *hubLink) hubURL(ctx context.Context) (string, error) {
	if l.cfg.HubURL != "" {
		return l.cfg.HubURL, nil
	}
	return browseHub(ctx)
}

// browseHub finds nexus-hub over mDNS (_nexus-hub._tcp), as the board does.
func browseHub(ctx context.Context) (string, error) {
	resolver, err := zeroconf.NewResolver(nil)
	if err != nil {
		return "", err
	}
	entries := make(chan *zeroconf.ServiceEntry, 4)
	ctx, cancel := context.WithTimeout(ctx, browseFor)
	defer cancel()
	if err := resolver.Browse(ctx, "_nexus-hub._tcp", "local.", entries); err != nil {
		return "", err
	}
	for {
		select {
		case e := <-entries:
			if e == nil || len(e.AddrIPv4) == 0 {
				continue
			}
			return "ws://" + net.JoinHostPort(e.AddrIPv4[0].String(), strconv.Itoa(e.Port)) + edgePath, nil
		case <-ctx.Done():
			return "", errors.New("no hub found over mDNS (_nexus-hub._tcp); pass --hub")
		}
	}
}
