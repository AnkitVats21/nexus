package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/grandcat/zeroconf"

	"nexus/pkg/pluto"
)

// Standalone mode (design 5a): with no hub, nexus-pet runs the room tools
// itself, straight against the board's HTTP API, from the same table the hub
// uses (pkg/pluto). It also keeps the agent's status here, for the board's
// Gemini (agent_status over nexus-pet's HTTP MCP, serve.go).

type directRoom struct {
	boardURL string // --board; empty: find the board over mDNS (_nexus._tcp)
	name     string

	mu        sync.Mutex
	base      *url.URL
	lookedAt  time.Time
	line      string
	state     string
	since     time.Time
	startedAt time.Time
}

func newDirectRoom(boardURL, name string) *directRoom {
	return &directRoom{boardURL: boardURL, name: name, state: "idle", since: time.Now(), startedAt: time.Now()}
}

var _ pluto.Room = (*directRoom)(nil)

// boardLookupEvery limits mDNS lookups after a failed one.
const boardLookupEvery = 15 * time.Second

func (d *directRoom) Board() (*url.URL, error) {
	d.mu.Lock()
	if d.base != nil {
		defer d.mu.Unlock()
		return d.base, nil
	}
	if d.boardURL != "" {
		defer d.mu.Unlock()
		u, err := url.Parse(d.boardURL)
		if err != nil || u.Host == "" {
			return nil, errors.New("bad --board URL " + strconv.Quote(d.boardURL))
		}
		d.base = u
		return u, nil
	}
	if !d.lookedAt.IsZero() && time.Since(d.lookedAt) < boardLookupEvery {
		d.mu.Unlock()
		return nil, errors.New("no hub and no board found (mDNS _nexus._tcp); pass --board http://<board>")
	}
	d.lookedAt = time.Now()
	d.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), browseFor)
	defer cancel()
	u, err := browseBoard(ctx)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.base = u
	d.mu.Unlock()
	return u, nil
}

// forgetBoard drops the cached address after a failed request, so the next
// call looks again (the board may have a new IP).
func (d *directRoom) forgetBoard() {
	d.mu.Lock()
	if d.boardURL == "" {
		d.base = nil
	}
	d.mu.Unlock()
}

func (d *directRoom) Source() string { return d.name }

func (d *directRoom) SetStatus(line, state string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if line != "" {
		d.line = line
	}
	if state != "" && pluto.ValidState(state) {
		if state != d.state {
			d.since = time.Now()
		}
		d.state = state
	}
	return nil
}

func (d *directRoom) status() (line, state string, since time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.line, d.state, d.since
}

// call runs a room tool against the board; the result is MCP-shaped JSON,
// like the hub's agent_result.
func (d *directRoom) call(ctx context.Context, tool string, args json.RawMessage) json.RawMessage {
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	t, ok := pluto.Lookup(tool)
	var res pluto.Result
	if !ok {
		res = pluto.Error("unknown tool: " + tool)
	} else {
		res = t.Run(ctx, d, args)
		if res.IsError && len(res.Content) > 0 && isBoardUnreachable(res.Content[0].Text) {
			d.forgetBoard()
		}
	}
	data, _ := json.Marshal(res)
	return data
}

func isBoardUnreachable(text string) bool {
	const prefix = "board request failed"
	return len(text) >= len(prefix) && text[:len(prefix)] == prefix
}

// localTools is the room tool list without a hub: the shared table.
func localTools() []roomTool {
	var out []roomTool
	for _, t := range pluto.Tools {
		out = append(out, roomTool{Name: t.Name, Description: t.Description, InputSchema: t.Schema, Risk: string(t.Risk)})
	}
	return out
}

// browseBoard finds the board over mDNS (_nexus._tcp, the dashboard's way).
func browseBoard(ctx context.Context) (*url.URL, error) {
	resolver, err := zeroconf.NewResolver(nil)
	if err != nil {
		return nil, err
	}
	entries := make(chan *zeroconf.ServiceEntry, 4)
	if err := resolver.Browse(ctx, "_nexus._tcp", "local.", entries); err != nil {
		return nil, err
	}
	for {
		select {
		case e := <-entries:
			if e == nil || len(e.AddrIPv4) == 0 {
				continue
			}
			return &url.URL{Scheme: "http", Host: net.JoinHostPort(e.AddrIPv4[0].String(), strconv.Itoa(e.Port))}, nil
		case <-ctx.Done():
			return nil, errors.New("no hub, and no board found over mDNS (_nexus._tcp); pass --board http://<board>")
		}
	}
}
