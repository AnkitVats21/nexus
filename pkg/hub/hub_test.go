package hub

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"nexus/pkg/hub/directory"
	"nexus/pkg/hub/relay"

	"github.com/coder/websocket"
)

const testToken = "test-token"

func dial(t *testing.T, ctx context.Context, url string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	return conn
}

func read(t *testing.T, ctx context.Context, conn *websocket.Conn) map[string]any {
	t.Helper()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("bad JSON %q: %v", data, err)
	}
	return m
}

func write(t *testing.T, ctx context.Context, conn *websocket.Conn, v any) {
	t.Helper()
	data, _ := json.Marshal(v)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// connectBoard connects a fake board whose HTTP server is boardHTTP.
func connectBoard(t *testing.T, ctx context.Context, hubURL string, boardHTTP *httptest.Server, token string) (*websocket.Conn, map[string]any) {
	t.Helper()
	port := 80
	if boardHTTP != nil {
		port, _ = strconv.Atoi(boardHTTP.URL[strings.LastIndex(boardHTTP.URL, ":")+1:])
	}
	conn := dial(t, ctx, "ws"+strings.TrimPrefix(hubURL, "http")+BoardPath)
	write(t, ctx, conn, map[string]any{"type": "hello", "proto": 1, "id": "aabbcc", "name": "Nexus", "fw": "test", "http_port": port, "token": token})
	return conn, read(t, ctx, conn)
}

func newTestHub(t *testing.T) (*Hub, *httptest.Server) {
	h := New(Config{Version: "test", Tokens: []string{testToken}})
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)
	return h, srv
}

func TestBadTokenRefused(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srv := newTestHub(t)
	_, reply := connectBoard(t, ctx, srv.URL, nil, "wrong")
	if reply["type"] != "rejected" {
		t.Fatalf("got %v, want rejected", reply)
	}
}

func TestStateFanOutAndCommands(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srv := newTestHub(t)
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	// No board yet: a browser is turned away.
	early := dial(t, ctx, wsBase+"/api/ws")
	if _, _, err := early.Read(ctx); websocket.CloseStatus(err) != closeBoardOffline {
		t.Fatalf("browser without a board: %v", err)
	}

	boardConn, welcome := connectBoard(t, ctx, srv.URL, nil, testToken)
	if welcome["type"] != "welcome" {
		t.Fatalf("got %v, want welcome", welcome)
	}
	write(t, ctx, boardConn, map[string]any{"connected": true, "up": 1})

	// Both browsers get the state; the second one connects after it was sent.
	b1 := dial(t, ctx, wsBase+"/api/ws")
	if got := read(t, ctx, b1); got["up"] != float64(1) {
		t.Fatalf("browser 1 state: %v", got)
	}
	b2 := dial(t, ctx, wsBase+"/api/ws")
	if got := read(t, ctx, b2); got["up"] != float64(1) {
		t.Fatalf("browser 2 state: %v", got)
	}
	write(t, ctx, boardConn, map[string]any{"connected": true, "up": 2})
	for i, b := range []*websocket.Conn{b1, b2} {
		if got := read(t, ctx, b); got["up"] != float64(2) {
			t.Fatalf("browser %d push: %v", i+1, got)
		}
	}

	// A browser command reaches the board as sent.
	write(t, ctx, b2, map[string]any{"cmd": "volume", "value": 40})
	if got := read(t, ctx, boardConn); got["cmd"] != "volume" || got["value"] != float64(40) {
		t.Fatalf("board got %v", got)
	}
	// Whatever the value's type: a bool (mic_mute) is passed on too.
	write(t, ctx, b2, map[string]any{"cmd": "mic_mute", "value": true})
	if got := read(t, ctx, boardConn); got["cmd"] != "mic_mute" || got["value"] != true {
		t.Fatalf("board got %v", got)
	}

	// Transcript: kept by the hub, sent whole on subscribe, deltas after.
	write(t, ctx, boardConn, map[string]any{"type": "transcript", "seq": 2, "entries": []any{
		map[string]any{"id": 1, "seq": 1, "role": "user", "text": "hi"},
		map[string]any{"id": 2, "seq": 2, "role": "model", "text": "hel"},
	}})
	time.Sleep(50 * time.Millisecond) // let the hub merge it
	write(t, ctx, b1, map[string]any{"cmd": "subscribe", "transcript": true})
	full := read(t, ctx, b1)
	if full["type"] != "transcript" || len(full["entries"].([]any)) != 2 {
		t.Fatalf("full transcript: %v", full)
	}
	write(t, ctx, boardConn, map[string]any{"type": "transcript", "seq": 3, "entries": []any{
		map[string]any{"id": 2, "seq": 3, "role": "model", "text": "hello"},
	}})
	if got := read(t, ctx, b1); got["seq"] != float64(3) {
		t.Fatalf("delta: %v", got)
	}
	// b2 didn't subscribe: its next frame is the next state push.
	write(t, ctx, boardConn, map[string]any{"connected": true, "up": 3})
	for i, b := range []*websocket.Conn{b1, b2} {
		if got := read(t, ctx, b); got["up"] != float64(3) {
			t.Fatalf("browser %d got %v", i+1, got)
		}
	}

	// The board drops: browsers are closed so they reconnect and wait.
	boardConn.Close(websocket.StatusNormalClosure, "")
	if _, _, err := b1.Read(ctx); websocket.CloseStatus(err) != closeBoardOffline {
		t.Fatalf("browser after the board left: %v", err)
	}
}

func TestAPIProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	boardHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		io.WriteString(w, r.Method+" "+r.URL.RequestURI()+" "+string(body))
	}))
	defer boardHTTP.Close()
	_, srv := newTestHub(t)

	if res, _ := http.Get(srv.URL + "/api/music/status"); res.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("no board: status %d", res.StatusCode)
	}

	// The hub forwards to the board's address as the hub sees it (127.0.0.1 here).
	connectBoard(t, ctx, srv.URL, boardHTTP, testToken)
	res, err := http.Post(srv.URL+"/api/alarms?x=1", "application/json", strings.NewReader(`{"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	if string(body) != `POST /api/alarms?x=1 {"a":1}` {
		t.Fatalf("proxied: %q", body)
	}
}

func TestDashboardFiles(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("index"), 0o644)
	os.MkdirAll(filepath.Join(dir, "assets"), 0o755)
	os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("js"), 0o644)
	h := New(Config{Version: "test", WebDir: dir})
	srv := httptest.NewServer(h.Handler())
	defer srv.Close()

	for path, want := range map[string]string{"/": "index", "/assets/app.js": "js", "/library": "index", "/../etc/passwd": "index"} {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		if string(body) != want {
			t.Errorf("%s: got %q, want %q", path, body, want)
		}
	}
}

func TestTranscriptCap(t *testing.T) {
	tr := NewTranscript()
	for i := 1; i <= MaxTranscriptEntries+5; i++ {
		msg, _ := json.Marshal(map[string]any{"seq": i, "entries": []any{map[string]any{"id": i, "text": "x"}}})
		if err := tr.Merge(msg); err != nil {
			t.Fatal(err)
		}
	}
	var full transcriptMsg
	json.Unmarshal(tr.Full(), &full)
	if len(full.Entries) != MaxTranscriptEntries || full.Seq != MaxTranscriptEntries+5 {
		t.Fatalf("entries %d seq %d", len(full.Entries), full.Seq)
	}
	var first entryID
	json.Unmarshal(full.Entries[0], &first)
	if first.ID != 6 {
		t.Fatalf("oldest kept id %d, want 6", first.ID)
	}
}

func TestValidTextDropsCutCharacter(t *testing.T) {
	// "भज" with its last character cut after the first byte, as the
	// board's fixed-size title buffer leaves it.
	msg := []byte("{\"title\":\"भ\xe0\",\"artist\":\"x\"}")
	got := validText(msg)
	if !utf8.Valid(got) || string(got) != "{\"title\":\"भ\",\"artist\":\"x\"}" {
		t.Fatalf("got %q", got)
	}
	ok := []byte(`{"a":"b"}`)
	if g := validText(ok); &g[0] != &ok[0] {
		t.Fatal("copied a valid frame")
	}
}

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
			if len(data) < 6 || data[0] != relay.Chan {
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
	buf[0] = relay.Chan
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
	if c, code := socksConnect(t, socks.Addr().String(), "router.local", 80); code != 2 {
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

func TestDirectoryOffByDefault(t *testing.T) {
	srv := New(Config{Tokens: []string{testToken}}).Handler()
	req := httptest.NewRequest(http.MethodPost, directory.AnnouncePath, strings.NewReader(`{"name":"hp","lan_url":"http://192.168.1.5:8380/"}`))
	req.RemoteAddr = "127.0.0.1:5555"
	req.Header.Set("X-Real-IP", "203.0.113.5")
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code == 200 {
		t.Fatal("announce accepted without Directory")
	}
}
