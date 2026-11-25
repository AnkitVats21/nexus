package hub

import (
	"context"
	"encoding/json"
	"sort"
	"time"

	"github.com/coder/websocket"
)

const agentQueueLen = 64

type agentEntry struct {
	hub         *Hub
	id          string
	name        string
	app         string
	interrupt   string
	connectedAt time.Time
	lastSeen    time.Time
	online      bool
	line        string
	state       string
	stateSince  time.Time
	acks        map[string]chan bool // tell_agent waiting for agent_ack, by message id
	conn        *websocket.Conn
	send        chan []byte
	cancel      context.CancelFunc
}

func validAgentState(s string) bool {
	switch s {
	case "idle", "working", "waiting", "done", "failed":
		return true
	}
	return false
}

func (h *Hub) serveAgent(conn *websocket.Conn, hello helloMsg) {
	if !h.agentTokenOK(hello.Token) {
		h.log.Warn("Agent refused: bad token", "id", hello.ID)
		h.writeNow(conn, map[string]any{"type": "rejected", "reason": "bad token"})
		conn.Close(closeRejected, "bad token")
		return
	}

	name := hello.Name
	if name == "" {
		name = hello.ID
	}
	var app, interrupt string
	if hello.Roles != nil && hello.Roles.Agent != nil {
		app = hello.Roles.Agent.App
		interrupt = hello.Roles.Agent.Interrupt
	}

	ctx, cancel := context.WithCancel(context.Background())
	send := make(chan []byte, agentQueueLen)
	now := time.Now()

	h.mu.Lock()
	a := h.agents[hello.ID]
	var oldConn *websocket.Conn
	var oldCancel context.CancelFunc
	if a == nil {
		a = &agentEntry{hub: h, id: hello.ID, state: "idle", stateSince: now}
		h.agents[hello.ID] = a
	} else if a.online {
		oldConn = a.conn
		oldCancel = a.cancel
	}
	a.name = name
	a.app = app
	a.interrupt = interrupt
	a.connectedAt = now
	a.lastSeen = now
	a.online = true
	a.conn = conn
	a.send = send
	a.cancel = cancel
	h.mu.Unlock()

	if oldConn != nil {
		go func() {
			oldConn.Close(closeReplaced, "another connection with this id")
			oldCancel()
		}()
	}

	proto := min(ProtocolVersion, max(hello.Proto, 1))
	welcome, _ := json.Marshal(map[string]any{
		"type":       "welcome",
		"hub":        "nexus-hub " + h.cfg.Version,
		"proto":      proto,
		"room_tools": roomToolDecls(),
	})
	if err := h.writeNow(conn, welcome); err != nil {
		h.dropAgent(a, conn, cancel, err)
		return
	}
	h.log.Info("Agent connected", "id", a.id, "name", a.name, "app", a.app, "interrupt", a.interrupt)

	go h.agentWriter(ctx, a, conn, send, cancel)
	go h.pingerWithPong(ctx, conn, func() { h.touchAgent(a, conn) }, func(err error) { h.dropAgent(a, conn, cancel, err) })
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			h.dropAgent(a, conn, cancel, err)
			return
		}
		h.touchAgent(a, conn)
		if typ == websocket.MessageText {
			h.fromAgent(ctx, a, send, data)
		}
	}
}

func (h *Hub) touchAgent(a *agentEntry, conn *websocket.Conn) {
	h.mu.Lock()
	if a.conn == conn {
		a.lastSeen = time.Now()
	}
	h.mu.Unlock()
}

func (h *Hub) agentWriter(ctx context.Context, a *agentEntry, conn *websocket.Conn, send <-chan []byte, cancel context.CancelFunc) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-send:
			wctx, wcancel := context.WithTimeout(ctx, writeTimeout)
			err := conn.Write(wctx, websocket.MessageText, msg)
			wcancel()
			if err != nil {
				h.dropAgent(a, conn, cancel, err)
				return
			}
		}
	}
}

func (h *Hub) dropAgent(a *agentEntry, conn *websocket.Conn, cancel context.CancelFunc, err error) {
	h.mu.Lock()
	// Only mark offline if this is still the active connection for the entry.
	active := a.online && a.conn == conn
	if active {
		a.online = false
		a.conn = nil
		a.send = nil
		a.cancel = nil
	}
	h.mu.Unlock()
	cancel()
	conn.Close(websocket.StatusGoingAway, "")
	if active {
		h.log.Info("Agent disconnected", "id", a.id, "reason", errText(err))
	}
}

func (h *Hub) fromAgent(ctx context.Context, a *agentEntry, send chan<- []byte, data []byte) {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		h.log.Warn("Unreadable agent message", "id", a.id, "bytes", len(data))
		return
	}
	switch head.Type {
	case "agent_call":
		var call struct {
			ID   string          `json:"id"`
			Tool string          `json:"tool"`
			Args json.RawMessage `json:"args"`
		}
		if err := json.Unmarshal(data, &call); err != nil {
			h.log.Warn("Bad agent_call", "id", a.id, "err", err)
			return
		}
		go h.runAgentCall(ctx, a, send, call.ID, call.Tool, call.Args)
	case "agent_ack":
		h.ackFromAgent(a, data)
	case "agent_status":
		var st struct {
			Line  string `json:"line"`
			State string `json:"state"`
		}
		if err := json.Unmarshal(data, &st); err != nil {
			h.log.Warn("Bad agent_status", "id", a.id, "err", err)
			return
		}
		h.updateAgentStatus(a, st.Line, st.State)
	default:
		h.log.Debug("Ignoring agent message", "id", a.id, "type", head.Type)
	}
}

func (h *Hub) runAgentCall(ctx context.Context, a *agentEntry, send chan<- []byte, id, toolName string, args json.RawMessage) {
	var res RoomResult
	tool, ok := lookupRoomTool(toolName)
	if !ok {
		res = roomError("unknown tool: " + toolName)
	} else {
		res = tool.Run(ctx, a, args)
	}
	msg, _ := json.Marshal(map[string]any{
		"type":   "agent_result",
		"id":     id,
		"result": res,
	})
	select {
	case send <- msg:
	case <-ctx.Done():
	}
}

func (h *Hub) updateAgentStatus(a *agentEntry, line, state string) {
	h.mu.Lock()
	// A hook's status (Stop: state done) has no line; keep the last one.
	if line != "" {
		a.line = line
	}
	if state != "" {
		if validAgentState(state) {
			if a.state != state {
				a.stateSince = time.Now()
			}
			a.state = state
		} else {
			h.log.Warn("Ignoring invalid agent state", "id", a.id, "state", state)
		}
	}
	h.mu.Unlock()
}

func (h *Hub) agentStatusesLocked() []map[string]any {
	ids := make([]string, 0, len(h.agents))
	for id := range h.agents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		a := h.agents[id]
		out = append(out, map[string]any{
			"id":        a.id,
			"name":      a.name,
			"app":       a.app,
			"online":    a.online,
			"state":     a.state,
			"line":      a.line,
			"last_seen": a.lastSeen.UTC().Format(time.RFC3339),
		})
	}
	return out
}
