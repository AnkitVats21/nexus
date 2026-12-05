package hub

// The music's voice tools (play, playback, music_output, music_status,
// volume) and the hub speakers' volume.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var musicToolNames = map[string]bool{"play": true, "playback": true, "music_output": true, "music_status": true}

// musicToolActs: the call changed the music (a command, not a question), so
// the board ends the session after the reply (end_after_reply).
func musicToolActs(name string, args json.RawMessage) bool {
	switch name {
	case "play", "playback":
		return true
	case "music_output":
		var a struct {
			Target string `json:"target"`
		}
		json.Unmarshal(args, &a)
		return a.Target != "" // without one it only lists the speakers
	}
	return false
}

// ─────────────────────────────────────────────────────────────────────────────
// Voice tools (the hub owns them: docs/PROTOCOL.md section 4)

func musicToolDeclarations() []map[string]any {
	str := func(desc string, enum ...string) map[string]any {
		p := map[string]any{"type": "STRING", "description": desc}
		if len(enum) > 0 {
			p["enum"] = enum
		}
		return p
	}
	return []map[string]any{
		{"name": "play", "description": "Plays a song: now (clears the queue), or next (right after the current track). Pass what the user asked for as the query.",
			"parameters": map[string]any{"type": "OBJECT", "required": []string{"query"}, "properties": map[string]any{
				"query": str("Song title and/or artist, or a genre, e.g. 'Blinding Lights'."),
				"when":  str("'now' (default) or 'next'.", "now", "next")}}},
		{"name": "playback", "description": "Controls music playback. 'stop' also clears the queue; 'resume' is for 'play' or 'resume' without a song name.",
			"parameters": map[string]any{"type": "OBJECT", "required": []string{"action"}, "properties": map[string]any{
				"action": str("pause, resume, stop, next or previous.", "pause", "resume", "stop", "next", "previous")}}},
		{"name": "music_output", "description": "Moves the music to another speaker, carrying on the current song from where it is: this device ('here'), or another device by its name (a PC, a Raspberry Pi, a phone). Use for 'play it on my PC' or 'bring the music back here'. Without a target it lists the speakers and says where the music plays now. When only one other speaker is connected, any name picks it.",
			"parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{
				"target": str("'here', or a speaker's name; omit to list them.")}}},
		{"name": "music_status", "description": "Says what music is playing (title, artist, position, which speaker) and what is queued next. Use for 'what song is this', 'what's playing', 'what's next in the queue'.",
			"parameters": map[string]any{"type": "OBJECT", "properties": map[string]any{}}},
	}
}

// volumeToolName is the board's own volume tool. With the hub running the
// music, the hub declares it instead, with a target, and sets a hub
// speaker's volume itself; a call for the board goes on to the board.
const volumeToolName = "volume"

func volumeToolDeclaration() map[string]any {
	return map[string]any{"name": volumeToolName,
		"description": "Sets a speaker's volume, 0-100 (0 mutes). Without a target it sets the volume where the music plays now (a Bluetooth speaker, a PC), or this device's when the music plays here or nothing plays. For 'louder' or 'quieter', music_status gives the current level.",
		"parameters": map[string]any{"type": "OBJECT", "required": []string{"level"}, "properties": map[string]any{
			"level":  map[string]any{"type": "INTEGER", "description": "Volume 0-100."},
			"target": map[string]any{"type": "STRING", "description": "'here' for this device, or a speaker's name; omit for where the music plays."}}}}
}

// volumeTarget is the speaker a volume call from edge from is for; nil
// means from itself (the board sets its own volume).
func (m *Music) volumeTarget(from *edge, target string) (*edge, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var to *edge
	if strings.TrimSpace(target) == "" {
		if m.cur != nil && m.state != "idle" {
			to = m.edgeLocked(m.output)
		}
	} else if to = m.matchPlayerLocked(from, target); to == nil {
		return nil, fmt.Errorf("no speaker by that name; the speakers are: %s",
			strings.Join(m.playerNamesLocked(), ", "))
	}
	m.h.mu.Lock()
	board := m.h.board
	m.h.mu.Unlock()
	if to == nil || to == from || to == board {
		return nil, nil
	}
	return to, nil
}

// volumeTool sets a hub speaker's volume.
func (m *Music) volumeTool(to *edge, level int) json.RawMessage {
	level = max(0, min(100, level))
	m.log.Info("Speaker volume", "player", to.id, "volume", level)
	m.sendTo(to, map[string]any{"type": "music_volume", "volume": level})
	return mustJSON(map[string]any{"status": "success", "speaker": to.name, "volume": level})
}

// toolCall runs one of the music tools for a voice session on edge from.
func (m *Music) toolCall(from *edge, name string, args json.RawMessage) json.RawMessage {
	var a struct {
		Query  string `json:"query"`
		When   string `json:"when"`
		Action string `json:"action"`
		Target string `json:"target"`
	}
	json.Unmarshal(args, &a)
	ctx, cancel := context.WithTimeout(context.Background(), musicLookupTimeout)
	defer cancel()
	switch name {
	case "play":
		if strings.TrimSpace(a.Query) == "" {
			return toolError("query is required")
		}
		var t Track
		var err error
		if a.When == "next" {
			t, err = m.enqueue(ctx, "", a.Query, true)
		} else {
			t, err = m.play(ctx, from, "", a.Query, false)
		}
		if err != nil {
			if errors.Is(err, ErrTrackNotFound) {
				return mustJSON(map[string]any{"status": "not_found", "message": "nothing found for that"})
			}
			return toolError("music lookup failed")
		}
		key := "playing"
		if a.When == "next" {
			key = "queued_next"
		}
		return mustJSON(map[string]any{"status": "success", key: t.Title + " by " + t.Artist})
	case "playback":
		switch a.Action {
		case "pause", "resume", "stop":
			m.control(a.Action)
		case "next":
			m.next(true)
		case "previous":
			m.previous()
		default:
			return toolError("action must be pause, resume, stop, next or previous")
		}
		return mustJSON(map[string]any{"status": "success"})
	case "music_output":
		if a.Target != "" {
			chosen, err := m.selectOutput(from, a.Target)
			if err == nil {
				res := map[string]any{"status": "success", "now_playing_on": chosen}
				m.mu.Lock()
				if m.cur == nil || m.state == "idle" {
					// Nothing moved: say so, or Gemini announces a transfer.
					delete(res, "now_playing_on")
					res["output"] = chosen
					res["message"] = "Nothing is playing, so nothing moved; the next song plays on " + chosen + "."
				}
				m.mu.Unlock()
				return mustJSON(res)
			}
		}
		m.mu.Lock()
		res := map[string]any{"speakers": m.playerNamesLocked(), "now_playing_on": "nothing"}
		if out := m.edgeLocked(m.output); out != nil {
			res["now_playing_on"] = out.name
		}
		m.mu.Unlock()
		res["status"] = "success"
		if a.Target != "" {
			res["status"] = "error"
			res["message"] = "no speaker by that name"
		}
		return mustJSON(res)
	case "music_status":
		return m.statusTool()
	}
	return toolError("unknown tool")
}

// statusTool answers music_status: what plays, where, and what is next.
func (m *Music) statusTool() json.RawMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	res := map[string]any{"status": "success", "state": m.state, "queue_length": len(m.queue)}
	if m.cur != nil && m.state != "idle" {
		res["now_playing"] = map[string]any{
			"title": m.cur.Title, "artist": m.cur.Artist,
			"position_s": m.posMs / 1000, "duration_s": m.durMs / 1000,
		}
		if out := m.edgeLocked(m.output); out != nil {
			res["on"] = out.name
			m.h.mu.Lock()
			if out != m.h.board && out.volume >= 0 {
				res["speaker_volume"] = out.volume
			}
			m.h.mu.Unlock()
		}
	}
	next := []string{}
	for i, t := range m.queue {
		if i == 5 {
			break
		}
		next = append(next, t.Title+" by "+t.Artist)
	}
	res["up_next"] = next
	return mustJSON(res)
}

// setVolume sets a hub speaker's volume (0-100) by its id or name: the
// player sets it and answers with volume_state. The board's own volume is
// the board's ("volume" on its control channel), not this.
func (m *Music) setVolume(target string, vol int) error {
	m.mu.Lock()
	to := m.matchPlayerLocked(nil, target)
	m.mu.Unlock()
	if to == nil {
		return fmt.Errorf("no speaker matches %q", target)
	}
	m.h.mu.Lock()
	board := to == m.h.board
	m.h.mu.Unlock()
	if board {
		return errors.New("the board's volume is set on the board")
	}
	m.log.Info("Speaker volume", "player", to.id, "volume", vol)
	m.sendTo(to, map[string]any{"type": "music_volume", "volume": max(0, min(100, vol))})
	return nil
}

// stepVolume moves a hub speaker's volume by delta (the board's volume keys
// aimed at a speaker). The new level is kept at once, so quick presses add
// up before the player answers with volume_state. Actions run concurrently:
// the level is sent under the lock (sendTo doesn't block), so the speaker
// gets them in order.
func (m *Music) stepVolume(from *edge, target string, delta int) error {
	m.mu.Lock()
	to := m.matchPlayerLocked(from, target)
	m.mu.Unlock()
	if to == nil {
		return fmt.Errorf("no speaker matches %q", target)
	}
	m.h.mu.Lock()
	if to == from || to == m.h.board {
		m.h.mu.Unlock()
		return errors.New("the board's volume is set on the board")
	}
	if to.volume < 0 {
		m.h.mu.Unlock()
		return fmt.Errorf("%s hasn't reported its volume", to.id)
	}
	to.volume = max(0, min(100, to.volume+delta))
	vol := to.volume
	m.sendTo(to, map[string]any{"type": "music_volume", "volume": vol})
	m.h.mu.Unlock()
	m.log.Info("Speaker volume step", "player", to.id, "delta", delta, "volume", vol)
	m.mu.Lock()
	m.broadcastLocked()
	m.mu.Unlock()
	return nil
}

func (m *Music) matchPlayerLocked(from *edge, target string) *edge {
	t := strings.ToLower(strings.TrimSpace(target))
	if t == "" {
		return nil
	}
	m.h.mu.Lock()
	defer m.h.mu.Unlock()
	if t == "here" || t == "local" || t == "board" || t == "this device" {
		if from != nil && from.roles.Player != nil {
			return from
		}
		if b := m.h.board; b != nil && b.roles.Player != nil {
			return b
		}
	}
	var players, others []*edge
	for _, e := range m.h.edges {
		if e.roles.Player == nil {
			continue
		}
		players = append(players, e)
		if from == nil || e.id != from.id {
			others = append(others, e)
		}
	}
	for _, e := range players {
		if strings.ToLower(e.id) == t || strings.ToLower(e.name) == t {
			return e
		}
	}
	for _, e := range players {
		if strings.Contains(strings.ToLower(e.name), t) {
			return e
		}
	}
	// One other speaker: any name picks it (as the board's tool does).
	if len(others) == 1 {
		return others[0]
	}
	return nil
}

func (m *Music) playerNamesLocked() []string {
	m.h.mu.Lock()
	defer m.h.mu.Unlock()
	var names []string
	for _, e := range m.h.edges {
		if e.roles.Player != nil {
			names = append(names, e.name)
		}
	}
	return names
}
