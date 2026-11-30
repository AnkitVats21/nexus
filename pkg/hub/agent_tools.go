package hub

import (
	"errors"
	"net/url"

	"nexus/pkg/pluto"
)

// The room tools themselves live in pkg/pluto (shared with nexus-pet's
// standalone mode); here they run for a connected agent.

// agentRoom is a connected agent's side of the room: the board the hub is
// linked to, and the hub's registry for its status.
type agentRoom struct{ a *agentEntry }

var _ pluto.Room = agentRoom{}

func (r agentRoom) Board() (*url.URL, error) {
	if base := r.a.hub.boardAPIBase(); base != nil {
		return base, nil
	}
	return nil, errors.New("the board is not connected to the hub")
}

func (r agentRoom) Source() string {
	r.a.hub.mu.Lock()
	defer r.a.hub.mu.Unlock()
	return r.a.name // a reconnect may rename the agent
}

func (r agentRoom) SetStatus(line, state string) error {
	r.a.hub.updateAgentStatus(r.a, line, state)
	return nil
}

func (r agentRoom) Say(text string) bool { return r.a.hub.lineSay(text) }

func (h *Hub) boardAPIBase() *url.URL {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.board == nil {
		return nil
	}
	return h.board.apiBase
}
