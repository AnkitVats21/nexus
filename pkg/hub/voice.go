package hub

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"nexus/pkg/hub/bluetooth"
	"nexus/pkg/hub/recap"

	"github.com/coder/websocket"
)

// Voice sessions (phase 2): the board sends its Gemini setup with
// session_start, mic audio up (channel 1) and tool answers; the hub holds the
// Gemini Live connection and sends the reply down as PCM (channel 2), paced.
// Resumption, goAway handoffs, the Google Search quota fallback, keeping the
// connection warm after a session and MCP tools are the hub's business.

const (
	DefaultGeminiURL = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

	uplinkFlagOpus = 0x02

	defaultVoiceLead  = 1500 * time.Millisecond
	geminiDialTimeout = 10 * time.Second
	geminiReadLimit   = 8 << 20
	micBufferMax      = 16000 * 2 * 4 // 4 s held while the connection is (re)made
	maxConnectTries   = 3             // per session, counting fallbacks and handoffs

	// The same line the board adds with Google Search in the setup
	// (GeminiProtocol::transmitSetupHandshake).
	searchInstruction = "You have Google Search. Use it for anything current or that you are unsure of: news, " +
		"prices, markets, sports, weather, events, recent facts. Never say you lack real-time " +
		"data without searching first."

	// The heading the board puts before its memory file in the instructions
	// (waveshare GeminiProtocol.cpp), and the section it adds after it.
	boardMemoryHeading = "You have access to the following long-term memory context containing facts, notes, " +
		"or preferences about the user from previous conversations. Use it to inform your responses:\n"
	boardAfterMemory = "\n\nWhen the user wants the conversation to end"
	boardMemoryTool  = "save_to_memory"
	memoryToolName   = "memory"
	// Most of the memory put in the instructions; the rest is recalled.
	memorySummaryBytes = 4 << 10
	memoryInstruction  = "You have a long-term memory (the memory tool). When the user asks you to remember something, " +
		"or you learn something lasting about them, remember it. Before answering a question that may depend on " +
		"what you were told before, recall it."
	// With recaps, what is learnt is remembered after the conversation.
	memoryInstructionRecaps = "You have a long-term memory (the memory tool). Use it when the user asks you to remember " +
		"or forget something. What you learn in conversation is remembered for you after it ends: don't save it yourself " +
		"and don't announce that you will remember it. Before answering a question that may depend on what you were " +
		"told before, recall it."
	recapsShown  = 3                  // recaps in the instructions
	recapsWithin = 7 * 24 * time.Hour // and how old they may be
)

// Board -> hub voice messages.
type sessionStartMsg struct {
	Setup      map[string]any `json:"setup"`
	WebSearch  bool           `json:"web_search"`
	KeepaliveS int            `json:"keepalive_s"`
	ResumeMin  int            `json:"resume_min"`
	Text       string         `json:"text"`
	// A new conversation (the board switched assistant profile): the setup
	// changed, so no kept connection and no resumption.
	Fresh bool `json:"fresh"`
}

type geminiConn struct {
	ws           *websocket.Conn
	cancel       context.CancelFunc
	ready        bool
	resuming     bool
	search       bool
	model        string
	replaced     bool // closed on purpose (handoff, new session): not an error
	connected    time.Time
	groupedNames map[string]string // call id -> grouped tool name for functionResponse
}

// voiceSession is the voice state of one board. It outlives the board's
// connection, so a reconnecting board can resume its conversation.
type voiceSession struct {
	h   *Hub
	id  string
	log *slog.Logger

	mu        sync.Mutex
	b         *edge // nil while the board is away
	active    bool  // a board session is running
	announced bool  // session_ready sent for this session
	tries     int
	gc        *geminiConn
	parkTimer *time.Timer

	start         sessionStartMsg
	boardTools    map[string]bool
	musicTools    bool // the hub's music tools replace the edge's
	btTool        bool // the hub's bluetooth tool (Orbit's speakers here)
	agentTools    bool // tell_agent / agent_status (Pluto): the hub accepts agents
	handle        string
	handleAt      time.Time
	forceResume   bool
	searchRefused map[string]bool

	micBytes int // this session's mic audio, logged at its end

	tr            *recap.Transcript // this session's text, for Config.Recaps
	boardWantsOut bool              // the board asked for the model's transcription

	opusDec      *opusDecoder
	uplinkFormat string
	opusAllowed  bool
	opusWarned   bool
	micPackets   int
	bytesIn      int
	decodeErrors int
	pcmBytes     int
	pcmScratch   []int16
	decScratch   []byte

	pendingMic  [][]byte
	pendingSize int
	pendingText string

	owed       bool // the person was heard / a tool answered: a reply is owed
	outputting bool // reply audio or a tool call since the last turn end
	dropReply  bool // the board interrupted: drop audio until the turn ends
	handoff    bool // goAway: move to a new connection at the next turn end
	endSent    bool // end_after_reply sent in this turn

	// Per reply, logged at its end.
	replyFirst, replyLast time.Time
	replyBytes            int
	replyMaxGap           time.Duration
}

func (h *Hub) voiceFor(id string) *voiceSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	v := h.voices[id]
	if v == nil {
		v = &voiceSession{h: h, id: id, log: h.log.With("board", id), searchRefused: map[string]bool{}}
		h.voices[id] = v
	}
	return v
}

func (h *Hub) voiceEnabled() bool { return h.cfg.GeminiKey != "" }

func (v *voiceSession) attach(b *edge) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.b = b
	if b != nil {
		v.uplinkFormat = b.voiceUp
		v.opusAllowed = (b.voiceUp == "opus")
	}
}

// detach: the board's connection is gone; its session ends with it.
func (v *voiceSession) detach(b *edge) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.b != b {
		return
	}
	v.b = nil
	if v.active {
		v.log.Info("Board left during a voice session")
	}
	v.endLocked(false)
}

// ─────────────────────────────────────────────────────────────────────────────
// From the board
// ─────────────────────────────────────────────────────────────────────────────

func (v *voiceSession) fromBoard(typ string, data []byte) {
	switch typ {
	case "session_start":
		var m sessionStartMsg
		if err := json.Unmarshal(data, &m); err != nil || m.Setup == nil {
			v.sendBoard(map[string]any{"type": "session_error", "reason": "bad session_start"})
			return
		}
		v.startSession(m)
	case "text_turn":
		var m struct {
			Text string `json:"text"`
		}
		json.Unmarshal(data, &m)
		v.mu.Lock()
		if v.active && m.Text != "" {
			v.pendingText = m.Text
			v.owed = true
			v.flushPendingLocked()
		}
		v.mu.Unlock()
	case "tool_response":
		var m struct {
			ID     string          `json:"id"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(data, &m) != nil || m.ID == "" {
			return
		}
		v.mu.Lock()
		v.owed = true
		gc := v.gc
		v.mu.Unlock()
		v.sendToolResponse(gc, m.ID, m.Result)
	case "interrupt":
		v.mu.Lock()
		if v.b != nil {
			v.b.voiceQ.flush()
		}
		// Only a reply still arriving has audio left to drop.
		if v.outputting {
			v.dropReply = true
		}
		v.owed = true
		v.mu.Unlock()
	case "session_end":
		v.mu.Lock()
		v.endLocked(true)
		v.mu.Unlock()
	}
}

// mic handles a channel 1 binary frame payload.
// flags: byte 1 of channel 1 frame (bit 1: 0x02 = Opus, 0x00 = raw PCM).
// payload: byte 2.. of channel 1 frame.
func (v *voiceSession) mic(flags byte, payload []byte) {
	t0 := time.Now()
	v.mu.Lock()
	if w := time.Since(t0); w > 200*time.Millisecond {
		v.log.Warn("Mic waited for the session lock", "ms", w.Milliseconds())
	}
	defer v.mu.Unlock()
	if !v.active || len(payload) == 0 {
		return
	}
	v.bytesIn += len(payload)

	if flags&uplinkFlagOpus != 0 {
		if !v.opusAllowed && !v.opusWarned {
			v.opusWarned = true
			v.log.Warn("Opus frame received but opus was not negotiated for edge", "id", v.id)
		}
		if v.opusDec == nil {
			dec, err := newOpusDecoder(16000, 1)
			if err != nil {
				v.log.Error("Failed to create Opus decoder", "err", err)
				v.decodeErrors++
				return
			}
			v.opusDec = dec
		}

		if len(v.pcmScratch) < 1920 {
			v.pcmScratch = make([]int16, 1920)
		}
		v.decScratch = v.decScratch[:0]
		offset := 0
		for offset < len(payload) {
			if offset+2 > len(payload) {
				v.log.Warn("Malformed Opus frame: truncated packet length header", "offset", offset, "len", len(payload))
				v.decodeErrors++
				break
			}
			pktLen := int(binary.LittleEndian.Uint16(payload[offset : offset+2]))
			offset += 2
			if offset+pktLen > len(payload) {
				v.log.Warn("Malformed Opus frame: packet length exceeds frame", "pktLen", pktLen, "remaining", len(payload)-offset)
				v.decodeErrors++
				break
			}
			pkt := payload[offset : offset+pktLen]
			offset += pktLen

			n, err := v.opusDec.Decode(pkt, v.pcmScratch)
			if err != nil {
				v.log.Warn("Opus decode failed", "err", err)
				v.decodeErrors++
				continue
			}
			v.micPackets++
			for i := 0; i < n; i++ {
				s := uint16(v.pcmScratch[i])
				v.decScratch = append(v.decScratch, byte(s), byte(s>>8))
			}
		}

		if len(v.decScratch) > 0 {
			v.queueMicLocked(v.decScratch)
		}
	} else {
		v.micPackets++
		v.queueMicLocked(payload)
	}
}

func (v *voiceSession) queueMicLocked(pcm []byte) {
	v.pcmBytes += len(pcm)
	v.micBytes = v.pcmBytes
	if v.gc == nil || !v.gc.ready {
		buf := append([]byte(nil), pcm...)
		v.pendingMic = append(v.pendingMic, buf)
		v.pendingSize += len(buf)
		for v.pendingSize > micBufferMax && len(v.pendingMic) > 1 {
			v.pendingSize -= len(v.pendingMic[0])
			v.pendingMic = v.pendingMic[1:]
		}
		return
	}
	v.sendMicLocked(pcm)
}

func (v *voiceSession) startSession(m sessionStartMsg) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.h.voiceEnabled() {
		v.sendBoardLocked(map[string]any{"type": "session_error", "reason": "the hub has no Gemini key"})
		return
	}
	if v.parkTimer != nil {
		v.parkTimer.Stop()
		v.parkTimer = nil
	}
	v.active = true
	if v.h.cfg.Recaps != nil && v.tr == nil {
		v.tr = recap.NewTranscript(v.id, time.Now())
	}
	v.endSent = false
	v.announced = false
	v.tries = 0
	v.start = m
	v.musicTools = v.h.music != nil && v.b != nil && !v.b.legacy
	v.boardTools = declaredNames(m.Setup)
	if v.musicTools {
		for n := range musicToolNames {
			delete(v.boardTools, n)
		}
		v.h.music.voiceActive(v.id, true)
	}
	v.btTool = v.h.bt != nil
	if v.btTool {
		delete(v.boardTools, bluetooth.ToolName)
	}
	v.agentTools = len(v.h.cfg.AgentTokens) > 0
	if v.b != nil {
		v.uplinkFormat = v.b.voiceUp
		v.opusAllowed = (v.b.voiceUp == "opus")
	}
	if v.uplinkFormat == "" {
		v.uplinkFormat = "pcm"
	}
	if v.opusDec != nil {
		v.opusDec.Close()
		v.opusDec = nil
	}
	v.micPackets = 0
	v.bytesIn = 0
	v.decodeErrors = 0
	v.pcmBytes = 0
	v.opusWarned = false
	v.log.Info("Voice session starting", "uplink", v.uplinkFormat)

	v.pendingMic, v.pendingSize = nil, 0
	v.pendingText = m.Text
	v.owed = m.Text != ""
	v.outputting, v.dropReply = false, false
	if v.b != nil {
		v.b.voiceQ.flush()
	}
	if m.Fresh {
		v.handle = ""
		v.forceResume = false
	}
	if gc := v.gc; gc != nil && gc.ready && !v.handoff && !m.Fresh && gc.model == modelName(m.Setup) {
		v.log.Info("Voice session on the kept connection")
		v.announceLocked()
		v.flushPendingLocked()
		return
	}
	v.closeGeminiLocked()
	v.connectLocked()
}

// endLocked ends the board's session. keep: the connection may stay open
// for keepalive_s, if nothing is owed or arriving.
func (v *voiceSession) endLocked(keep bool) {
	wasActive := v.active
	v.active = false
	if wasActive {
		v.log.Info("Voice session ended",
			"mic_ms", v.pcmBytes/32,
			"packets", v.micPackets,
			"bytes_in", v.bytesIn,
			"decode_errors", v.decodeErrors,
		)
		if v.h.music != nil {
			v.h.music.voiceActive(v.id, false)
		}
	}
	if v.tr != nil {
		v.h.cfg.Recaps.Finish(v.tr)
		v.tr = nil
	}
	if v.opusDec != nil {
		v.opusDec.Close()
		v.opusDec = nil
	}
	v.micBytes = 0
	v.micPackets = 0
	v.bytesIn = 0
	v.decodeErrors = 0
	v.pcmBytes = 0
	v.opusWarned = false
	v.pendingMic, v.pendingSize, v.pendingText = nil, 0, ""
	if v.b != nil {
		v.b.voiceQ.flush()
	}
	gc := v.gc
	if gc == nil {
		return
	}
	keepFor := time.Duration(v.start.KeepaliveS) * time.Second
	if keep && wasActive && gc.ready && keepFor > 0 && !v.owed && !v.outputting && !v.handoff {
		v.log.Info("Keeping the Gemini connection", "for", keepFor)
		v.parkTimer = time.AfterFunc(keepFor, func() {
			v.mu.Lock()
			defer v.mu.Unlock()
			if !v.active && v.gc == gc {
				v.log.Info("Keep-alive window over")
				v.closeGeminiLocked()
			}
		})
		return
	}
	v.closeGeminiLocked()
}

// ─────────────────────────────────────────────────────────────────────────────
// Sending
// ─────────────────────────────────────────────────────────────────────────────

func (v *voiceSession) announceLocked() {
	if v.announced {
		return
	}
	v.announced = true
	v.sendBoardLocked(map[string]any{"type": "session_ready", "resumed": v.gc != nil && v.gc.resuming})
}

func (v *voiceSession) flushPendingLocked() {
	if v.gc == nil || !v.gc.ready {
		return
	}
	for _, pcm := range v.pendingMic {
		v.sendMicLocked(pcm)
	}
	v.pendingMic, v.pendingSize = nil, 0
	if v.pendingText != "" {
		v.writeGeminiLocked(map[string]any{"realtimeInput": map[string]any{"text": v.pendingText}})
		v.pendingText = ""
	}
}

func (v *voiceSession) sendMicLocked(pcm []byte) {
	v.writeGeminiLocked(map[string]any{"realtimeInput": map[string]any{"audio": map[string]any{
		"mimeType": "audio/pcm;rate=16000", "data": base64.StdEncoding.EncodeToString(pcm)}}})
}

func (v *voiceSession) writeGeminiLocked(msg any) {
	gc := v.gc
	if gc == nil || gc.ws == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	t0 := time.Now()
	if err := gc.ws.Write(ctx, websocket.MessageText, mustJSON(msg)); err != nil {
		v.log.Warn("Write to Gemini failed", "err", err)
	}
	if w := time.Since(t0); w > 200*time.Millisecond {
		v.log.Warn("Slow write to Gemini", "ms", w.Milliseconds())
	}
}

func (v *voiceSession) sendBoard(msg any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.sendBoardLocked(msg)
}

func (v *voiceSession) sendBoardLocked(msg any) {
	if v.b == nil {
		return
	}
	select {
	case v.b.send <- mustJSON(msg):
	default:
		v.log.Warn("Board send queue full; dropped a voice message")
	}
}

// ─────────────────────────────────────────────────────────────────────────────

func (v *voiceSession) noteAudioLocked(n int) {
	now := time.Now()
	if v.replyFirst.IsZero() {
		v.replyFirst = now
	} else if gap := now.Sub(v.replyLast); gap > v.replyMaxGap {
		v.replyMaxGap = gap
	}
	v.replyLast = now
	v.replyBytes += n
}

// logReplyLocked: how fast Gemini delivered the reply to the hub.
func (v *voiceSession) logReplyLocked(how string) {
	if v.replyBytes == 0 {
		return
	}
	audio := time.Duration(v.replyBytes/2) * time.Second / voiceRate
	span := v.replyLast.Sub(v.replyFirst)
	rate := 0.0
	if span > 0 {
		rate = float64(audio) / float64(span)
	}
	v.log.Info("Reply delivery", "how", how, "audio_ms", audio.Milliseconds(), "span_ms", span.Milliseconds(),
		"rate", fmt.Sprintf("%.2fx", rate), "max_gap_ms", v.replyMaxGap.Milliseconds())
	v.replyFirst, v.replyLast, v.replyBytes, v.replyMaxGap = time.Time{}, time.Time{}, 0, 0
}

func mustJSON(v any) []byte {
	data, err := json.Marshal(v)
	if err != nil {
		panic(errors.Join(errors.New("hub: unencodable message"), err))
	}
	return data
}
