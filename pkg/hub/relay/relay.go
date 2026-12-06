// Package relay implements the SOCKS5-over-WebSocket relay (docs/PROTOCOL.md
// section 8). An edge at home lends the hub its internet connection, because
// YouTube refuses datacenter addresses. The hub offers it as a SOCKS5 proxy on
// a local port for yt-dlp and the lookup service; each connection becomes a
// stream over the edge's link: relay_open, data on channel 3, relay_ack for
// flow control, relay_close. The edge decides which hosts it connects to.
package relay

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"time"
)

const (
	// Chan is the binary channel ID for relay data frames.
	Chan = 3

	defaultWindow  = 64 << 10
	defaultStreams = 4
	openTimeout    = 15 * time.Second
	writeTimeout   = 5 * time.Second
	chunkSize      = 16 << 10
)

// Role describes an edge's relay capabilities from its hello message.
type Role struct {
	Streams int  `json:"streams"` // most open at once
	Window  int  `json:"window"`  // bytes in flight, each way
	Backup  bool `json:"backup"`  // used only when no other relay edge has a stream free
}

// Edge is a connected edge capable of relaying streams.
type Edge interface {
	ID() string
	Role() *Role
	Since() time.Time
	Send(data []byte) bool
	WriteBinary(ctx context.Context, data []byte) error
}

// Server multiplexes local SOCKS5 connections over relay edges.
type Server struct {
	log   *slog.Logger
	edges func() []Edge

	mu      sync.Mutex
	next    uint32
	streams map[uint32]*stream
}

type stream struct {
	id     uint32
	e      Edge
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
func (s *stream) push(data []byte) (ok, overrun bool) {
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
func (s *stream) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.cond.Broadcast()
	if !s.outClosed {
		s.outClosed = true
		close(s.out)
	}
}

// New creates a relay server that logs to log and queries edges for available
// relay edges.
func New(log *slog.Logger, edges func() []Edge) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{log: log, edges: edges, streams: map[uint32]*stream{}}
}

func (r *Role) window() int {
	if r == nil || r.Window <= 0 {
		return defaultWindow
	}
	return min(r.Window, 1<<20)
}

func (r *Role) maxStreams() int {
	if r == nil || r.Streams <= 0 {
		return defaultStreams
	}
	return r.Streams
}

// Serve accepts SOCKS5 clients on ln until it closes.
func (r *Server) Serve(ln net.Listener) error {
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
func (r *Server) pickEdge() Edge {
	var edges []Edge
	for _, e := range r.edges() {
		if e.Role() != nil {
			edges = append(edges, e)
		}
	}
	slices.SortFunc(edges, func(a, b Edge) int {
		if a.Role().Backup != b.Role().Backup {
			if a.Role().Backup {
				return 1
			}
			return -1
		}
		return b.Since().Compare(a.Since())
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	open := map[Edge]int{}
	for _, s := range r.streams {
		open[s.e]++
	}
	for _, e := range edges {
		if open[e] < e.Role().maxStreams() {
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

func (r *Server) serveClient(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(openTimeout + 5*time.Second))
	host, port, err := socksHandshake(c)
	if err != nil {
		r.log.Debug("Relay: bad SOCKS request", "err", err)
		return
	}
	e := r.pickEdge()
	if e == nil {
		r.log.Warn("Relay: no edge to relay through", "host", host)
		socksReply(c, socksFailure)
		return
	}
	window := e.Role().window()
	s := &stream{e: e, conn: c, opened: make(chan string, 1), out: make(chan []byte, 1024),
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
			r.log.Info("Relay: the edge refused", "host", host, "reason", why)
			socksReply(c, socksNotAllowed)
			return
		}
	case <-time.After(openTimeout):
		socksReply(c, socksUnreachable)
		return
	}
	if socksReply(c, socksOK) != nil {
		return
	}
	c.SetDeadline(time.Time{})
	r.log.Debug("Relay: stream open", "stream", s.id, "host", host, "via", e.ID())

	go r.toClient(s)
	r.toEdge(s)
}

// toEdge copies from the client to the edge, within the window.
func (r *Server) toEdge(s *stream) {
	buf := make([]byte, 6+chunkSize)
	buf[0], buf[1] = Chan, 0
	binary.BigEndian.PutUint32(buf[2:6], s.id)
	for {
		s.mu.Lock()
		for s.credit == 0 && !s.closed {
			s.cond.Wait()
		}
		// Reserved before the read: an ack arriving meanwhile is capped
		// at the window, so taking it after would lose credit.
		room, closed := min(s.credit, chunkSize), s.closed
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
			werr := s.e.WriteBinary(ctx, buf[:6+n])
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
func (r *Server) toClient(s *stream) {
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
func (r *Server) finish(s *stream, why string) {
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

func (r *Server) stream(e Edge, id uint32) *stream {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.streams[id]; s != nil && s.e == e {
		return s
	}
	return nil
}

// FromEdge handles relay_* messages.
func (r *Server) FromEdge(e Edge, typ string, data []byte) {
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
		s.credit = min(s.credit+max(m.Bytes, 0), e.Role().window())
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

// Data handles a channel-3 frame from the edge.
func (r *Server) Data(e Edge, payload []byte) {
	if len(payload) < 4 {
		return
	}
	s := r.stream(e, binary.BigEndian.Uint32(payload[:4]))
	if s == nil {
		return
	}
	if _, overrun := s.push(append([]byte(nil), payload[4:]...)); overrun {
		// More than the window: the edge broke the rules.
		r.log.Warn("Relay: edge overran the window; closing the stream", "edge", e.ID(), "stream", s.id)
		go r.finish(s, "")
	}
}

// EdgeLeft closes the edge's streams.
func (r *Server) EdgeLeft(e Edge) {
	r.mu.Lock()
	var gone []*stream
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

func (r *Server) sendJSON(e Edge, msg any) {
	data, _ := json.Marshal(msg)
	if !e.Send(data) {
		r.log.Warn("Relay: edge queue full", "edge", e.ID())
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
