package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeRelayEdge is an edge with the relay role that connects every stream to
// target, keeping to the window both ways.
type fakeRelayEdge struct {
	t      *testing.T
	conn   *websocket.Conn
	target string
	window int

	mu      sync.Mutex
	streams map[uint32]*fakeStream
	opens   []string
}

type fakeStream struct {
	c      net.Conn
	mu     sync.Mutex
	cond   *sync.Cond
	credit int
}

func connectRelayEdge(t *testing.T, ctx context.Context, hubURL, target string, window int) *fakeRelayEdge {
	t.Helper()
	conn := dial(t, ctx, "ws"+strings.TrimPrefix(hubURL, "http")+EdgePath)
	write(t, ctx, conn, map[string]any{"type": "hello", "proto": 2, "id": "relay-edge", "kind": "test",
		"token": testToken, "roles": map[string]any{"relay": map[string]any{"streams": 2, "window": window}}})
	if w := read(t, ctx, conn); w["type"] != "welcome" {
		t.Fatalf("welcome: %v", w)
	}
	e := &fakeRelayEdge{t: t, conn: conn, target: target, window: window, streams: map[uint32]*fakeStream{}}
	go e.run(ctx)
	return e
}

func (e *fakeRelayEdge) send(ctx context.Context, v any) {
	data, _ := json.Marshal(v)
	e.conn.Write(ctx, websocket.MessageText, data)
}

func (e *fakeRelayEdge) run(ctx context.Context) {
	for {
		typ, data, err := e.conn.Read(ctx)
		if err != nil {
			return
		}
		if typ == websocket.MessageBinary {
			if len(data) < 6 || data[0] != chanRelay {
				continue
			}
			id := binary.BigEndian.Uint32(data[2:6])
			e.mu.Lock()
			s := e.streams[id]
			e.mu.Unlock()
			if s != nil {
				s.c.Write(data[6:])
				e.send(ctx, map[string]any{"type": "relay_ack", "stream": id, "bytes": len(data) - 6})
			}
			continue
		}
		var m struct {
			Type   string `json:"type"`
			Stream uint32 `json:"stream"`
			Host   string `json:"host"`
			Port   int    `json:"port"`
			Bytes  int    `json:"bytes"`
		}
		json.Unmarshal(data, &m)
		e.mu.Lock()
		s := e.streams[m.Stream]
		e.mu.Unlock()
		switch m.Type {
		case "relay_open":
			e.mu.Lock()
			e.opens = append(e.opens, net.JoinHostPort(m.Host, strconv.Itoa(m.Port)))
			e.mu.Unlock()
			if m.Host != "www.youtube.com" || m.Port != 443 {
				e.send(ctx, map[string]any{"type": "relay_close", "stream": m.Stream, "reason": "not allowed"})
				continue
			}
			c, err := net.Dial("tcp", e.target)
			if err != nil {
				e.send(ctx, map[string]any{"type": "relay_close", "stream": m.Stream, "reason": err.Error()})
				continue
			}
			s := &fakeStream{c: c, credit: e.window}
			s.cond = sync.NewCond(&s.mu)
			e.mu.Lock()
			e.streams[m.Stream] = s
			e.mu.Unlock()
			e.send(ctx, map[string]any{"type": "relay_opened", "stream": m.Stream})
			go e.pump(ctx, m.Stream, s)
		case "relay_ack":
			if s != nil {
				s.mu.Lock()
				s.credit += m.Bytes
				s.cond.Broadcast()
				s.mu.Unlock()
			}
		case "relay_close":
			if s != nil {
				s.c.Close()
			}
		}
	}
}

// pump sends what the target says, within the window.
func (e *fakeRelayEdge) pump(ctx context.Context, id uint32, s *fakeStream) {
	buf := make([]byte, 6+4096)
	buf[0] = chanRelay
	binary.BigEndian.PutUint32(buf[2:6], id)
	for {
		s.mu.Lock()
		for s.credit == 0 {
			s.cond.Wait()
		}
		room := min(s.credit, 4096)
		s.mu.Unlock()
		n, err := s.c.Read(buf[6 : 6+room])
		if n > 0 {
			s.mu.Lock()
			s.credit -= n
			s.mu.Unlock()
			e.conn.Write(ctx, websocket.MessageBinary, buf[:6+n])
		}
		if err != nil {
			e.send(ctx, map[string]any{"type": "relay_close", "stream": id})
			return
		}
	}
}

// socksConnect opens host:port through the SOCKS5 proxy at addr; the reply
// code is returned (0: connected).
func socksConnect(t *testing.T, addr, host string, port int) (net.Conn, byte) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	c.Write([]byte{5, 1, 0})
	var greet [2]byte
	if _, err := io.ReadFull(c, greet[:]); err != nil || greet != [2]byte{5, 0} {
		t.Fatalf("greeting: %v %v", greet, err)
	}
	req := []byte{5, 1, 0, 3, byte(len(host))}
	req = append(req, host...)
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	c.Write(req)
	var reply [10]byte
	if _, err := io.ReadFull(c, reply[:]); err != nil {
		t.Fatalf("reply: %v", err)
	}
	return c, reply[1]
}

func TestRelayCarriesAStreamBothWays(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// "YouTube": sends 300 KB, then echoes what it gets.
	big := make([]byte, 300<<10)
	rand.Read(big)
	target, _ := net.Listen("tcp", "127.0.0.1:0")
	defer target.Close()
	go func() {
		c, err := target.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		c.Write(big)
		io.Copy(c, c)
	}()

	h, srv := newTestHub(t)
	socks, _ := net.Listen("tcp", "127.0.0.1:0")
	defer socks.Close()
	go h.ServeRelay(socks)

	// No relay edge yet: refused.
	if c, code := socksConnect(t, socks.Addr().String(), "www.youtube.com", 443); code == 0 {
		c.Close()
		t.Fatal("connected without a relay edge")
	}

	edge := connectRelayEdge(t, ctx, srv.URL, target.Addr().String(), 8<<10) // a small window: many acks

	// A host the edge refuses.
	if c, code := socksConnect(t, socks.Addr().String(), "router.local", 80); code != socksNotAllowed {
		c.Close()
		t.Fatalf("refused host: reply %d", code)
	}

	c, code := socksConnect(t, socks.Addr().String(), "www.youtube.com", 443)
	if code != 0 {
		t.Fatalf("connect: reply %d", code)
	}
	defer c.Close()
	got := make([]byte, len(big))
	if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, big) {
		t.Fatalf("download through the relay: %v (equal %v)", err, bytes.Equal(got, big))
	}
	up := make([]byte, 100<<10)
	rand.Read(up)
	go c.Write(up)
	back := make([]byte, len(up))
	if _, err := io.ReadFull(c, back); err != nil || !bytes.Equal(back, up) {
		t.Fatalf("upload and echo: %v", err)
	}

	// The edge leaving closes the stream.
	edge.conn.Close(websocket.StatusNormalClosure, "")
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("the stream stayed open after the edge left")
	}
}

func TestRelayPrefersEdgesThatAreNotBackups(t *testing.T) {
	now := time.Now()
	relayEdge := func(id string, backup bool, ago time.Duration) *edge {
		return &edge{id: id, since: now.Add(-ago), roles: edgeRoles{Relay: &relayRole{Streams: 1, Backup: backup}}}
	}
	h := &Hub{edges: map[string]*edge{}}
	r := newRelay(h)
	pi, oldPi, board := relayEdge("pi", false, time.Minute), relayEdge("old-pi", false, time.Hour), relayEdge("board", true, 0)
	for _, e := range []*edge{pi, oldPi, board} {
		h.edges[e.id] = e
	}
	if got := r.pickEdge(); got != pi {
		t.Fatalf("picked %s, want pi (not a backup, the newest)", got.id)
	}
	r.streams[1] = &relayStream{e: pi}
	if got := r.pickEdge(); got != oldPi {
		t.Fatalf("pi full: picked %s, want old-pi", got.id)
	}
	r.streams[2] = &relayStream{e: oldPi}
	if got := r.pickEdge(); got != board {
		t.Fatalf("all full but the backup: picked %s, want board", got.id)
	}
	r.streams[3] = &relayStream{e: board}
	if got := r.pickEdge(); got != nil {
		t.Fatalf("all full: picked %s, want none", got.id)
	}
}
