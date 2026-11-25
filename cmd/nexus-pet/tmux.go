package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Delivery by tmux: for agents with no way to watch `nexus-pet listen`
// (Codex, agy, ...), a message from the user is typed into the agent's own
// tmux pane, as if the user had typed it there. Listeners still come first.

// tmuxRun runs one tmux command (a var for tests).
var tmuxRun = func(args ...string) ([]byte, error) {
	return exec.Command("tmux", args...).Output()
}

// typePause separates the typed text from Enter, so a TUI that treats a
// fast burst as a paste (Codex does) submits instead of adding a newline.
var typePause = 300 * time.Millisecond

// findPane is the tmux pane this process runs in: $TMUX_PANE, or (when the
// agent strips the environment of its MCP servers, as Codex does) the pane
// whose shell is one of our ancestors.
func findPane() (string, error) {
	if p := os.Getenv("TMUX_PANE"); p != "" {
		return p, nil
	}
	out, err := tmuxRun("list-panes", "-a", "-F", "#{pane_pid} #{pane_id}")
	if err != nil {
		return "", errors.New("not in tmux (no $TMUX_PANE and tmux list-panes failed)")
	}
	panes := map[int]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			if pid, err := strconv.Atoi(f[0]); err == nil {
				panes[pid] = f[1]
			}
		}
	}
	for pid := os.Getppid(); pid > 1; pid = parentPID(pid) {
		if p, ok := panes[pid]; ok {
			return p, nil
		}
	}
	return "", errors.New("no tmux pane runs this agent")
}

func parentPID(pid int) int {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// pid (comm) state ppid ...; comm may hold spaces, so cut at the last ')'.
	s := string(data)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 2 {
		return 0
	}
	ppid, _ := strconv.Atoi(f[1])
	return ppid
}

// typeIntoPane types the message line into the pane and submits it.
func typeIntoPane(pane string, m agentMessage) error {
	line := strings.Join(strings.Fields(formatMessage(m)), " ") // one line, no control characters
	if _, err := tmuxRun("send-keys", "-t", pane, "-l", line); err != nil {
		return fmt.Errorf("tmux send-keys: %w", err)
	}
	time.Sleep(typePause)
	if _, err := tmuxRun("send-keys", "-t", pane, "Enter"); err != nil {
		return fmt.Errorf("tmux send-keys Enter: %w", err)
	}
	return nil
}

// listenOrType gives a message to the listeners, or types it into the pane
// when none took it.
func listenOrType(ls *listeners, pane string, log *slog.Logger) func(agentMessage) bool {
	return func(m agentMessage) bool {
		if ls.deliver(m) {
			return true
		}
		if err := typeIntoPane(pane, m); err != nil {
			log.Warn("Typing the message failed", "id", m.ID, "err", err)
			return false
		}
		return true
	}
}

// pressEscape interrupts the agent's turn in its pane (Claude Code, Codex and
// agy all stop on Escape).
func pressEscape(pane string) error {
	_, err := tmuxRun("send-keys", "-t", pane, "Escape")
	return err
}
