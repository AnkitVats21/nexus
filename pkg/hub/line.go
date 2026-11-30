package hub

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/coder/websocket"
)

// The line (docs/plans/pluto-line.md): a direct voice channel between the
// user and an agent. While it is open the board's mic goes to the line daemon
// on the user's PC instead of Gemini, and what the daemon sends back
// (PCM, 24 kHz) is played on the board. The daemon decides which speech is for
// the agent; the hub only routes and keeps watch: when the daemon goes away the
// line closes.
//
// Daemon -> hub: text frames (user_text, reply_end, stop_speech, close_line)
// and binary frames in the board's voice format (byte 0 = chanVoice, byte 1 =
// flags, then PCM16 mono 24 kHz).
// Hub -> daemon: text frames (line_open, line_closed, say) and binary mic
// frames (byte 0 = chanMic, byte 1 = 0, then PCM16 mono 16 kHz).

const (
	openLineToolName = "open_line"
	openLineDesc     = "Opens a direct voice line between the user and a coding agent (Claude): while it is open the user talks to the agent without you, " +
		"and you hear nothing until it closes. Use for 'connect me to Claude', 'open the line', 'let me talk to Claude directly'. " +
		"Say one short sentence that you are connecting them, in the same turn."

	lineQueueLen = 256
)

type lineOut struct {
	binary bool
	data   []byte
}

type lineConn struct {
	h      *Hub
	id     string
	conn   *websocket.Conn
	cancel context.CancelFunc
	send   chan lineOut
	voice  *voiceSession // the board session the line is open on; nil = not open (Hub.mu / voice.mu)
}

func (lc *lineConn) text(msg map[string]any) {
	select {
	case lc.send <- lineOut{data: mustJSON(msg)}:
	default:
	}
}

// mic sends 16 kHz PCM from the board; a slow daemon loses audio, never blocks the board.
func (lc *lineConn) mic(pcm []byte) {
	frame := make([]byte, 2+len(pcm))
	frame[0] = chanMic
	copy(frame[2:], pcm)
	select {
	case lc.send <- lineOut{binary: true, data: frame}:
	default:
	}
}

func (h *Hub) lineOnline() *lineConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.line
}

func (h *Hub) serveLine(conn *websocket.Conn, hello helloMsg) {
	if !h.agentTokenOK(hello.Token) {
		h.log.Warn("Line daemon refused: bad token", "id", hello.ID)
		h.writeNow(conn, map[string]any{"type": "rejected", "reason": "bad token"})
		conn.Close(closeRejected, "bad token")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	lc := &lineConn{h: h, id: hello.ID, conn: conn, cancel: cancel, send: make(chan lineOut, lineQueueLen)}

	h.mu.Lock()
	old := h.line
	h.line = lc
	h.mu.Unlock()
	if old != nil {
		go func() {
			h.closeLine(old, "replaced by a new daemon")
			old.conn.Close(closeReplaced, "another connection")
			old.cancel()
		}()
	}

	if err := h.writeNow(conn, map[string]any{"type": "welcome", "hub": "nexus-hub " + h.cfg.Version, "line": true}); err != nil {
		h.dropLine(lc, err)
		return
	}
	h.log.Info("Line daemon connected", "id", hello.ID)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case out := <-lc.send:
				typ := websocket.MessageText
				if out.binary {
					typ = websocket.MessageBinary
				}
				wctx, wcancel := context.WithTimeout(ctx, writeTimeout)
				err := conn.Write(wctx, typ, out.data)
				wcancel()
				if err != nil {
					h.dropLine(lc, err)
					return
				}
			}
		}
	}()
	go h.pingerWithPong(ctx, conn, nil, func(err error) { h.dropLine(lc, err) })

	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			h.dropLine(lc, err)
			return
		}
		if typ == websocket.MessageBinary {
			h.lineAudio(lc, data)
			continue
		}
		h.fromLine(ctx, lc, data)
	}
}

func (h *Hub) dropLine(lc *lineConn, err error) {
	h.mu.Lock()
	if h.line == lc {
		h.line = nil
	}
	h.mu.Unlock()
	h.closeLine(lc, "the line daemon went away")
	lc.cancel()
	lc.conn.Close(websocket.StatusNormalClosure, "")
	h.log.Info("Line daemon gone", "id", lc.id, "err", errText(err))
}

// lineAudio plays the daemon's PCM on the board.
func (h *Hub) lineAudio(lc *lineConn, frame []byte) {
	if len(frame) < 3 || frame[0] != chanVoice {
		return
	}
	pcm := frame[2 : len(frame)&^1]
	if v := lc.session(); v != nil {
		v.mu.Lock()
		if v.line == lc && v.b != nil {
			v.b.voiceQ.pushPCM(pcm)
		}
		v.mu.Unlock()
	}
}

func (lc *lineConn) session() *voiceSession {
	lc.h.mu.Lock()
	defer lc.h.mu.Unlock()
	return lc.voice
}

func (h *Hub) fromLine(ctx context.Context, lc *lineConn, data []byte) {
	var m struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		Agent string `json:"agent"`
	}
	if json.Unmarshal(data, &m) != nil {
		return
	}
	v := lc.session()
	switch m.Type {
	case "user_text":
		if strings.TrimSpace(m.Text) == "" {
			return
		}
		args, _ := json.Marshal(map[string]any{"text": m.Text, "agent": m.Agent})
		go func() {
			tctx, cancel := context.WithTimeout(ctx, 2*agentAckTimeout)
			defer cancel()
			res := h.tellAgent(tctx, args)
			lc.text(map[string]any{"type": "delivered", "result": json.RawMessage(res)})
		}()
	case "reply_end":
		if v != nil {
			v.mu.Lock()
			if v.line == lc && v.b != nil {
				v.b.voiceQ.pushText(mustJSON(map[string]any{"type": "turn_complete"}))
			}
			v.mu.Unlock()
		}
	case "stop_speech":
		if v != nil {
			v.mu.Lock()
			if v.line == lc && v.b != nil {
				v.b.voiceQ.flush()
				v.b.voiceQ.pushText(mustJSON(map[string]any{"type": "interrupted"}))
			}
			v.mu.Unlock()
		}
	case "close_line":
		h.closeLine(lc, "closed from the PC")
	}
}

// Say sends text for the daemon to speak (the agent's reply). False when no line is open.
func (h *Hub) lineSay(text string) bool {
	h.mu.Lock()
	lc := h.line
	open := lc != nil && lc.voice != nil
	h.mu.Unlock()
	if !open {
		return false
	}
	lc.text(map[string]any{"type": "say", "text": text})
	return true
}

// openLineTool is Gemini's open_line: the line opens once Gemini has said its
// sentence (the turn ends), so the user hears the confirmation.
func (v *voiceSession) openLineTool() json.RawMessage {
	lc := v.h.lineOnline()
	if lc == nil {
		return agentToolResult(map[string]any{"status": "unavailable", "detail": "the line daemon on the PC is not running"})
	}
	if v.h.agentOnlineCount() == 0 {
		return agentToolResult(map[string]any{"status": "unavailable", "detail": "no agent is online"})
	}
	v.mu.Lock()
	v.lineAfterTurn = lc
	v.mu.Unlock()
	return agentToolResult(map[string]any{"status": "opening", "detail": "the line opens when you finish this sentence"})
}

func (h *Hub) agentOnlineCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, a := range h.agents {
		if a.online {
			n++
		}
	}
	return n
}

// enterLineLocked switches the board's voice from Gemini to the line.
func (v *voiceSession) enterLineLocked() {
	lc := v.lineAfterTurn
	v.lineAfterTurn = nil
	if lc == nil || !v.active {
		return
	}
	v.h.mu.Lock()
	still := v.h.line == lc && lc.voice == nil
	if still {
		lc.voice = v
	}
	v.h.mu.Unlock()
	if !still {
		return
	}
	v.line = lc
	v.pendingMic, v.pendingSize = nil, 0
	v.closeGeminiLocked()
	v.log.Info("Line open")
	v.sendBoardLocked(map[string]any{"type": "line_open"})
	lc.text(map[string]any{"type": "line_open", "board": v.id})
}

// closeLine ends the line (daemon, user, board or hub): the board's mic and voice go back to normal.
func (h *Hub) closeLine(lc *lineConn, why string) {
	h.mu.Lock()
	v := lc.voice
	lc.voice = nil
	h.mu.Unlock()
	if v == nil {
		return
	}
	v.mu.Lock()
	if v.line == lc {
		v.line = nil
		v.log.Info("Line closed", "why", why)
		v.sendBoardLocked(map[string]any{"type": "line_close", "reason": why})
		if v.b != nil {
			v.b.voiceQ.flush()
		}
		v.endLocked(false)
	}
	v.mu.Unlock()
	lc.text(map[string]any{"type": "line_closed", "reason": why})
}
