// nexus-hub: the waveshare board's hub on the LAN (see pkg/hub).
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"nexus/pkg/hub"
	"nexus/pkg/hub/cache"
	"nexus/pkg/hub/directory"
	"nexus/pkg/hub/recap"
	"nexus/pkg/hub/toolset"
	"nexus/pkg/tools"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/grandcat/zeroconf"
)

const version = "0.1.0"

func main() {
	home, _ := os.UserHomeDir()
	listen := flag.String("listen", ":8380", "address to listen on")
	tokenFile := flag.String("token-file", filepath.Join(home, ".config", "nexus", "hub_tokens"),
		"board tokens, one per line (the board's hub token must be one of them)")
	agentTokenFile := flag.String("agent-token-file", filepath.Join(home, ".config", "nexus", "agent_tokens"),
		"agent tokens, one per line (missing: agents refused)")
	webDir := flag.String("web", "", "dashboard build to serve (nexus-dashboard: npm run build -- --mode device, then dist/)")
	mdns := flag.Bool("mdns", true, "advertise _nexus-hub._tcp so boards find the hub")
	mdnsIface := flag.String("mdns-iface", "", "interfaces to advertise on, comma-separated (default: the LAN ones)")
	geminiKeyFile := flag.String("gemini-key-file", filepath.Join(home, ".config", "nexus", "gemini_key"),
		"Gemini API key for voice sessions (missing: no voice through the hub; boards stay direct)")
	uplink := flag.String("uplink", "auto", "voice uplink format: auto|pcm|opus (default auto)")
	mcpURL := flag.String("mcp-url", os.Getenv("NEXUS_MCP_URL"), "MCP server for voice tools (default $NEXUS_MCP_URL; empty = none)")
	mcpTokenFile := flag.String("mcp-token-file", filepath.Join(home, ".config", "nexus", "mcp_token"), "MCP bearer token")
	mcpMaxTools := flag.Int("mcp-max-tools", toolset.DefaultMaxTools, "most MCP tools offered to Gemini")
	localTools := flag.Bool("local-tools", true,
		"run nexus-mcp's tools (news, weather, web search, music lookups) in this process; the MCP server serves only the tools not run here")
	memoryFile := flag.String("memory-file", "",
		"long-term memory for the memory voice tool, in hub mode instead of the board's own (e.g. /var/lib/nexus-hub/memory.jsonl; empty = the board's)")
	transcriptDir := flag.String("transcript-dir", "",
		"keep each voice session's transcript here and, after it, a recap and memory changes (e.g. /var/lib/nexus-hub/transcripts; empty = off)")
	transcriptDays := flag.Int("transcript-days", 3, "days transcripts are kept (recaps and memory stay)")
	recapModel := flag.String("recap-model", recap.DefaultModel, "Gemini text model that summarises a finished session")
	musicAPI := flag.String("music-api", os.Getenv("NEXUS_MCP_MUSIC_API"),
		"Invidious-compatible API for the local music tools (default $NEXUS_MCP_MUSIC_API, else --invidious-url; none: music lookups go to MCP)")
	music := flag.Bool("music", true, "run the music (queue, lookups, outputs) for the edges")
	invidiousURL := flag.String("invidious-url", os.Getenv("NEXUS_INVIDIOUS_URL"),
		"Invidious-compatible API (invidious-daemon) for music lookups, after MCP (default $NEXUS_INVIDIOUS_URL)")
	cacheDir := flag.String("cache-dir", filepath.Join(home, ".cache", "nexus-hub", "music"), "songs kept for the players")
	cacheMB := flag.Int("cache-max-mb", 2048, "music cache size (0 = no cache)")
	relayListen := flag.String("relay-listen", "", "offer the relay edges' home connections as a SOCKS5 proxy here, for YouTube lookups (e.g. 127.0.0.1:1081; keep it on localhost; empty = none)")
	btAPI := flag.String("bluetooth-api", "", "Orbit's Bluetooth API to offer the dashboard at /hub/bluetooth (e.g. http://127.0.0.1:8390; empty = none)")
	serveDir := flag.Bool("directory", false,
		"serve the directory of home hubs at "+directory.Path+" (public server; it shows each viewer the hubs on their own network)")
	directoryAll := flag.Bool("directory-all", false, "the directory also lists the hubs on other networks (put a login in front of it)")
	announceURL := flag.String("announce-url", "", "a directory to announce this hub to every minute (e.g. https://hub.wiztex.in; empty = none)")
	announceTokenFile := flag.String("announce-token-file", filepath.Join(home, ".config", "nexus", "announce_token"),
		"a hub token of the directory's hub")
	announceLAN := flag.String("announce-lan-url", "", "this hub's LAN address to announce (default: http://<first LAN IPv4>:<port>/)")
	hubName := flag.String("name", "", "this hub's name in the directory (default: the host name)")
	groupedTools := flag.Bool("grouped-tools", false, "offer Gemini grouped music/device/schedule tools in hub mode instead of the separate ones (fewer tools)")
	debug := flag.Bool("debug", false, "debug logging")
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	*uplink = strings.ToLower(strings.TrimSpace(*uplink))
	switch *uplink {
	case "auto", "pcm", "opus":
	default:
		log.Error("Invalid --uplink value", "uplink", *uplink)
		fmt.Fprintf(os.Stderr, "invalid --uplink %q: must be auto, pcm, or opus\n", *uplink)
		os.Exit(1)
	}

	tokens, err := readTokens(*tokenFile)
	if err != nil {
		log.Error("No board tokens", "file", *tokenFile, "err", err)
		fmt.Fprintf(os.Stderr, "Create it with one random token per line (chmod 600), and give the board the same token (POST /api/hub {\"token\": ...}).\n")
		os.Exit(1)
	}
	agentTokens, err := readTokens(*agentTokenFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Info("no agent tokens; agents refused", "file", *agentTokenFile)
		} else {
			log.Warn("no agent tokens; agents refused", "file", *agentTokenFile, "err", err)
		}
		agentTokens = nil
	}
	if *webDir != "" {
		if st, err := os.Stat(filepath.Join(*webDir, "index.html")); err != nil || st.IsDir() {
			log.Error("No index.html in the dashboard folder", "web", *webDir)
			os.Exit(1)
		}
	}

	geminiKey := readSecret(*geminiKeyFile)
	if geminiKey == "" {
		log.Warn("No Gemini key: voice sessions stay on the board", "file", *geminiKeyFile)
	}
	var remote *toolset.MCPClient
	if *mcpURL != "" {
		remote = toolset.NewMCPClient(*mcpURL, readSecret(*mcpTokenFile), *mcpMaxTools, log)
		remote.SetTokenFile(*mcpTokenFile)
		remote.Start(context.Background())
	}
	var local *toolset.Local
	var memory *tools.MemoryStore
	if *localTools {
		// The Gemini key is read from its file at call time, like the
		// voice sessions' key. A tool whose config is missing is not run
		// here, so the remote server (if any) still serves it.
		musicURL := *musicAPI
		if musicURL == "" {
			musicURL = *invidiousURL
		}
		if *memoryFile != "" {
			memory = tools.NewMemoryStore(*memoryFile)
		}
		reg := tools.NewDefaultRegistry(tools.Config{GeminiKeyFile: *geminiKeyFile, MusicURL: musicURL, Memory: memory})
		local = toolset.NewLocal(reg, log, localSkip(geminiKey != "", musicURL != "")...)
		log.Info("Local tools", "names", toolset.JoinNames(local.Names()))
	}
	var recaps *recap.Store
	if *transcriptDir != "" {
		var sum recap.Summarise
		if geminiKey != "" {
			sum = recap.Gemini(&http.Client{Timeout: 60 * time.Second}, "", geminiKey, *recapModel)
		}
		recaps = recap.New(recap.Config{Dir: *transcriptDir, KeepDays: *transcriptDays, Memory: memory,
			Summarise: sum, Log: log.With("component", "recap")})
		log.Info("Transcripts and recaps", "dir", *transcriptDir, "days", *transcriptDays, "model", *recapModel,
			"memory", memory != nil)
	}
	var mcp toolset.Tools
	switch {
	case local != nil && remote != nil:
		mcp = toolset.Set{Local: local, Remote: remote, MaxTools: *mcpMaxTools}
	case local != nil:
		mcp = toolset.Set{Local: local, MaxTools: *mcpMaxTools}
	case remote != nil:
		mcp = remote
	}
	if remote != nil {
		// List the tools now, so the first session's setup doesn't wait for it.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			log.Info("Remote tools", "names", toolset.JoinNames(toolset.RemoteOnlyNames(ctx, local, remote)))
		}()
	}

	var tracks hub.TrackSource
	if *music {
		// Local lookups first, then the MCP server, then Invidious directly.
		var chain []hub.TrackSource
		if local != nil && local.Has("music_track") && local.Has("music_search") {
			chain = append(chain, hub.LocalTracks(local))
		}
		if remote != nil {
			chain = append(chain, hub.MCPTracks{C: remote})
		}
		if *invidiousURL != "" {
			chain = append(chain, hub.NewInvidiousTracks(*invidiousURL))
		}
		for i := len(chain) - 1; i >= 0; i-- {
			if tracks == nil {
				tracks = chain[i]
			} else {
				tracks = hub.FallbackTracks{Primary: chain[i], Secondary: tracks}
			}
		}
	}
	var musicCache *cache.Store
	if tracks != nil && *cacheMB > 0 {
		if musicCache, err = cache.New(*cacheDir, int64(*cacheMB)<<20, log); err != nil {
			log.Warn("No music cache", "dir", *cacheDir, "err", err)
			musicCache = nil
		}
	}
	var bt *url.URL
	if *btAPI != "" {
		if bt, err = url.Parse(*btAPI); err != nil || bt.Host == "" {
			log.Error("Bad --bluetooth-api", "url", *btAPI)
			os.Exit(1)
		}
	}
	h := hub.New(hub.Config{Version: version, Tokens: tokens, AgentTokens: agentTokens, WebDir: *webDir, Log: log,
		GeminiKey: geminiKey, Uplink: *uplink, MCP: mcp, Tracks: tracks, Cache: musicCache, Memory: memory, BluetoothAPI: bt,
		Directory: *serveDir, DirectoryAll: *directoryAll, GroupedTools: *groupedTools, Recaps: recaps})
	srv := &http.Server{Addr: *listen, Handler: h.Handler(), ReadHeaderTimeout: 10 * time.Second}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Error("Listen failed", "addr", *listen, "err", err)
		os.Exit(1)
	}
	port := ln.Addr().(*net.TCPAddr).Port

	if *mdns {
		host, _ := os.Hostname()
		ifaces := lanInterfaces(*mdnsIface)
		names := make([]string, len(ifaces))
		for i, ifc := range ifaces {
			names[i] = ifc.Name
		}
		// An empty list would mean every interface to zeroconf.
		var zc *zeroconf.Server
		err := errors.New("no LAN interface")
		if len(ifaces) > 0 {
			zc, err = zeroconf.Register("nexus-hub-"+host, "_nexus-hub._tcp", "local.", port,
				[]string{"path=" + hub.BoardPath, "ver=" + version}, ifaces)
		}
		if err != nil {
			log.Warn("mDNS advertising failed; boards need hub_url", "err", err)
		} else {
			log.Info("mDNS: advertising _nexus-hub._tcp", "interfaces", strings.Join(names, ","))
			defer zc.Shutdown()
		}
	}

	if *relayListen != "" {
		rln, err := net.Listen("tcp", *relayListen)
		if err != nil {
			log.Error("Relay listen failed", "addr", *relayListen, "err", err)
			os.Exit(1)
		}
		log.Info("Relay: SOCKS5 for YouTube lookups", "addr", rln.Addr().String())
		go h.ServeRelay(rln)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *announceURL != "" {
		if u, err := url.Parse(*announceURL); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			log.Error("Bad --announce-url", "url", *announceURL)
			os.Exit(1)
		}
		if readSecret(*announceTokenFile) == "" {
			log.Error("No announce token", "file", *announceTokenFile)
			os.Exit(1)
		}
		name := *hubName
		if name == "" {
			name, _ = os.Hostname()
		}
		a := &directory.Announcer{
			URL:     *announceURL,
			Token:   func() string { return readSecret(*announceTokenFile) },
			Name:    name,
			Version: version,
			Log:     log,
			LANURL: func() string {
				if *announceLAN != "" {
					return *announceLAN
				}
				if ip := lanIPv4(*mdnsIface); ip != nil {
					return fmt.Sprintf("http://%s/", net.JoinHostPort(ip.String(), fmt.Sprint(port)))
				}
				return ""
			},
		}
		go a.Run(ctx)
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()

	log.Info("nexus-hub listening", "version", version, "port", port, "web", *webDir, "tokens", len(tokens),
		"voice", geminiKey != "", "tools", mcp != nil, "music", trackSourceName(tracks))
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("Server failed", "err", err)
		os.Exit(1)
	}
}

// localSkip names the local tools that can't run for lack of config.
func localSkip(haveGeminiKey, haveMusicAPI bool) []string {
	var skip []string
	if !haveGeminiKey {
		skip = append(skip, "web_search")
	}
	if !haveMusicAPI {
		skip = append(skip, "music_search", "music_track")
	}
	return skip
}

// readSecret returns the first line of a file, "" if it can't be read.
func readSecret(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(data), "\n")
	return strings.TrimSpace(line)
}

// readTokens reads one token per line; blank lines and # comments are skipped.
func readTokens(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var tokens []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			tokens = append(tokens, line)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, errors.New("no tokens in the file")
	}
	return tokens, nil
}

// lanInterfaces is where the hub is advertised: the named interfaces, or
// else every interface that is up, does multicast and has a private IPv4
// address, without container, VPN and VM bridges (their addresses are of no
// use to a board, and the board takes the first address it sees).
func lanInterfaces(named string) []net.Interface {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.Interface
	for _, ifc := range all {
		if named != "" {
			for _, n := range strings.Split(named, ",") {
				if strings.TrimSpace(n) == ifc.Name {
					out = append(out, ifc)
				}
			}
			continue
		}
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagMulticast == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		skip := false
		for _, p := range []string{"docker", "br-", "veth", "virbr", "podman", "tailscale", "tun", "wg", "zt"} {
			if strings.HasPrefix(ifc.Name, p) {
				skip = true
			}
		}
		if skip {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && ipn.IP.IsPrivate() {
				out = append(out, ifc)
				break
			}
		}
	}
	return out
}

// lanIPv4 is the first private IPv4 address on the LAN interfaces.
func lanIPv4(named string) net.IP {
	for _, ifc := range lanInterfaces(named) {
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && ipn.IP.IsPrivate() {
				return ipn.IP.To4()
			}
		}
	}
	return nil
}

func trackSourceName(t hub.TrackSource) string {
	if t == nil {
		return "off"
	}
	return t.Name()
}
