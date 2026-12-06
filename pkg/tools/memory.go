package tools

// memory: the assistant's long-term memory, facts about subjects (people,
// places, preferences) kept in one file. The file has the format of
// @modelcontextprotocol/server-memory (JSON lines of entities with
// observations, and relations), so it can move to that server later;
// relations are kept as they are but not used here. The tool's arguments are
// flat (Gemini Live refuses nested schemas) and its actions few: remember,
// recall, forget, list.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	memoryMaxBytes   = 256 << 10 // the file; past it, remember refuses
	memoryMaxFact    = 500       // characters in one fact
	memoryMaxResults = 5         // subjects a recall returns
)

// MemoryParams are the memory tool's arguments.
type MemoryParams struct {
	Action  string `json:"action" jsonschema:"remember: keep a fact about a subject. recall: find what is known (by words in query). forget: drop a fact, or a whole subject without fact. list: the subjects known."`
	Subject string `json:"subject,omitempty" jsonschema:"Who or what the fact is about, short and the same each time: 'the user', 'Priya (the user's sister)', 'the car'. For remember and forget."`
	Fact    string `json:"fact,omitempty" jsonschema:"One fact as a short sentence, for remember; for forget, words from the fact to drop."`
	Kind    string `json:"kind,omitempty" jsonschema:"For a new subject: person, place, thing, preference or event."`
	Query   string `json:"query,omitempty" jsonschema:"For recall: the words to look for, e.g. 'sister birthday'."`
}

// MemoryStore is the memory file. One store per file: it is read and
// written under one lock.
type MemoryStore struct {
	path string
	mu   sync.Mutex
}

// NewMemoryStore keeps the memory in path (created on the first fact).
func NewMemoryStore(path string) *MemoryStore {
	return &MemoryStore{path: path}
}

// A line of the file.
type memoryLine struct {
	Type         string   `json:"type"`
	Name         string   `json:"name,omitempty"`
	EntityType   string   `json:"entityType,omitempty"`
	Observations []string `json:"observations,omitempty"`
	From         string   `json:"from,omitempty"`
	To           string   `json:"to,omitempty"`
	RelationType string   `json:"relationType,omitempty"`
}

type memoryGraph struct {
	entities []*memoryLine
	other    []json.RawMessage // relations and anything else, kept as is
}

func (g *memoryGraph) find(name string) *memoryLine {
	for _, e := range g.entities {
		if strings.EqualFold(e.Name, name) {
			return e
		}
	}
	return nil
}

func (s *MemoryStore) load() (*memoryGraph, error) {
	g := &memoryGraph{}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return g, nil
	}
	if err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), memoryMaxBytes+1)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var l memoryLine
		if json.Unmarshal(line, &l) != nil {
			continue // not ours to fix: dropped on the next write
		}
		if l.Type == "entity" && l.Name != "" {
			g.entities = append(g.entities, &l)
		} else {
			g.other = append(g.other, append(json.RawMessage(nil), line...))
		}
	}
	return g, sc.Err()
}

// save writes the graph to a new file and moves it in place.
func (s *MemoryStore) save(g *memoryGraph) error {
	var buf bytes.Buffer
	for _, e := range g.entities {
		e.Type = "entity"
		line, _ := json.Marshal(e)
		buf.Write(line)
		buf.WriteByte('\n')
	}
	for _, o := range g.other {
		buf.Write(o)
		buf.WriteByte('\n')
	}
	if buf.Len() > memoryMaxBytes {
		return errors.New("the memory is full: forget something first")
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// Do runs one action and returns the answer for the voice model.
func (s *MemoryStore) Do(p *MemoryParams) (string, error) {
	if p == nil {
		return "", errors.New("action is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	g, err := s.load()
	if err != nil {
		return "", err
	}
	subject := strings.Join(strings.Fields(p.Subject), " ")
	fact := strings.Join(strings.Fields(p.Fact), " ")
	switch strings.ToLower(strings.TrimSpace(p.Action)) {
	case "remember":
		if subject == "" || fact == "" {
			return "", errors.New("remember needs subject and fact")
		}
		if len([]rune(fact)) > memoryMaxFact {
			return "", fmt.Errorf("the fact is too long: keep it under %d characters", memoryMaxFact)
		}
		e := g.find(subject)
		if e == nil {
			kind := strings.ToLower(strings.TrimSpace(p.Kind))
			if kind == "" {
				kind = "thing"
			}
			e = &memoryLine{Type: "entity", Name: subject, EntityType: kind}
			g.entities = append(g.entities, e)
		}
		for _, o := range e.Observations {
			if strings.EqualFold(o, fact) {
				return fmt.Sprintf("Already known about %s: %s", e.Name, fact), nil
			}
		}
		e.Observations = append(e.Observations, fact)
		if err := s.save(g); err != nil {
			return "", err
		}
		return fmt.Sprintf("Remembered about %s: %s", e.Name, fact), nil

	case "recall":
		query := p.Query
		if strings.TrimSpace(query) == "" {
			query = subject + " " + fact
		}
		return recall(g, query), nil

	case "forget":
		if subject == "" {
			return "", errors.New("forget needs the subject")
		}
		e := g.find(subject)
		if e == nil {
			return "", fmt.Errorf("nothing is known about %s", subject)
		}
		if fact == "" {
			g.entities = removeEntity(g.entities, e)
			g.other = dropRelations(g.other, e.Name)
			if err := s.save(g); err != nil {
				return "", err
			}
			return fmt.Sprintf("Forgot everything about %s.", e.Name), nil
		}
		var kept, gone []string
		for _, o := range e.Observations {
			if strings.Contains(strings.ToLower(o), strings.ToLower(fact)) {
				gone = append(gone, o)
			} else {
				kept = append(kept, o)
			}
		}
		if len(gone) == 0 {
			return "", fmt.Errorf("no fact about %s matches %q; known: %s", e.Name, fact, strings.Join(e.Observations, "; "))
		}
		e.Observations = kept
		if len(kept) == 0 {
			g.entities = removeEntity(g.entities, e)
			g.other = dropRelations(g.other, e.Name)
		}
		if err := s.save(g); err != nil {
			return "", err
		}
		return fmt.Sprintf("Forgot about %s: %s", e.Name, strings.Join(gone, "; ")), nil

	case "list":
		if len(g.entities) == 0 {
			return "Nothing is remembered yet.", nil
		}
		var names []string
		for _, e := range g.entities {
			names = append(names, fmt.Sprintf("%s (%d)", e.Name, len(e.Observations)))
		}
		return "Subjects remembered, with their number of facts: " + strings.Join(names, ", "), nil
	}
	return "", fmt.Errorf("unknown action %q: use remember, recall, forget or list", p.Action)
}

// Words too common to match on.
var memoryStopWords = map[string]bool{
	"the": true, "and": true, "for": true, "what": true, "who": true, "whose": true,
	"when": true, "where": true, "about": true, "does": true, "did": true, "is": true,
	"are": true, "was": true, "my": true, "me": true, "of": true, "a": true, "an": true,
	"to": true, "in": true, "on": true, "at": true, "user": true, "users": true, "user's": true,
}

func memoryWords(s string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r == '\'' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r > 127)
	}) {
		w = strings.TrimSuffix(strings.Trim(w, "'"), "'s")
		if len(w) >= 2 && !memoryStopWords[w] {
			out = append(out, w)
		}
	}
	return out
}

// recall returns the subjects that match the most query words.
func recall(g *memoryGraph, query string) string {
	words := memoryWords(query)
	if len(words) == 0 {
		return "Say what to look for (query)."
	}
	type hit struct {
		e     *memoryLine
		score int
	}
	var hits []hit
	for _, e := range g.entities {
		text := strings.ToLower(e.Name + " " + e.EntityType + " " + strings.Join(e.Observations, " "))
		score := 0
		for _, w := range words {
			if strings.Contains(text, w) {
				score++
			}
		}
		if score > 0 {
			hits = append(hits, hit{e, score})
		}
	}
	if len(hits) == 0 {
		return "Nothing remembered matches: " + strings.Join(words, ", ") + "."
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	var b strings.Builder
	for i, h := range hits {
		if i == memoryMaxResults {
			fmt.Fprintf(&b, "(%d more subjects match)\n", len(hits)-i)
			break
		}
		fmt.Fprintf(&b, "%s (%s): %s\n", h.e.Name, h.e.EntityType, strings.Join(h.e.Observations, "; "))
	}
	return strings.TrimSpace(b.String())
}

// Summary is what is remembered, one subject per line, cut to about max
// bytes: for the voice model's instructions.
func (s *MemoryStore) Summary(max int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	g, err := s.load()
	if err != nil || len(g.entities) == 0 {
		return ""
	}
	var b strings.Builder
	for i, e := range g.entities {
		line := fmt.Sprintf("- %s: %s\n", e.Name, strings.Join(e.Observations, "; "))
		if b.Len()+len(line) > max {
			fmt.Fprintf(&b, "(and %d more subjects: use the memory tool to recall them)\n", len(g.entities)-i)
			break
		}
		b.WriteString(line)
	}
	return strings.TrimSpace(b.String())
}

func removeEntity(list []*memoryLine, e *memoryLine) []*memoryLine {
	out := list[:0]
	for _, x := range list {
		if x != e {
			out = append(out, x)
		}
	}
	return out
}

func dropRelations(other []json.RawMessage, name string) []json.RawMessage {
	out := other[:0]
	for _, o := range other {
		var l memoryLine
		if json.Unmarshal(o, &l) == nil && l.Type == "relation" && (strings.EqualFold(l.From, name) || strings.EqualFold(l.To, name)) {
			continue
		}
		out = append(out, o)
	}
	return out
}

// Handler serves the memory tool.
func (s *MemoryStore) Handler() func(context.Context, *mcp.CallToolRequest, *MemoryParams) (*mcp.CallToolResult, any, error) {
	return func(_ context.Context, _ *mcp.CallToolRequest, p *MemoryParams) (*mcp.CallToolResult, any, error) {
		text, err := s.Do(p)
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	}
}

// MemoryDescription is the memory tool's description.
const MemoryDescription = "Your long-term memory of the user and their world, kept across conversations. " +
	"remember a fact when the user asks you to, or when you learn something lasting about them (names, birthdays, preferences, plans); " +
	"recall before answering a question that may depend on it; forget when they ask; list to see the subjects."
