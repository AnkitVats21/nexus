package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nexus/pkg/hub/toolset"
	"nexus/pkg/tools"
)

func TestLocalTracks(t *testing.T) {
	ctx := context.Background()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/search"):
			w.Write([]byte(`[{"videoId":"abc","title":"Song","author":"Band","lengthSeconds":200}]`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/videos/"):
			w.Write([]byte(`{"videoId":"abc","title":"Song","author":"Band","lengthSeconds":200,` +
				`"adaptiveFormats":[{"type":"audio/webm; codecs=\"opus\"","url":"http://stream.test/a","bitrate":128000}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	reg := tools.NewRegistry(nil, nil, nil, tools.NewMusicService(api.Client(), api.URL))

	src := LocalTracks(toolset.NewLocal(reg, nil))
	if src.Name() != "local" {
		t.Fatal(src.Name())
	}
	found, err := src.Search(ctx, "song", 5)
	if err != nil || len(found) != 1 || found[0].Title != "Song" {
		t.Fatalf("search: %v %v", err, found)
	}
	info, err := src.Lookup(ctx, "", "song", true, 0)
	if err != nil || info.ID != "abc" || info.URL != "http://stream.test/a" {
		t.Fatalf("lookup: %v %+v", err, info)
	}
	// Local first, then MCP: a transient local failure falls through.
	bad := tools.NewMusicService(nil, "")
	failing := LocalTracks(toolset.NewLocal(tools.NewRegistry(nil, nil, nil, bad), nil))
	chain := FallbackTracks{Primary: failing, Secondary: src}
	if info, err := chain.Lookup(ctx, "abc", "", true, 0); err != nil || info.URL == "" {
		t.Fatalf("fallback: %v %+v", err, info)
	}
}
