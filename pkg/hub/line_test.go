package hub

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func newLineHub(t *testing.T) (*Hub, *fakeGemini, *httptest.Server) {
	t.Helper()
	g := newFakeGemini(t)
	h := New(Config{Version: "test", Tokens: []string{testToken}, AgentTokens: []string{testAgentToken},
		GeminiKey: "gemini-key", GeminiURL: g.url(), VoiceLead: 100 * time.Millisecond})
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)
	return h, g, srv
}

func connectLine(t *testing.T, ctx context.Context, hubURL, token string) (*websocket.Conn, map[string]any) {
	t.Helper()
	conn := dial(t, ctx, "ws"+strings.TrimPrefix(hubURL, "http")+EdgePath)
	conn.SetReadLimit(1 << 20)
	write(t, ctx, conn, map[string]any{"type": "hello", "proto": 2, "id": "line-pc", "name": "PC", "kind": "line", "token": token})
	return conn, read(t, ctx, conn)
}

// lineNext reads the daemon's next text message of the given type; binary
// frames are returned through bin when it is not nil.
func lineNext(t *testing.T, ctx context.Context, conn *websocket.Conn, want string) map[string]any {
	t.Helper()
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("line daemon read (waiting for %s): %v", want, err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var m map[string]any
		json.Unmarshal(data, &m)
		if m["type"] == want {
			return m
		}
	}
}

func TestLineBadToken(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, srv := newLineHub(t)
	_, m := connectLine(t, ctx, srv.URL, "wrong")
	if m["type"] != "rejected" {
		t.Fatalf("got %v", m)
	}
}

func TestLineOpenTalkAndClose(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	h, _, srv := newLineHub(t)

	agent, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	got := make(chan map[string]any, 4)
	go answerMessages(ctx, agent, true, true, got)

	line, welcome := connectLine(t, ctx, srv.URL, testAgentToken)
	if welcome["type"] != "welcome" || welcome["line"] != true {
		t.Fatalf("line welcome: %v", welcome)
	}

	board, _ := connectBoard(t, ctx, srv.URL, nil, testToken)
	br := &boardReader{t: t, conn: board}
	write(t, ctx, board, map[string]any{"type": "session_start", "setup": boardSetup(), "keepalive_s": 60, "resume_min": 60, "text": "line"})
	br.next(ctx, "session_ready")

	// Gemini calls open_line, says its sentence, and the turn ends: the line opens.
	br.next(ctx, "line_open")
	if m := lineNext(t, ctx, line, "line_open"); m["board"] == nil {
		t.Fatalf("line_open: %v", m)
	}

	// Mic audio now goes to the daemon, not to Gemini.
	board.Write(ctx, websocket.MessageBinary, append([]byte{chanMic, 0}, make([]byte, 640)...))
	for {
		typ, data, err := line.Read(ctx)
		if err != nil {
			t.Fatalf("daemon read: %v", err)
		}
		if typ == websocket.MessageBinary {
			if data[0] != chanMic || len(data) != 642 {
				t.Fatalf("mic frame to the daemon: channel %d, %d bytes", data[0], len(data))
			}
			break
		}
	}

	// The daemon's PCM plays on the board; reply_end ends the turn there.
	line.Write(ctx, websocket.MessageBinary, append([]byte{chanVoice, 0}, make([]byte, 2880)...))
	write(t, ctx, line, map[string]any{"type": "reply_end"})
	// Gemini's last sentence (queued before the line opened) ends with its own turn_complete.
	br.next(ctx, "turn_complete")
	br.next(ctx, "turn_complete")
	if br.audio != fakeReplyBytes+2880 {
		t.Fatalf("board got %d bytes of audio, want %d (Gemini's sentence + the line's)", br.audio, fakeReplyBytes+2880)
	}

	// Text for the agent goes through tell_agent.
	write(t, ctx, line, map[string]any{"type": "user_text", "text": "run the hub tests"})
	if m := <-got; m["text"] != "run the hub tests" {
		t.Fatalf("agent_message: %v", m)
	}
	if m := lineNext(t, ctx, line, "delivered"); toolMap(t, mustJSON(m["result"]))["status"] != "delivered" {
		t.Fatalf("delivered: %v", m)
	}

	// Say routes to the daemon only while a line is open.
	if !h.lineSay("done") {
		t.Fatal("lineSay found no open line")
	}
	if m := lineNext(t, ctx, line, "say"); m["text"] != "done" {
		t.Fatalf("say: %v", m)
	}

	// A new board session is refused while the line is open.
	write(t, ctx, board, map[string]any{"type": "session_start", "setup": boardSetup(), "keepalive_s": 0, "resume_min": 0})
	if m := br.next(ctx, "session_error"); m["reason"] != "the line is open" {
		t.Fatalf("session_error: %v", m)
	}

	// Closing from the PC: the board is told, the daemon gets line_closed.
	write(t, ctx, line, map[string]any{"type": "close_line"})
	br.next(ctx, "line_close")
	lineNext(t, ctx, line, "line_closed")
	if h.lineSay("late") {
		t.Fatal("lineSay worked after the line closed")
	}
}

func TestLineClosesWhenTheDaemonLeaves(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _, srv := newLineHub(t)
	agent, _ := connectAgent(t, ctx, srv.URL, "agent-claude", "Claude", testAgentToken)
	go answerMessages(ctx, agent, true, true, make(chan map[string]any, 4))
	line, _ := connectLine(t, ctx, srv.URL, testAgentToken)
	board, _ := connectBoard(t, ctx, srv.URL, nil, testToken)
	br := &boardReader{t: t, conn: board}
	write(t, ctx, board, map[string]any{"type": "session_start", "setup": boardSetup(), "keepalive_s": 60, "resume_min": 60, "text": "line"})
	br.next(ctx, "line_open")
	line.Close(websocket.StatusNormalClosure, "bye")
	br.next(ctx, "line_close")
}

func TestOpenLineWithoutDaemon(t *testing.T) {
	_, _, srv := newLineHub(t)
	_ = srv
	h := New(Config{Version: "test", AgentTokens: []string{testAgentToken}})
	v := h.voiceFor("b")
	if res := toolMap(t, v.openLineTool()); res["status"] != "unavailable" {
		t.Fatalf("result %v", res)
	}
}
