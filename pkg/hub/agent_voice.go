package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"nexus/pkg/pluto"
)

// Gemini's side of Pluto (design 4.3, M3): in a hub voice session Gemini can
// pass the user's words to an agent (tell_agent) and say what an agent is
// doing (agent_status). Offered only when the hub accepts agents at all.

const (
	tellAgentToolName   = pluto.TellAgentName
	agentStatusToolName = pluto.AgentStatusName
	stopAgentToolName   = pluto.StopAgentName
)

// agentAckTimeout bounds the wait for nexus-pet's agent_ack (a var for tests).
var agentAckTimeout = 3 * time.Second

var agentVoiceToolNames = map[string]bool{tellAgentToolName: true, agentStatusToolName: true, stopAgentToolName: true, openLineToolName: true}

// agentVoiceToolDeclarations are pkg/pluto's agent tools in Gemini's schema.
func agentVoiceToolDeclarations() []map[string]any {
	str := func(desc string) map[string]any { return map[string]any{"type": "STRING", "description": desc} }
	return []map[string]any{
		{"name": tellAgentToolName, "description": pluto.TellAgentDescription,
			"parameters": map[string]any{"type": "OBJECT", "required": []string{"text"}, "properties": map[string]any{
				"agent":    str(pluto.AgentArgDescription),
				"text":     str(pluto.TextArgDescription),
				"verbatim": map[string]any{"type": "BOOLEAN", "description": pluto.VerbatimArgDescription},
			}}},
		{"name": agentStatusToolName, "description": pluto.AgentStatusDescription,
			"parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{
				"agent": str(pluto.StatusAgentDescription),
			}}},
		{"name": openLineToolName, "description": openLineDesc,
			"parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
		{"name": stopAgentToolName, "description": pluto.StopAgentDescription,
			"parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{
				"agent": str(pluto.AgentArgDescription),
			}}},
	}
}

// pickAgent finds the agent a voice tool means: by name or id (any case),
// or the only one, or the most recently connected.
func (h *Hub) pickAgentLocked(name string) (*agentEntry, string) {
	if len(h.agents) == 0 {
		return nil, "no agent has connected to the hub"
	}
	name = strings.TrimSpace(strings.ToLower(name))
	if name != "" {
		for _, a := range h.agents {
			if strings.ToLower(a.name) == name || strings.ToLower(a.id) == name {
				return a, ""
			}
		}
		if len(h.agents) > 1 {
			return nil, "no agent named " + name + "; known: " + strings.Join(h.agentNamesLocked(), ", ")
		}
	}
	var best *agentEntry
	for _, a := range h.agents {
		if best == nil || (a.online && !best.online) || (a.online == best.online && a.connectedAt.After(best.connectedAt)) {
			best = a
		}
	}
	return best, ""
}

func (h *Hub) agentNamesLocked() []string {
	var names []string
	for _, a := range h.agents {
		names = append(names, a.name)
	}
	sort.Strings(names)
	return names
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "less than a minute ago"
	case d < 2*time.Minute:
		return "a minute ago"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 2*time.Hour:
		return "an hour ago"
	case d < 24*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}

func agentToolResult(v map[string]any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}

// tellAgent sends agent_message and waits briefly for nexus-pet's agent_ack.
func (h *Hub) tellAgent(ctx context.Context, args json.RawMessage) json.RawMessage {
	var p pluto.TellAgentArgs
	_ = json.Unmarshal(args, &p)
	if strings.TrimSpace(p.Text) == "" {
		return agentToolResult(map[string]any{"status": "error", "detail": "text is empty"})
	}

	h.mu.Lock()
	a, why := h.pickAgentLocked(p.Agent)
	if a == nil {
		h.mu.Unlock()
		return agentToolResult(map[string]any{"status": "error", "detail": why})
	}
	if !a.online || a.send == nil {
		res := map[string]any{"status": "offline", "agent": a.name,
			"detail": a.name + " is offline; last seen " + ago(time.Since(a.lastSeen)) + " (the laptop may be asleep)"}
		h.mu.Unlock()
		return agentToolResult(res)
	}
	h.agentSeq++
	id := "m" + strconv.FormatUint(h.agentSeq, 10)
	ack := make(chan bool, 1)
	if a.acks == nil {
		a.acks = map[string]chan bool{}
	}
	a.acks[id] = ack
	send := a.send
	name := a.name
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(a.acks, id)
		h.mu.Unlock()
	}()

	msg, _ := json.Marshal(map[string]any{"type": "agent_message", "id": id, "text": p.Text, "verbatim": p.Verbatim})
	select {
	case send <- msg:
	default:
		return agentToolResult(map[string]any{"status": "error", "agent": name, "detail": "the link to " + name + " is congested"})
	}
	h.log.Info("Message to an agent", "agent", name, "id", id, "chars", len(p.Text))

	ctx, cancel := context.WithTimeout(ctx, agentAckTimeout)
	defer cancel()
	select {
	case listening := <-ack:
		if listening {
			return agentToolResult(map[string]any{"status": "delivered", "agent": name})
		}
		return agentToolResult(map[string]any{"status": "not_listening", "agent": name,
			"detail": name + " is online, but its session is not taking messages (no nexus-pet listen running, and no tmux pane to type into)"})
	case <-ctx.Done():
		return agentToolResult(map[string]any{"status": "no_answer", "agent": name,
			"detail": name + " did not confirm the message; it may not have arrived"})
	}
}

// stopAgent interrupts the agent's turn: nexus-pet presses Escape in its tmux
// pane. Without a pane it can't, and says so.
func (h *Hub) stopAgent(args json.RawMessage) json.RawMessage {
	var p struct {
		Agent string `json:"agent"`
	}
	_ = json.Unmarshal(args, &p)
	h.mu.Lock()
	defer h.mu.Unlock()
	a, why := h.pickAgentLocked(p.Agent)
	if a == nil {
		return agentToolResult(map[string]any{"status": "error", "detail": why})
	}
	if !a.online || a.send == nil {
		return agentToolResult(map[string]any{"status": "offline", "agent": a.name,
			"detail": a.name + " is offline; last seen " + ago(time.Since(a.lastSeen))})
	}
	if a.interrupt != "tmux" {
		return agentToolResult(map[string]any{"status": "cannot_interrupt", "agent": a.name,
			"detail": a.name + "'s session doesn't run in tmux, so it can't be interrupted from here"})
	}
	msg, _ := json.Marshal(map[string]any{"type": "agent_stop"})
	select {
	case a.send <- msg:
	default:
		return agentToolResult(map[string]any{"status": "error", "agent": a.name, "detail": "the link to " + a.name + " is congested"})
	}
	h.log.Info("Stopping an agent", "agent", a.name)
	return agentToolResult(map[string]any{"status": "stopping", "agent": a.name})
}

// ackFromAgent hands nexus-pet's agent_ack to the waiting tell_agent.
func (h *Hub) ackFromAgent(a *agentEntry, data []byte) {
	var m struct {
		ID        string `json:"id"`
		Listening bool   `json:"listening"`
	}
	if json.Unmarshal(data, &m) != nil {
		return
	}
	h.mu.Lock()
	ch := a.acks[m.ID]
	h.mu.Unlock()
	if ch != nil {
		select {
		case ch <- m.Listening:
		default:
		}
	}
}

func (h *Hub) agentStatusTool(args json.RawMessage) json.RawMessage {
	var p struct {
		Agent string `json:"agent"`
	}
	_ = json.Unmarshal(args, &p)
	h.mu.Lock()
	defer h.mu.Unlock()
	describe := func(a *agentEntry) map[string]any {
		out := map[string]any{"agent": a.name, "online": a.online}
		if a.online {
			out["state"] = a.state
			if !a.stateSince.IsZero() {
				out["state_since"] = ago(time.Since(a.stateSince))
			}
			if a.line != "" {
				out["doing"] = a.line
			}
		} else {
			out["last_seen"] = ago(time.Since(a.lastSeen))
		}
		return out
	}
	if strings.TrimSpace(p.Agent) != "" || len(h.agents) == 1 {
		a, why := h.pickAgentLocked(p.Agent)
		if a == nil {
			return agentToolResult(map[string]any{"status": "error", "detail": why})
		}
		return agentToolResult(describe(a))
	}
	if len(h.agents) == 0 {
		return agentToolResult(map[string]any{"agents": []any{}, "detail": "no agent has connected to the hub"})
	}
	var list []map[string]any
	for _, n := range h.agentIDsLocked() {
		list = append(list, describe(h.agents[n]))
	}
	return agentToolResult(map[string]any{"agents": list})
}

func (h *Hub) agentIDsLocked() []string {
	ids := make([]string, 0, len(h.agents))
	for id := range h.agents {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// callAgentTool runs a Pluto voice tool for Gemini.
func (v *voiceSession) callAgentTool(gc *geminiConn, id, name string, args json.RawMessage) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*agentAckTimeout)
	defer cancel()
	t0 := time.Now()
	var res json.RawMessage
	switch name {
	case tellAgentToolName:
		res = v.h.tellAgent(ctx, args)
	case stopAgentToolName:
		res = v.h.stopAgent(args)
	case openLineToolName:
		res = v.openLineTool()
	default:
		res = v.h.agentStatusTool(args)
	}
	v.log.Info("Agent tool", "name", name, "ms", time.Since(t0).Milliseconds(), "result", string(res))
	v.sendToolResponse(gc, id, res)
}
