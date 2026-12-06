package cache

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestEvictsLeastRecentlyUsed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	song := make([]byte, 100<<10)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(song)
	}))
	t.Cleanup(cdn.Close)

	small, err := New(t.TempDir(), 250<<10, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"x1", "x2", "x3"} {
		small.Fetch(id, cdn.URL+"/"+id, 200)
		for !small.Has(id) {
			if ctx.Err() != nil {
				t.Fatalf("%s was never cached", id)
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		if id == "x2" {
			small.Has("x1") // used again: x2 is now the oldest
		}
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := os.Stat(small.path("x2")); err == nil {
		t.Error("x2 (least recently used) should have been evicted")
	}
	if !small.Has("x1") || !small.Has("x3") {
		t.Error("x1 and x3 should be kept")
	}
}

// Songs over twenty minutes, or of unknown length, are not cached; twenty
// minutes exactly is.
func TestMusicCacheSkipsLongSongs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	song := make([]byte, 64<<10)
	var hits atomic.Int32
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write(song)
	}))
	t.Cleanup(cdn.Close)
	c, _ := New(t.TempDir(), 10<<20, nil)
	c.Fetch("long", cdn.URL+"/long", 20*60+1)
	c.Fetch("unknown", cdn.URL+"/unknown", 0)
	c.Fetch("max", cdn.URL+"/max", 20*60)
	for !c.Has("max") {
		if ctx.Err() != nil {
			t.Fatal("a twenty-minute song was never cached")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if c.Has("long") || c.Has("unknown") || hits.Load() != 1 {
		t.Fatalf("long or unknown-length song fetched (%d downloads)", hits.Load())
	}
}
