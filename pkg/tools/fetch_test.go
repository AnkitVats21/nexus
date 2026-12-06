package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8":          true,
		"2606:4700::1111":  true,
		"127.0.0.1":        false,
		"10.1.2.3":         false,
		"192.168.1.5":      false,
		"172.16.0.1":       false,
		"169.254.169.254":  false, // cloud metadata
		"100.64.0.1":       false,
		"0.0.0.0":          false,
		"::1":              false,
		"fd00::1":          false,
		"fe80::1":          false,
		"::ffff:127.0.0.1": false,
		"64:ff9b::a00:1":   false,
	} {
		if got := publicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

const page = `<!doctype html><html><head><title> The  Page </title><style>p{color:red}</style>
<script>var secret = 1;</script></head><body><nav>Home | About</nav>
<h1>Heading</h1><p>First <b>bold</b> paragraph.</p><p>Second paragraph.</p>
<footer>Copyright</footer></body></html>`

func TestFetchReadsTextAndCutsIt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(page))
	}))
	defer srv.Close()
	s := newFetchService(func(netip.Addr) bool { return true })
	got, err := s.Fetch(context.Background(), &FetchParams{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Title: The Page") || !strings.Contains(got, "Heading\nFirst bold paragraph.\nSecond paragraph.") {
		t.Fatalf("text:\n%s", got)
	}
	for _, unwanted := range []string{"secret", "color", "Home | About", "Copyright"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("%q in the text:\n%s", unwanted, got)
		}
	}
	got, _ = s.Fetch(context.Background(), &FetchParams{URL: srv.URL, MaxChars: 7})
	if !strings.HasSuffix(got, "\n\nHeading\n\n[40 more characters: call again with start=7]") {
		t.Fatalf("cut:\n%q", got)
	}
	got, _ = s.Fetch(context.Background(), &FetchParams{URL: srv.URL, Start: 8, MaxChars: 5})
	if !strings.Contains(got, "\n\nFirst\n\n") {
		t.Fatalf("read on:\n%q", got)
	}
}

func TestFetchRefusesPrivateAddresses(t *testing.T) {
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("internal secret"))
	}))
	defer inner.Close()
	s := NewFetchService()
	if _, err := s.Fetch(context.Background(), &FetchParams{URL: inner.URL}); err == nil || !strings.Contains(err.Error(), "not on the public internet") {
		t.Fatalf("direct: %v", err)
	}

	// A redirect from an allowed address to a refused one is refused too:
	// the check runs on every connection.
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inner.URL, http.StatusFound)
	}))
	defer redirect.Close()
	redirectAddr := netip.MustParseAddrPort(strings.TrimPrefix(redirect.URL, "http://")).Addr()
	first := true
	s = newFetchService(func(a netip.Addr) bool {
		ok := first && a == redirectAddr
		first = false
		return ok
	})
	if _, err := s.Fetch(context.Background(), &FetchParams{URL: redirect.URL}); err == nil || !strings.Contains(err.Error(), "not on the public internet") {
		t.Fatalf("redirect: %v", err)
	}
	if _, err := s.Fetch(context.Background(), &FetchParams{URL: "file:///etc/passwd"}); err == nil {
		t.Fatal("file URL accepted")
	}
}
