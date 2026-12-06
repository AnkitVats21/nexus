// Package recap keeps what was said in each voice session and, after it,
// turns it into a short recap and changes to the long-term memory.
//
// The hub hands a finished session's Transcript to Store.Finish. The store
// writes it to a file (kept a few days), asks a text model (Gemini, not
// Live) for a recap and memory changes, applies the changes to the memory
// and keeps the recap. The next session's instructions get the recent
// recaps (Store.Context), so a conversation can pick up after Gemini's
// resumption handle has expired. Nothing here runs while the user talks.
package recap

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"nexus/pkg/tools"
)

const (
	maxTranscript  = 48 << 10 // bytes of one session's text; past it, lines are dropped
	maxToolText    = 200      // characters of a tool call's arguments or result
	keptRecaps     = 50       // recaps kept in the file
	minUserWords   = 4        // a session with fewer words from the user is not summarised
	summaryTimeout = 60 * time.Second
	memoryForModel = 8 << 10 // bytes of the memory shown to the summariser
)

// Roles of transcript lines.
const (
	User      = "user"
	Assistant = "assistant"
	Tool      = "tool"
)

// Line is one line of a transcript.
type Line struct {
	Role string
	Text string
}

// Transcript is one voice session's text. Not safe for concurrent use: the
// hub adds to it under its session lock.
type Transcript struct {
	Board   string
	Started time.Time
	Lines   []Line
	size    int
	full    bool
}

// NewTranscript starts a transcript for a board's session.
func NewTranscript(board string, now time.Time) *Transcript {
	return &Transcript{Board: board, Started: now}
}

// Add appends text. Transcription arrives in pieces: a piece of the same
// role as the last line is joined to it.
func (t *Transcript) Add(role, text string) {
	if t == nil || text == "" || t.full {
		return
	}
	if t.size+len(text) > maxTranscript {
		t.full = true
		t.Lines = append(t.Lines, Line{Role: Tool, Text: "(the rest of the conversation was not kept)"})
		return
	}
	t.size += len(text)
	if n := len(t.Lines); n > 0 && role != Tool && t.Lines[n-1].Role == role {
		t.Lines[n-1].Text += text
		return
	}
	t.Lines = append(t.Lines, Line{Role: role, Text: text})
}

// AddTool notes a tool call or its result, cut short.
func (t *Transcript) AddTool(text string) {
	if r := []rune(text); len(r) > maxToolText {
		text = string(r[:maxToolText]) + "..."
	}
	t.Add(Tool, text)
}

// userWords counts the user's words.
func (t *Transcript) userWords() int {
	n := 0
	for _, l := range t.Lines {
		if l.Role == User {
			n += len(strings.Fields(l.Text))
		}
	}
	return n
}

// Text is the transcript as lines of "role: text".
func (t *Transcript) Text() string {
	var b strings.Builder
	for _, l := range t.Lines {
		fmt.Fprintf(&b, "%s: %s\n", l.Role, strings.Join(strings.Fields(l.Text), " "))
	}
	return b.String()
}

// Summarise sends a prompt to a text model and returns its reply, which
// must be the JSON of Summary.
type Summarise func(ctx context.Context, prompt string) (string, error)

// Summary is what the summariser returns.
type Summary struct {
	Recap    string   `json:"recap"`
	Remember []Fact   `json:"remember"`
	Forget   []Forget `json:"forget"`
}

// Fact is a fact to remember.
type Fact struct {
	Subject string `json:"subject"`
	Kind    string `json:"kind"`
	Fact    string `json:"fact"`
}

// Forget is a fact (or, without Fact, a whole subject) to forget.
type Forget struct {
	Subject string `json:"subject"`
	Fact    string `json:"fact"`
}

// Recap is a kept recap.
type Recap struct {
	At    time.Time `json:"at"`
	Board string    `json:"board"`
	Text  string    `json:"text"`
}

// Config configures a Store.
type Config struct {
	Dir       string             // transcripts and recaps.jsonl
	KeepDays  int                // transcripts older than this are deleted (default 3)
	Memory    *tools.MemoryStore // where remembered facts go; nil: recaps only
	Summarise Summarise          // nil: transcripts are kept but not summarised
	Log       *slog.Logger
}

// Store keeps transcripts and recaps. Sessions are summarised one at a
// time, in the order they ended.
type Store struct {
	cfg   Config
	queue chan *Transcript
	mu    sync.Mutex // the recaps file
	now   func() time.Time
	wg    sync.WaitGroup
}

// New starts a store; its worker runs until the process ends.
func New(cfg Config) *Store {
	if cfg.KeepDays <= 0 {
		cfg.KeepDays = 3
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	s := &Store{cfg: cfg, queue: make(chan *Transcript, 16), now: time.Now}
	go s.work()
	return s
}

// Finish takes a finished session's transcript; the work happens later.
func (s *Store) Finish(t *Transcript) {
	if s == nil || t == nil || len(t.Lines) == 0 {
		return
	}
	s.wg.Add(1)
	select {
	case s.queue <- t:
	default:
		s.wg.Done()
		s.cfg.Log.Warn("Recaps: too many sessions waiting; one dropped", "board", t.Board)
	}
}

// wait is for tests: until the queued sessions are done.
func (s *Store) wait() { s.wg.Wait() }

func (s *Store) work() {
	for t := range s.queue {
		s.handle(t)
		s.wg.Done()
	}
}

func (s *Store) handle(t *Transcript) {
	log := s.cfg.Log.With("board", t.Board)
	if err := s.writeTranscript(t); err != nil {
		log.Warn("Recaps: transcript not written", "err", err)
	}
	s.prune()
	if s.cfg.Summarise == nil {
		return
	}
	if w := t.userWords(); w < minUserWords {
		log.Info("Recaps: session too short to summarise", "words", w)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), summaryTimeout)
	defer cancel()
	t0 := time.Now()
	out, err := s.cfg.Summarise(ctx, s.prompt(t))
	if err != nil {
		log.Warn("Recaps: summary failed", "err", err)
		return
	}
	var sum Summary
	if err := json.Unmarshal([]byte(stripFence(out)), &sum); err != nil {
		log.Warn("Recaps: summary unreadable", "err", err, "bytes", len(out))
		return
	}
	applied := s.applyMemory(log, sum)
	if text := strings.TrimSpace(sum.Recap); text != "" {
		if err := s.addRecap(Recap{At: t.Started, Board: t.Board, Text: text}); err != nil {
			log.Warn("Recaps: recap not kept", "err", err)
		}
	}
	log.Info("Recaps: session summarised", "ms", time.Since(t0).Milliseconds(),
		"recap", sum.Recap != "", "memory_changes", applied)
}

func (s *Store) applyMemory(log *slog.Logger, sum Summary) int {
	if s.cfg.Memory == nil {
		return 0
	}
	n := 0
	for _, f := range sum.Forget {
		if strings.TrimSpace(f.Subject) == "" {
			continue
		}
		out, err := s.cfg.Memory.Do(&tools.MemoryParams{Action: "forget", Subject: f.Subject, Fact: f.Fact})
		if err != nil {
			log.Info("Recaps: forget skipped", "subject", f.Subject, "err", err)
			continue
		}
		log.Info("Recaps: " + out)
		n++
	}
	for _, f := range sum.Remember {
		if strings.TrimSpace(f.Subject) == "" || strings.TrimSpace(f.Fact) == "" {
			continue
		}
		out, err := s.cfg.Memory.Do(&tools.MemoryParams{Action: "remember", Subject: f.Subject, Kind: f.Kind, Fact: f.Fact})
		if err != nil {
			log.Info("Recaps: remember skipped", "subject", f.Subject, "err", err)
			continue
		}
		if !strings.HasPrefix(out, "Already known") {
			log.Info("Recaps: " + out)
			n++
		}
	}
	return n
}

const promptRules = `You look after the long-term memory of a voice assistant on a speaker in the user's home.
Below is the transcript of a conversation that just ended (speech-to-text, so words and names can be misheard), and what the assistant already remembers.

Return JSON with:
- "recap": one to three short sentences about what the conversation was about that would help in a later conversation (plans, questions still open, what the user was working on or worried about). Write about "the user" in the third person, past tense. Leave out routine actions (music, volume, timers, alarms, list items) even when the conversation had other parts. Empty string when there is nothing else worth recalling.
- "remember": lasting facts about the user and their world that the user stated clearly: people and their relations, birthdays, preferences, routines, plans with a date, home and devices. Each fact one short sentence. Subject: who or what it is about, short and the same each time ("the user", "Priya (the user's sister)"); reuse the subject names already in the memory. Kind: person, place, thing, preference or event.
- "forget": facts the user said are no longer true, or asked to forget (subject, and words from the fact; no fact to forget the whole subject).

Do not remember:
- what was already done with a tool: list or note items (a shopping list), reminders, alarms, timers, songs played or volume;
- what the assistant said, looked up or guessed, or what only mattered in this conversation;
- anything already in the memory (same meaning counts), or anything that may have been misheard (an unclear name: leave it out);
- passwords, card or account numbers, or health details the user did not ask to be remembered.
When in doubt, leave it out: empty lists are fine.`

func (s *Store) prompt(t *Transcript) string {
	var b strings.Builder
	b.WriteString(promptRules)
	fmt.Fprintf(&b, "\n\nThe conversation started %s.\n\n", t.Started.UTC().Format("Monday 2 January 2006, 15:04 UTC"))
	if s.cfg.Memory != nil {
		if mem := s.cfg.Memory.Summary(memoryForModel); mem != "" {
			b.WriteString("What is remembered already:\n" + mem + "\n\n")
		} else {
			b.WriteString("Nothing is remembered yet.\n\n")
		}
	}
	b.WriteString("Transcript (tool lines are the assistant's tool calls and their results):\n")
	b.WriteString(t.Text())
	return b.String()
}

var fence = regexp.MustCompile("(?s)^\\s*```(?:json)?\\s*(.*?)\\s*```\\s*$")

func stripFence(s string) string {
	if m := fence.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return s
}

// ── Files ───────────────────────────────────────────────────────────────────

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func (s *Store) writeTranscript(t *Transcript) error {
	if err := os.MkdirAll(s.cfg.Dir, 0o700); err != nil {
		return err
	}
	name := t.Started.UTC().Format("2006-01-02T15-04-05Z") + "-" + unsafeName.ReplaceAllString(t.Board, "_") + ".txt"
	return os.WriteFile(filepath.Join(s.cfg.Dir, name), []byte(t.Text()), 0o600)
}

// prune deletes transcripts older than KeepDays.
func (s *Store) prune() {
	entries, err := os.ReadDir(s.cfg.Dir)
	if err != nil {
		return
	}
	cut := s.now().Add(-time.Duration(s.cfg.KeepDays) * 24 * time.Hour)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cut) {
			_ = os.Remove(filepath.Join(s.cfg.Dir, e.Name()))
		}
	}
}

func (s *Store) recapsPath() string { return filepath.Join(s.cfg.Dir, "recaps.jsonl") }

func (s *Store) readRecapsLocked() ([]Recap, error) {
	f, err := os.Open(s.recapsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Recap
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var r Recap
		if json.Unmarshal(sc.Bytes(), &r) == nil && r.Text != "" {
			out = append(out, r)
		}
	}
	return out, sc.Err()
}

func (s *Store) addRecap(r Recap) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err := s.readRecapsLocked()
	if err != nil {
		return err
	}
	list = append(list, r)
	if len(list) > keptRecaps {
		list = list[len(list)-keptRecaps:]
	}
	var b strings.Builder
	for _, x := range list {
		line, _ := json.Marshal(x)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.MkdirAll(s.cfg.Dir, 0o700); err != nil {
		return err
	}
	tmp := s.recapsPath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.recapsPath())
}

// Context is the recent recaps for the voice model's instructions: at most
// n, from the last `within`, oldest first. Empty when there are none.
func (s *Store) Context(n int, within time.Duration) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	list, err := s.readRecapsLocked()
	s.mu.Unlock()
	if err != nil {
		return ""
	}
	now := s.now()
	var recent []Recap
	for _, r := range list {
		if now.Sub(r.At) <= within {
			recent = append(recent, r)
		}
	}
	if len(recent) > n {
		recent = recent[len(recent)-n:]
	}
	if len(recent) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Recent conversations with the user (oldest first), for context; bring them up only when it helps:")
	for _, r := range recent {
		fmt.Fprintf(&b, "\n- %s: %s", ago(now.Sub(r.At)), r.Text)
	}
	return b.String()
}

// ago says how long ago, without a time zone.
func ago(d time.Duration) string {
	switch {
	case d < time.Hour:
		return "less than an hour ago"
	case d < 2*time.Hour:
		return "about an hour ago"
	case d < 24*time.Hour:
		return fmt.Sprintf("about %d hours ago", int(d.Hours()))
	case d < 48*time.Hour:
		return "yesterday or so"
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}
