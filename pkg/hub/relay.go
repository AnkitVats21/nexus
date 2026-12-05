package hub

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// The relay (docs/PROTOCOL.md section 8): an edge at home lends the hub its
// internet connection, because YouTube refuses datacenter addresses. The
// hub offers it as a SOCKS5 proxy on a local port (Config.RelayListen) for
// yt-dlp and the lookup service; each connection becomes a stream over the
// edge's link: relay_open, data on channel 3, relay_ack for flow control,
// relay_close. The edge decides which hosts it connects to.

const (
	chanRelay = 3

	relayDefaultWindow  = 64 << 10
	relayDefaultStreams = 4
	relayOpenTimeout    = 15 * time.Second
	relayChunk          = 16 << 10
)

type relayRole struct {
	Streams int  `json:"streams"` // most open at once
	Window  int  `json:"window"`  // bytes in flight, each way
	Backup  bool `json:"backup"`  // used only when no other relay edge has a stream free
}

type relay struct {
	h *Hub

	mu      sync.Mutex
	next    uint32
	streams map[uint32]*relayStream
}

type relayStream struct {
	id     uint32
	e      *edge
	conn   net.Conn    // the SOCKS client
	opened chan string // "" connected, else why not; closed once
	out    chan []byte // edge -> client, bounded by the window

	mu        sync.Mutex
	cond      *sync.Cond
	credit    int  // bytes the hub may still send to the edge
	closed    bool // no more to the edge
	outClosed bool // no more from the edge
	queued    int  // bytes from the edge not yet written to the client
	window    int
}

// push queues data from the edge; false: the stream is closed, or the edge
// sent more than the window.
func (s *relayStream) push(data []byte) (ok, overrun bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.outClosed {
		return false, false
	}
	if s.queued+len(data) > s.window {
		return false, true
	}
	select {
	case s.out <- data:
		s.queued += len(data)
		return true, false
	default:
		return false, true
	}
}

// end stops both ways: nothing more is sent to the edge, and the client
// gets what the edge sent before.
func (s *relayStream) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.cond.Broadcast()
	if !s.outClosed {
		s.outClosed = true
		close(s.out)
	}
}

func newRelay(h *Hub) *relay {
	return &relay{h: h, streams: map[uint32]*relayStream{}}
}

func (r *relayRole) window() int {
	if r == nil || r.Window <= 0 {
		return relayDefaultWindow
	}
	return min(r.Window, 1<<20)
}

func (r *relayRole) maxStreams() int {
	if r == nil || r.Streams <= 0 {
		return relayDefaultStreams
	}
	return r.Streams
}

// Serve accepts SOCKS5 clients on ln until it closes.
func (r *relay) Serve(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		go r.serveClient(c)
	}
}

// pickEdge is the relay edge to open a stream through: one that is not a
// backup before one that is, then the most recently connected, as long as it
// has a stream free.
func (r *relay) pickEdge() *edge {
	r.h.mu.Lock()
	var edges []*edge
	for _, e := range r.h.edges {
		if e.roles.Relay != nil {
			edges = append(edges, e)
		}
	}
	r.h.mu.Unlock()
	slices.SortFunc(edges, func(a, b *edge) int {
		if a.roles.Relay.Backup != b.roles.Relay.Backup {
			if a.roles.Relay.Backup {
				return 1
			}
			return -1
		}
		return b.since.Compare(a.since)
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	open := map[*edge]int{}
	for _, s := range r.streams {
		open[s.e]++
	}
	for _, e := range edges {
		if open[e] < e.roles.Relay.maxStreams() {
			return e
		}
	}
	return nil
}

// SOCKS5 replies.
const (
	socksOK          = 0
	socksFailure     = 1
	socksNotAllowed  = 2
	socksUnreachable = 4
	socksBadCommand  = 7
	socksBadAddress  = 8
)

func (r *relay) serveClient(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(relayOpenTimeout + 5*time.Second))
	host, port, err := socksHandshake(c)
	if err != nil {
		r.h.log.Debug("Relay: bad SOCKS request", "err", err)
		return
	}
	e := r.pickEdge()
	if e == nil {
		r.h.log.Warn("Relay: no edge to relay through", "host", host)
		socksReply(c, socksFailure)
		return
	}
	window := e.roles.Relay.window()
	s := &relayStream{e: e, conn: c, opened: make(chan string, 1), out: make(chan []byte, 1024),
		credit: window, window: window}
	s.cond = sync.NewCond(&s.mu)
	r.mu.Lock()
	r.next++
	s.id = r.next
	r.streams[s.id] = s
	r.mu.Unlock()
	defer r.finish(s, "")

	r.sendJSON(e, map[string]any{"type": "relay_open", "stream": s.id, "host": host, "port": port})
	select {
	case why := <-s.opened:
		if why != "" {
			r.h.log.Info("Relay: the edge refused", "host", host, "reason", why)
			socksReply(c, socksNotAllowed)
			return
		}
	case <-time.After(relayOpenTimeout):
		socksReply(c, socksUnreachable)
		return
	}
	if socksReply(c, socksOK) != nil {
		return
	}
	c.SetDeadline(time.Time{})
	r.h.log.Debug("Relay: stream open", "stream", s.id, "host", host, "via", e.id)

	go r.toClient(s)
	r.toEdge(s)
}

// toEdge copies from the client to the edge, within the window.
func (r *relay) toEdge(s *relayStream) {
	buf := make([]byte, 6+relayChunk)
	buf[0], buf[1] = chanRelay, 0
	binary.BigEndian.PutUint32(buf[2:6], s.id)
	for {
		s.mu.Lock()
		for s.credit == 0 && !s.closed {
			s.cond.Wait()
		}
		// Reserved before the read: an ack arriving meanwhile is capped
		// at the window, so taking it after would lose credit.
		room, closed := min(s.credit, relayChunk), s.closed
		s.credit -= room
		s.mu.Unlock()
		if closed {
			return
		}
		n, err := s.conn.Read(buf[6 : 6+room])
		s.mu.Lock()
		s.credit += room - n
		s.mu.Unlock()
		if n > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			werr := s.e.conn.Write(ctx, websocket.MessageBinary, buf[:6+n])
			cancel()
			if werr != nil {
				return
			}
		}
		if err != nil {
			return // the client is done: the stream closes (deferred)
		}
	}
}

// toClient writes what the edge sent and acknowledges it. When the edge is
// done, the client is closed (which also ends toEdge).
func (r *relay) toClient(s *relayStream) {
	defer s.conn.Close()
	for data := range s.out {
		if _, err := s.conn.Write(data); err != nil {
			r.finish(s, "client gone")
			return
		}
		s.mu.Lock()
		s.queued -= len(data)
		s.mu.Unlock()
		r.sendJSON(s.e, map[string]any{"type": "relay_ack", "stream": s.id, "bytes": len(data)})
	}
}

// finish closes a stream once, telling the edge unless it said so first
// (why "edge").
func (r *relay) finish(s *relayStream, why string) {
	r.mu.Lock()
	_, present := r.streams[s.id]
	delete(r.streams, s.id)
	r.mu.Unlock()
	if !present {
		return
	}
	s.end()
	s.conn.Close()
	select {
	case s.opened <- "closed":
	default:
	}
	if why != "edge" {
		r.sendJSON(s.e, map[string]any{"type": "relay_close", "stream": s.id})
	}
}

func (r *relay) stream(e *edge, id uint32) *relayStream {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.streams[id]; s != nil && s.e == e {
		return s
	}
	return nil
}

// fromEdge handles relay_* messages.
func (r *relay) fromEdge(e *edge, typ string, data []byte) {
	var m struct {
		Stream uint32 `json:"stream"`
		Bytes  int    `json:"bytes"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal(data, &m) != nil {
		return
	}
	s := r.stream(e, m.Stream)
	if s == nil {
		return
	}
	switch typ {
	case "relay_opened":
		select {
		case s.opened <- "":
		default:
		}
	case "relay_ack":
		s.mu.Lock()
		s.credit = min(s.credit+max(m.Bytes, 0), e.roles.Relay.window())
		s.cond.Broadcast()
		s.mu.Unlock()
	case "relay_close":
		why := m.Reason
		if why == "" {
			why = "closed"
		}
		select {
		case s.opened <- why:
		default:
		}
		// The client still gets what came before the close (toClient).
		r.mu.Lock()
		delete(r.streams, s.id)
		r.mu.Unlock()
		s.end()
	}
}

// data handles a channel-3 frame from the edge.
func (r *relay) data(e *edge, payload []byte) {
	if len(payload) < 4 {
		return
	}
	s := r.stream(e, binary.BigEndian.Uint32(payload[:4]))
	if s == nil {
		return
	}
	if _, overrun := s.push(append([]byte(nil), payload[4:]...)); overrun {
		// More than the window: the edge broke the rules.
		r.h.log.Warn("Relay: edge overran the window; closing the stream", "edge", e.id, "stream", s.id)
		go r.finish(s, "")
	}
}

// edgeLeft closes the edge's streams.
func (r *relay) edgeLeft(e *edge) {
	r.mu.Lock()
	var gone []*relayStream
	for _, s := range r.streams {
		if s.e == e {
			gone = append(gone, s)
		}
	}
	r.mu.Unlock()
	for _, s := range gone {
		r.finish(s, "edge")
	}
}

func (r *relay) sendJSON(e *edge, msg any) {
	data, _ := json.Marshal(msg)
	select {
	case e.send <- data:
	default:
		r.h.log.Warn("Relay: edge queue full", "edge", e.id)
	}
}

// socksHandshake reads a SOCKS5 greeting and CONNECT request (no
// authentication: the port is local) and returns where to.
func socksHandshake(c net.Conn) (string, int, error) {
	var head [2]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return "", 0, err
	}
	if head[0] != 5 {
		return "", 0, fmt.Errorf("not SOCKS5 (version %d)", head[0])
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(c, methods); err != nil {
		return "", 0, err
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return "", 0, err
	}
	var req [4]byte
	if _, err := io.ReadFull(c, req[:]); err != nil {
		return "", 0, err
	}
	if req[1] != 1 { // CONNECT only
		socksReply(c, socksBadCommand)
		return "", 0, errors.New("not CONNECT")
	}
	var host string
	switch req[3] {
	case 1, 4: // IPv4, IPv6: passed on as text; the edge refuses addresses
		ip := make([]byte, 4)
		if req[3] == 4 {
			ip = make([]byte, 16)
		}
		if _, err := io.ReadFull(c, ip); err != nil {
			return "", 0, err
		}
		host = net.IP(ip).String()
	case 3:
		var n [1]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return "", 0, err
		}
		name := make([]byte, n[0])
		if _, err := io.ReadFull(c, name); err != nil {
			return "", 0, err
		}
		host = string(name)
	default:
		socksReply(c, socksBadAddress)
		return "", 0, errors.New("bad address type")
	}
	var port [2]byte
	if _, err := io.ReadFull(c, port[:]); err != nil {
		return "", 0, err
	}
	return host, int(binary.BigEndian.Uint16(port[:])), nil
}

func socksReply(c net.Conn, code byte) error {
	_, err := c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}
