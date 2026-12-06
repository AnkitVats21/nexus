package recap

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nexus/pkg/tools"
)

func TestTranscriptJoinsPieces(t *testing.T) {
	tr := NewTranscript("board", time.Now())
	tr.Add(User, "My sister")
	tr.Add(User, "'s birthday is on 4 March")
	tr.Add(Assistant, "Got it.")
	tr.AddTool("notes " + strings.Repeat("x", 300))
	tr.AddTool("result: ok")
	got := tr.Text()
	want := "user: My sister's birthday is on 4 March\nassistant: Got it.\n"
	if !strings.HasPrefix(got, want) || strings.Count(got, "tool: ") != 2 || !strings.Contains(got, "x...") {
		t.Fatalf("text:\n%s", got)
	}
	if w := tr.userWords(); w != 7 {
		t.Fatalf("words %d", w)
	}
}

func TestFinishRemembersAndKeepsRecap(t *testing.T) {
	dir := t.TempDir()
	mem := tools.NewMemoryStore(filepath.Join(dir, "memory.jsonl"))
	if _, err := mem.Do(&tools.MemoryParams{Action: "remember", Subject: "the user", Fact: "Lives in Pune"}); err != nil {
		t.Fatal(err)
	}
	var prompt string
	s := New(Config{Dir: filepath.Join(dir, "t"), Memory: mem, Summarise: func(_ context.Context, p string) (string, error) {
		prompt = p
		return "```json\n" + `{"recap":"The user planned a trip to Goa next month.",
			"remember":[{"subject":"Priya (the user's sister)","kind":"person","fact":"Birthday is on 4 March"},
			            {"subject":"the user","kind":"thing","fact":"Lives in Pune"}],
			"forget":[{"subject":"nobody"}]}` + "\n```", nil
	}})
	started := time.Now().Add(-3 * time.Hour)
	tr := NewTranscript("board-1", started)
	tr.Add(User, "my sister Priya's birthday is on 4 March, and we're going to Goa next month")
	tr.Add(Assistant, "Lovely!")
	s.Finish(tr)
	s.wait()

	if !strings.Contains(prompt, "user: my sister Priya") || !strings.Contains(prompt, "- the user: Lives in Pune") ||
		!strings.Contains(prompt, "shopping list") {
		t.Fatalf("prompt:\n%s", prompt)
	}
	if out, _ := mem.Do(&tools.MemoryParams{Action: "recall", Query: "sister birthday"}); !strings.Contains(out, "4 March") {
		t.Fatalf("memory: %s", out)
	}
	ctx := s.Context(3, 7*24*time.Hour)
	if !strings.Contains(ctx, "- about 3 hours ago: The user planned a trip to Goa next month.") {
		t.Fatalf("context: %q", ctx)
	}
	if s.Context(3, time.Hour) != "" {
		t.Fatal("an old recap in a one-hour window")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "t", "*-board-1.txt"))
	if len(files) != 1 {
		t.Fatalf("transcript files: %v", files)
	}
	if info, _ := os.Stat(files[0]); info.Mode().Perm() != 0o600 {
		t.Fatalf("transcript mode %v", info.Mode())
	}
}

func TestShortSessionNotSummarised(t *testing.T) {
	called := false
	s := New(Config{Dir: t.TempDir(), Summarise: func(context.Context, string) (string, error) {
		called = true
		return "{}", nil
	}})
	tr := NewTranscript("b", time.Now())
	tr.Add(User, "volume thirty")
	tr.AddTool("volume {\"level\":30}")
	s.Finish(tr)
	s.wait()
	if called {
		t.Fatal("a two-word session was summarised")
	}
}

func TestOldTranscriptsPruned(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.txt")
	os.WriteFile(old, []byte("x"), 0o600)
	past := time.Now().Add(-5 * 24 * time.Hour)
	os.Chtimes(old, past, past)
	s := New(Config{Dir: dir, KeepDays: 3})
	tr := NewTranscript("b", time.Now())
	tr.Add(User, "hello")
	s.Finish(tr)
	s.wait()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("an old transcript was kept")
	}
}

func TestGeminiRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/gemini-test:generateContent" || r.Header.Get("x-goog-api-key") != "k" || r.URL.RawQuery != "" {
			t.Errorf("request %s %s", r.URL, r.Header.Get("x-goog-api-key"))
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		json.Unmarshal(body, &req)
		if gc := req["generationConfig"].(map[string]any); gc["responseMimeType"] != "application/json" {
			t.Errorf("generationConfig %v", gc)
		}
		io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"{\"recap\":\"\"}"}]}}]}`)
	}))
	defer srv.Close()
	out, err := Gemini(srv.Client(), srv.URL+"/", "k", "models/gemini-test")(context.Background(), "p")
	if err != nil || out != `{"recap":""}` {
		t.Fatalf("%q %v", out, err)
	}
}
