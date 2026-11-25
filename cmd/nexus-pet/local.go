package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"
)

// The local socket: hooks (nexus-pet notify / status) reach the hub through
// the running `nexus-pet mcp`, so a hook never opens a second connection
// with the same id (which would replace the session's). One JSON line in,
// one JSON line out.

type localRequest struct {
	Op    string `json:"op"` // notify, status
	Text  string `json:"text,omitempty"`
	Level string `json:"level,omitempty"`
	Line  string `json:"line,omitempty"`
	State string `json:"state,omitempty"`
}

type localReply struct {
	OK   bool   `json:"ok"`
	Text string `json:"text,omitempty"`
}

func socketPath(id string) string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("nexus-pet-%d", os.Getuid()))
	} else {
		dir = filepath.Join(dir, "nexus-pet")
	}
	return filepath.Join(dir, id+".sock")
}

// serveLocal listens on the socket until ctx ends. A newer session with the
// same id takes the socket over, as it takes over the hub connection.
func serveLocal(ctx context.Context, path string, link *hubLink, log *slog.Logger) error {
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
		go handleLocal(ctx, c, link, log)
	}
}

func handleLocal(ctx context.Context, c net.Conn, link *hubLink, log *slog.Logger) {
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	var req localRequest
	reply := localReply{}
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

func runLocal(ctx context.Context, link *hubLink, req localRequest) localReply {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	switch req.Op {
	case "notify":
		args, _ := json.Marshal(map[string]any{"text": req.Text, "level": req.Level})
		raw, err := link.call(ctx, "notify", args)
		if err != nil {
			return localReply{Text: err.Error()}
		}
		text, ok := resultText(raw)
		return localReply{OK: ok, Text: text}
	case "status":
		if err := link.status(ctx, req.Line, req.State); err != nil {
			return localReply{Text: err.Error()}
		}
		return localReply{OK: true}
	}
	return localReply{Text: "unknown op " + req.Op}
}

// askLocal sends one request to the running `nexus-pet mcp`.
func askLocal(path string, req localRequest) (localReply, error) {
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return localReply{}, errors.New("no nexus-pet mcp running for this agent (" + path + ")")
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(35 * time.Second))
	data, _ := json.Marshal(req)
	if _, err := c.Write(append(data, '\n')); err != nil {
		return localReply{}, err
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return localReply{}, err
	}
	var reply localReply
	if err := json.Unmarshal(line, &reply); err != nil {
		return localReply{}, err
	}
	return reply, nil
}
