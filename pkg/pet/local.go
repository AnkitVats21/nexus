package pet

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DefaultID is the default agent id when NEXUS_PET_ID and --id are unset.
const DefaultID = "agent-claude"

// The local socket: hooks (nexus-pet notify / status) reach the hub through
// the running `nexus-pet mcp`, so a hook never opens a second connection
// with the same id (which would replace the session's). One JSON line in,
// one JSON line out.

type LocalRequest struct {
	Op    string `json:"op"` // notify, status, listen (stays open: one AgentMessage per line)
	Text  string `json:"text,omitempty"`
	Level string `json:"level,omitempty"`
	Line  string `json:"line,omitempty"`
	State string `json:"state,omitempty"`
}

type LocalReply struct {
	OK   bool   `json:"ok"`
	Text string `json:"text,omitempty"`
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func SocketPath(id string) string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" { // an agent may start its MCP servers with a bare environment (Codex)
		if run := fmt.Sprintf("/run/user/%d", os.Getuid()); dirExists(run) {
			dir = run
		}
	}
	if dir == "" {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("nexus-pet-%d", os.Getuid()))
	} else {
		dir = filepath.Join(dir, "nexus-pet")
	}
	return filepath.Join(dir, id+".sock")
}

// listeners are the `nexus-pet listen` connections; a message from the user
// goes to all of them, and counts as heard when one took it.
type Listeners struct {
	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func NewListeners() *Listeners { return &Listeners{conns: map[net.Conn]struct{}{}} }

func (ls *Listeners) add(c net.Conn) {
	ls.mu.Lock()
	ls.conns[c] = struct{}{}
	ls.mu.Unlock()
}

func (ls *Listeners) count() int {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return len(ls.conns)
}

func (ls *Listeners) remove(c net.Conn) {
	ls.mu.Lock()
	delete(ls.conns, c)
	ls.mu.Unlock()
}

func (ls *Listeners) Deliver(m AgentMessage) bool {
	data, _ := json.Marshal(m)
	data = append(data, '\n')
	ls.mu.Lock()
	defer ls.mu.Unlock()
	took := false
	for c := range ls.conns {
		_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write(data); err != nil {
			c.Close()
			delete(ls.conns, c)
			continue
		}
		took = true
	}
	return took
}

// ServeLocal listens on the socket until ctx ends. A newer session with the
// same id takes the socket over, as it takes over the hub connection.
func ServeLocal(ctx context.Context, path string, link *HubLink, ls *Listeners, log *slog.Logger) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		ln.Close()
		os.Remove(path)
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go handleLocal(ctx, c, link, ls, log)
	}
}

func handleLocal(ctx context.Context, c net.Conn, link *HubLink, ls *Listeners, log *slog.Logger) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(c)
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req LocalRequest
	reply := LocalReply{}
	if json.Unmarshal(line, &req) == nil && req.Op == "listen" {
		// Held open until the listener goes away (its read ends).
		_ = c.SetReadDeadline(time.Time{})
		ls.add(c)
		log.Info("Listener attached")
		_, _ = io.Copy(io.Discard, r)
		ls.remove(c)
		log.Info("Listener gone")
		return
	}
	if err := json.Unmarshal(line, &req); err != nil {
		reply.Text = "bad request"
	} else {
		reply = runLocal(ctx, link, req)
	}
	log.Debug("Local request", "op", req.Op, "ok", reply.OK, "text", reply.Text)
	_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	data, _ := json.Marshal(reply)
	_, _ = c.Write(append(data, '\n'))
}

func runLocal(ctx context.Context, link *HubLink, req LocalRequest) LocalReply {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch req.Op {
	case "notify":
		args, _ := json.Marshal(map[string]any{"text": req.Text, "level": req.Level})
		raw, err := link.callRoom(ctx, "notify", args)
		if err != nil {
			return LocalReply{Text: err.Error()}
		}
		text, ok := resultText(raw)
		return LocalReply{OK: ok, Text: text}
	case "status":
		if link.Direct != nil {
			_ = link.Direct.SetStatus(req.Line, req.State)
		}
		if err := link.status(ctx, req.Line, req.State); err != nil {
			if errors.Is(err, errNoHub) && link.Direct != nil {
				return LocalReply{OK: true, Text: "kept here (no hub)"}
			}
			return LocalReply{Text: err.Error()}
		}
		return LocalReply{OK: true}
	}
	return LocalReply{Text: "unknown op " + req.Op}
}

// AskLocal sends one request to the running `nexus-pet mcp`.
func AskLocal(path string, req LocalRequest) (LocalReply, error) {
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return LocalReply{}, errors.New("no nexus-pet mcp running for this agent (" + path + ")")
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(35 * time.Second))
	data, _ := json.Marshal(req)
	if _, err := c.Write(append(data, '\n')); err != nil {
		return LocalReply{}, err
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return LocalReply{}, err
	}
	var reply LocalReply
	if err := json.Unmarshal(line, &reply); err != nil {
		return LocalReply{}, err
	}
	return reply, nil
}

// Listen prints one line per message from the user until the process is
// stopped, so a watching session wakes on each. With no `nexus-pet mcp`
// running (or after it restarts) it waits and tries again; only messages go
// to stdout.
func Listen(ctx context.Context, path string, out io.Writer, errOut io.Writer) {
	warned := false
	for ctx.Err() == nil {
		c, err := net.DialTimeout("unix", path, 2*time.Second)
		if err != nil {
			if !warned {
				fmt.Fprintf(errOut, "nexus-pet listen: waiting for nexus-pet mcp (%s)\n", path)
				warned = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		warned = false
		go func() { <-ctx.Done(); c.Close() }()
		data, _ := json.Marshal(LocalRequest{Op: "listen"})
		if _, err := c.Write(append(data, '\n')); err == nil {
			r := bufio.NewReader(c)
			for {
				line, err := r.ReadBytes('\n')
				if err != nil {
					break
				}
				var m AgentMessage
				if json.Unmarshal(line, &m) == nil {
					fmt.Fprintln(out, formatMessage(m))
				}
			}
		}
		c.Close()
	}
}

// formatMessage is the line the session reads.
func formatMessage(m AgentMessage) string {
	s := "[Pluto] Message from the user, by voice through the board: " + m.Text
	if m.Verbatim {
		s += " (dictated: take it exactly)"
	}
	return s
}

// DropEventJSON leaves out a JSON event an agent appends to the command
// (Codex's notify program gets {"type":"agent-turn-complete",...}).
func DropEventJSON(args []string) []string {
	var out []string
	for _, a := range args {
		if t := strings.TrimSpace(a); strings.HasPrefix(t, "{") && json.Valid([]byte(t)) {
			continue
		}
		out = append(out, a)
	}
	return out
}
