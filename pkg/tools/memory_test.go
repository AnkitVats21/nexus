package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func doMemory(t *testing.T, s *MemoryStore, p MemoryParams) string {
	t.Helper()
	out, err := s.Do(&p)
	if err != nil {
		t.Fatalf("%+v: %v", p, err)
	}
	return out
}

func TestMemoryRememberRecallForget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.jsonl")
	s := NewMemoryStore(path)

	doMemory(t, s, MemoryParams{Action: "remember", Subject: "Priya (the user's sister)", Kind: "person", Fact: "Birthday is on 4 March"})
	doMemory(t, s, MemoryParams{Action: "remember", Subject: "priya (the user's sister)", Fact: "Lives in Pune"})
	doMemory(t, s, MemoryParams{Action: "remember", Subject: "the user", Fact: "Likes lo-fi music while working"})
	if out := doMemory(t, s, MemoryParams{Action: "remember", Subject: "the user", Fact: "likes lo-fi music while working"}); !strings.HasPrefix(out, "Already known") {
		t.Fatalf("duplicate: %s", out)
	}

	out := doMemory(t, s, MemoryParams{Action: "recall", Query: "when is my sister's birthday"})
	if !strings.HasPrefix(out, "Priya (the user's sister) (person): Birthday is on 4 March; Lives in Pune") {
		t.Fatalf("recall:\n%s", out)
	}
	if out := doMemory(t, s, MemoryParams{Action: "recall", Query: "favourite cricket team"}); !strings.HasPrefix(out, "Nothing remembered matches") {
		t.Fatalf("recall nothing: %s", out)
	}
	if out := doMemory(t, s, MemoryParams{Action: "list"}); !strings.Contains(out, "Priya (the user's sister) (2), the user (1)") {
		t.Fatalf("list: %s", out)
	}

	doMemory(t, s, MemoryParams{Action: "forget", Subject: "Priya (the user's sister)", Fact: "pune"})
	if out := doMemory(t, s, MemoryParams{Action: "recall", Query: "sister"}); strings.Contains(out, "Pune") || !strings.Contains(out, "4 March") {
		t.Fatalf("after forgetting a fact: %s", out)
	}
	doMemory(t, s, MemoryParams{Action: "forget", Subject: "the user"})
	if sum := s.Summary(1000); sum != "- Priya (the user's sister): Birthday is on 4 March" {
		t.Fatalf("summary: %q", sum)
	}
	if _, err := s.Do(&MemoryParams{Action: "forget", Subject: "nobody"}); err == nil {
		t.Fatal("forgetting an unknown subject")
	}
	if _, err := s.Do(&MemoryParams{Action: "remember", Subject: "x"}); err == nil {
		t.Fatal("remember without a fact")
	}
}

// The file is server-memory's: its lines are read, relations are kept, and
// what is written back is a file it can read.
func TestMemoryFileFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.jsonl")
	old := `{"type":"entity","name":"Ankit","entityType":"person","observations":["Works on Nexus"]}
{"type":"relation","from":"Ankit","to":"Nexus","relationType":"builds"}
{"type":"entity","name":"Nexus","entityType":"project","observations":[]}
`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewMemoryStore(path)
	doMemory(t, s, MemoryParams{Action: "remember", Subject: "ankit", Fact: "Lives in Bengaluru"})
	data, _ := os.ReadFile(path)
	want := `{"type":"entity","name":"Ankit","entityType":"person","observations":["Works on Nexus","Lives in Bengaluru"]}
{"type":"entity","name":"Nexus","entityType":"project"}
{"type":"relation","from":"Ankit","to":"Nexus","relationType":"builds"}
`
	if string(data) != want {
		t.Fatalf("file:\n%s\nwant:\n%s", data, want)
	}
	doMemory(t, s, MemoryParams{Action: "forget", Subject: "Ankit"})
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "relation") {
		t.Fatalf("a relation of a forgotten subject stayed:\n%s", data)
	}
}

func TestMemorySummaryIsCut(t *testing.T) {
	s := NewMemoryStore(filepath.Join(t.TempDir(), "m.jsonl"))
	for _, name := range []string{"a", "b", "c", "d"} {
		doMemory(t, s, MemoryParams{Action: "remember", Subject: name, Fact: strings.Repeat(name, 30)})
	}
	sum := s.Summary(80)
	if !strings.HasSuffix(sum, "(and 2 more subjects: use the memory tool to recall them)") {
		t.Fatalf("summary:\n%s", sum)
	}
}
