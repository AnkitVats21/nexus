// nexus-pet connects a coding agent (Claude Code first) to the Nexus board
// through nexus-hub: the agent gets the hub's room tools over MCP, and its
// hooks can make the board speak. Design: "Pluto — design" (Obsidian,
// Nexus/), section 5.
//
//	nexus-pet mcp                       MCP server over stdio (started by Claude Code)
//	nexus-pet notify [--level L] TEXT   say TEXT on the board (for hooks)
//	nexus-pet status [--state S] [LINE] tell the hub what the agent is doing (for hooks)
//	nexus-pet listen                    print each message from the user (a session watches it)
//
// Other agents (Codex, agy): docs/pluto-agents.md.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	switch cmd {
	case "mcp":
		os.Exit(runMCP(args))
	case "notify":
		os.Exit(runNotify(args))
	case "status":
		os.Exit(runStatus(args))
	case "listen":
		os.Exit(runListen(args))
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "nexus-pet: unknown command %q\n", cmd)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `usage:
  nexus-pet mcp [--hub ws://host:8380/hub/edge] [--id agent-claude] [--name Claude]
                [--app claude-code] [--deliver listen|tmux]
                [--board http://<board>] [--serve :8790|off]
  nexus-pet notify [--id ID] [--level info|done|needs_answer|failed|urgent] TEXT
  nexus-pet status [--id ID] [--state idle|working|waiting|done|failed] [LINE]
  nexus-pet listen [--id ID]    print one line per message from the user (watch it)
`)
}

const defaultID = "agent-claude"

func runMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	home, _ := os.UserHomeDir()
	hub := fs.String("hub", os.Getenv("NEXUS_PET_HUB"), "hub edge URL (default: find the hub over mDNS)")
	id := fs.String("id", envOr("NEXUS_PET_ID", defaultID), "agent id; a second session with the same id replaces the first")
	name := fs.String("name", envOr("NEXUS_PET_NAME", "Claude"), "the name the board and Gemini use")
	app := fs.String("app", envOr("NEXUS_PET_APP", "claude-code"), "the agent app (claude-code, codex, agy, ...)")
	deliver := fs.String("deliver", envOr("NEXUS_PET_DELIVER", "listen"),
		"how the user's voice messages reach the agent: listen (a watched `nexus-pet listen`) or tmux (typed into the agent's pane when no listener takes them)")
	tokenFile := fs.String("token-file", filepath.Join(home, ".config", "nexus-pet", "token"), "the hub's agent token")
	board := fs.String("board", os.Getenv("NEXUS_PET_BOARD"), "the board's HTTP API, used when there is no hub (default: find it over mDNS)")
	serve := fs.String("serve", envOr("NEXUS_PET_SERVE", ":8790"), "address of the agent MCP for the board's own Gemini (no hub); \"off\" to not serve it")
	debug := fs.Bool("debug", false, "debug logging")
	_ = fs.Parse(args)

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	// stdout is the MCP stream: logs go to stderr, which Claude Code keeps.
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	token, err := os.ReadFile(*tokenFile)
	if err != nil {
		log.Error("No agent token", "file", *tokenFile, "err", err)
		return 1
	}
	if *deliver != "listen" && *deliver != "tmux" {
		log.Error("Unknown --deliver", "value", *deliver)
		return 2
	}
	interrupt := "none"
	pane, paneErr := findPane()
	if paneErr == nil {
		interrupt = "tmux"
	}
	if *deliver == "tmux" && paneErr != nil {
		log.Warn("Voice messages can't be typed into the agent", "err", paneErr)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	link := newHubLink(linkConfig{
		HubURL: *hub, ID: *id, Name: *name, App: *app, Interrupt: interrupt,
		Token: strings.TrimSpace(string(token)), Version: version,
	}, log)
	link.direct = newDirectRoom(*board, *name)
	bridge := newMCPBridge(link, version, instructionsFor(*deliver, *name), log)
	ls := newListeners()
	link.onMessage = ls.deliver // before the link runs
	if paneErr == nil {
		link.onStop = func() bool {
			if err := pressEscape(pane); err != nil {
				log.Warn("Interrupting the agent failed", "err", err)
				return false
			}
			return true
		}
	}
	if *deliver == "tmux" && paneErr == nil {
		log.Info("Voice messages are typed into the agent's pane when no listener takes them", "pane", pane)
		link.onMessage = listenOrType(ls, pane, log)
	}
	go link.run(ctx)
	if *serve != "off" {
		pet := &petServer{name: *name, token: strings.TrimSpace(string(token)), deliver: link.onMessage, stop: link.onStop, room: link.direct}
		go pet.serveHTTP(ctx, *serve, log)
	}
	go func() {
		if err := serveLocal(ctx, socketPath(*id), link, ls, log); err != nil {
			log.Warn("Local socket not served; hooks can't reach the hub", "err", err)
		}
	}()

	// List the hub's tools from the start when the hub answers quickly;
	// otherwise they arrive later with tools/list_changed.
	if !link.waitReady(5 * time.Second) {
		// The same table as the hub's; its welcome replaces it later.
		log.Warn("Hub not reached yet; room tools go straight to the board until it is")
		bridge.setTools(localTools())
	}
	if err := bridge.server.Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
		log.Error("MCP server stopped", "err", err)
		return 1
	}
	return 0
}

// Hooks must never break the agent: failures print to stderr and exit 0.

func runNotify(args []string) int {
	fs := flag.NewFlagSet("notify", flag.ExitOnError)
	id := fs.String("id", envOr("NEXUS_PET_ID", defaultID), "agent id")
	level := fs.String("level", "info", "info, done, needs_answer, failed or urgent")
	_ = fs.Parse(args)
	text := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if text == "" {
		fmt.Fprintln(os.Stderr, "nexus-pet notify: no text")
		return 0
	}
	reply, err := askLocal(socketPath(*id), localRequest{Op: "notify", Text: text, Level: *level})
	report("notify", reply, err)
	return 0
}

func runStatus(args []string) int {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	id := fs.String("id", envOr("NEXUS_PET_ID", defaultID), "agent id")
	state := fs.String("state", "", "idle, working, waiting, done or failed")
	_ = fs.Parse(args)
	line := strings.TrimSpace(strings.Join(dropEventJSON(fs.Args()), " "))
	reply, err := askLocal(socketPath(*id), localRequest{Op: "status", Line: line, State: *state})
	report("status", reply, err)
	return 0
}

func runListen(args []string) int {
	fs := flag.NewFlagSet("listen", flag.ExitOnError)
	id := fs.String("id", envOr("NEXUS_PET_ID", defaultID), "agent id")
	_ = fs.Parse(args)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listen(ctx, socketPath(*id), os.Stdout, os.Stderr)
	return 0
}

// dropEventJSON leaves out a JSON event an agent appends to the command
// (Codex's notify program gets {"type":"agent-turn-complete",...}).
func dropEventJSON(args []string) []string {
	var out []string
	for _, a := range args {
		if t := strings.TrimSpace(a); strings.HasPrefix(t, "{") && json.Valid([]byte(t)) {
			continue
		}
		out = append(out, a)
	}
	return out
}

func report(op string, reply localReply, err error) {
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "nexus-pet %s: %v\n", op, err)
	case !reply.OK:
		fmt.Fprintf(os.Stderr, "nexus-pet %s: %s\n", op, reply.Text)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
