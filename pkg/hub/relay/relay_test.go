package relay

import (
	"context"
	"testing"
	"time"
)

type testEdge struct {
	id    string
	role  *Role
	since time.Time
}

func (e *testEdge) ID() string                                { return e.id }
func (e *testEdge) Role() *Role                               { return e.role }
func (e *testEdge) Since() time.Time                          { return e.since }
func (e *testEdge) Send([]byte) bool                          { return true }
func (e *testEdge) WriteBinary(context.Context, []byte) error { return nil }

func TestRelayPrefersEdgesThatAreNotBackups(t *testing.T) {
	now := time.Now()
	relayEdge := func(id string, backup bool, ago time.Duration) *testEdge {
		return &testEdge{id: id, since: now.Add(-ago), role: &Role{Streams: 1, Backup: backup}}
	}
	pi, oldPi, board := relayEdge("pi", false, time.Minute), relayEdge("old-pi", false, time.Hour), relayEdge("board", true, 0)
	edges := []Edge{pi, oldPi, board}
	r := New(nil, func() []Edge { return edges })

	if got := r.pickEdge(); got != pi {
		t.Fatalf("picked %s, want pi (not a backup, the newest)", got.ID())
	}
	r.streams[1] = &stream{e: pi}
	if got := r.pickEdge(); got != oldPi {
		t.Fatalf("pi full: picked %s, want old-pi", got.ID())
	}
	r.streams[2] = &stream{e: oldPi}
	if got := r.pickEdge(); got != board {
		t.Fatalf("all full but the backup: picked %s, want board", got.ID())
	}
	r.streams[3] = &stream{e: board}
	if got := r.pickEdge(); got != nil {
		t.Fatalf("all full: picked %s, want none", got.ID())
	}
}
