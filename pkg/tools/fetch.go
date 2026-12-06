package tools

// fetch_page: reads a web page as plain text, for questions about a page
// the user names. It runs where the server runs (a cloud host), so it only
// connects to public addresses: every connection is checked after DNS,
// redirects included, so a public link can't lead it to localhost, the
// LAN or the cloud's metadata service.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/html"
)

const (
	fetchTimeout      = 15 * time.Second
	fetchMaxBytes     = 2 << 20
	fetchMaxRedirects = 5
	fetchDefaultChars = 4000
	fetchMaxChars     = 20000
)

// FetchParams are fetch_page's arguments.
type FetchParams struct {
	URL      string `json:"url" jsonschema:"The page's address, http or https"`
	MaxChars int    `json:"max_chars,omitempty" jsonschema:"Most characters to return (default 4000, at most 20000)"`
	Start    int    `json:"start,omitempty" jsonschema:"Character to start from, to read on where the last answer stopped"`
}

// FetchService reads pages for fetch_page.
type FetchService struct {
	client *http.Client
}

// NewFetchService makes the service. It ignores proxy settings: a proxy
// would make the address check meaningless.
func NewFetchService() *FetchService {
	return newFetchService(publicAddr)
}

func newFetchService(allow func(netip.Addr) bool) *FetchService {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("address %q: %w", address, err)
			}
			if !allow(ap.Addr()) {
				return errNotPublic
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
	}
	return &FetchService{client: &http.Client{
		Timeout:   fetchTimeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= fetchMaxRedirects {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to a %s address", req.URL.Scheme)
			}
			return nil
		},
	}}
}

var errNotPublic = errors.New("not a public internet address")

// Ranges that are neither private nor loopback by netip's tests but still
// aren't the public internet.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),   // reserved, broadcast
	netip.MustParsePrefix("64:ff9b::/96"),  // NAT64: may lead to any IPv4
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"), // 6to4: embeds an IPv4
}

func publicAddr(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsLoopback() || a.IsPrivate() || a.IsUnspecified() ||
		a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() || a.IsMulticast() {
		return false
	}
	for _, p := range notPublic {
		if p.Contains(a) {
			return false
		}
	}
	return true
}

// Handler serves fetch_page.
func (s *FetchService) Handler() func(context.Context, *mcp.CallToolRequest, *FetchParams) (*mcp.CallToolResult, any, error) {
	return func(ctx context.Context, _ *mcp.CallToolRequest, p *FetchParams) (*mcp.CallToolResult, any, error) {
		text, err := s.Fetch(ctx, p)
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "Fetch failed: " + err.Error()}}}, nil, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
	}
}

// Fetch reads the page and returns its text, cut to the asked window.
func (s *FetchService) Fetch(ctx context.Context, p *FetchParams) (string, error) {
	if p == nil || strings.TrimSpace(p.URL) == "" {
		return "", errors.New("url is required")
	}
	u, err := url.Parse(strings.TrimSpace(p.URL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("url must be an http or https address")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; nexus-fetch/1.0)")
	req.Header.Set("Accept", "text/html,text/plain;q=0.9,application/json;q=0.8,*/*;q=0.1")
	resp, err := s.client.Do(req)
	if err != nil {
		if errors.Is(err, errNotPublic) {
			return "", fmt.Errorf("%s is not on the public internet", u.Hostname())
		}
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("the site answered %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, fetchMaxBytes))
	if err != nil {
		return "", err
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var title, text string
	switch {
	case mediaType == "text/html" || mediaType == "application/xhtml+xml" || (mediaType == "" && looksHTML(body)):
		title, text = htmlText(string(body))
	case strings.HasPrefix(mediaType, "text/") || mediaType == "application/json" || strings.HasSuffix(mediaType, "+json") || mediaType == "":
		if !utf8.Valid(body) {
			return "", errors.New("the page is not text")
		}
		text = strings.TrimSpace(string(body))
	default:
		return "", fmt.Errorf("the page is %s, not text", mediaType)
	}
	return window(resp.Request.URL.String(), title, text, p.Start, p.MaxChars), nil
}

func looksHTML(b []byte) bool {
	head := strings.ToLower(string(b[:min(len(b), 512)]))
	return strings.Contains(head, "<html") || strings.Contains(head, "<!doctype html")
}

// window cuts text to [start, start+max) in characters and says where to
// read on.
func window(from, title, text string, start, max int) string {
	if max <= 0 {
		max = fetchDefaultChars
	}
	max = min(max, fetchMaxChars)
	runes := []rune(text)
	start = min(max0(start), len(runes))
	end := min(start+max, len(runes))
	var b strings.Builder
	b.WriteString("URL: " + from + "\n")
	if title != "" {
		b.WriteString("Title: " + title + "\n")
	}
	b.WriteString("\n")
	b.WriteString(string(runes[start:end]))
	if end < len(runes) {
		fmt.Fprintf(&b, "\n\n[%d more characters: call again with start=%d]", len(runes)-end, end)
	}
	return b.String()
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// Elements whose text is not the page's content.
var skipElements = map[string]bool{
	"script": true, "style": true, "noscript": true, "template": true, "svg": true,
	"nav": true, "header": true, "footer": true, "aside": true, "form": true,
	"iframe": true, "button": true, "select": true, "head": true,
}

// Elements that start a new line.
var blockElements = map[string]bool{
	"p": true, "div": true, "br": true, "li": true, "tr": true, "section": true,
	"article": true, "main": true, "h1": true, "h2": true, "h3": true, "h4": true,
	"h5": true, "h6": true, "pre": true, "blockquote": true, "table": true,
	"ul": true, "ol": true, "dd": true, "dt": true, "figcaption": true, "hr": true,
}

// htmlText returns the page's title and readable text, one block per line.
func htmlText(page string) (title, text string) {
	z := html.NewTokenizer(strings.NewReader(page))
	var b strings.Builder
	skip := 0
	inTitle := false
	newline := func() {
		s := b.String()
		if len(s) > 0 && !strings.HasSuffix(s, "\n") {
			b.WriteString("\n")
		}
	}
	for {
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			return strings.TrimSpace(title), tidy(b.String())
		case html.StartTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if tag == "title" && tt == html.StartTagToken {
				inTitle = true
			}
			if skipElements[tag] && tt == html.StartTagToken {
				skip++
			}
			if blockElements[tag] {
				newline()
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := string(name)
			if tag == "title" {
				inTitle = false
			}
			if skipElements[tag] && skip > 0 {
				skip--
			}
			if blockElements[tag] {
				newline()
			}
		case html.TextToken:
			t := string(z.Text())
			if inTitle {
				if title == "" {
					title = strings.Join(strings.Fields(t), " ")
				}
				continue
			}
			if skip > 0 {
				continue
			}
			if f := strings.Join(strings.Fields(t), " "); f != "" {
				s := b.String()
				if len(s) > 0 && !strings.HasSuffix(s, "\n") && !strings.HasSuffix(s, " ") {
					b.WriteString(" ")
				}
				b.WriteString(f)
			}
		}
	}
}

// tidy drops empty lines.
func tidy(s string) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}
