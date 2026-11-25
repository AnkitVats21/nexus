# Connecting a coding agent to the board (Pluto)

Any agent that can use an MCP server over stdio can join: Claude Code,
Codex, agy (Antigravity CLI), and others. The agent runs `nexus-pet mcp` as
an MCP server, and through it:

- **speaks on the board**: the hub's room tools `notify`, `announce`,
  `say_verbatim`, `set_status` (the tool list comes from the hub, so nothing
  here changes when the hub adds one);
- **hears you**: in a hub voice session, "tell Codex to …" makes Gemini call
  `tell_agent`, and the message reaches the agent's session;
- **shows up in "what is Codex doing?"**: `agent_status` reads what the
  agent last reported with `set_status` (or its hooks).

Tested 2026-11-26 with Claude Code, Codex CLI 0.171 and agy (Gemini 4
Hydrogen).

## Common setup (once per laptop)

1. Install the binary: `cd ~/ai-assistant/nexus && go build -o ~/.local/bin/nexus-pet ./cmd/nexus-pet`
2. The agent token, shared by the hub and every agent (see
   `plugins/nexus-pet/README.md`): `~/.config/nexus-pet/token`, the same
   value in the hub's `~/.config/nexus/agent_tokens`.
3. The hub is found over mDNS, or set `NEXUS_PET_HUB=ws://<hub>:8380/hub/edge`.

## Each agent needs three things

| | What | Why |
|---|---|---|
| **id** | `NEXUS_PET_ID` / `--id`, e.g. `agent-codex` | one hub connection and one local socket per agent; a second session with the same id replaces the first |
| **name** | `NEXUS_PET_NAME` / `--name`, e.g. `Codex` | what you say: "tell Codex …". Pick one Gemini hears well, and **not "Gemini"** (that is the voice assistant itself): use `Antigravity` for agy |
| **delivery** | `NEXUS_PET_DELIVER` / `--deliver`: `listen` or `tmux` | how your voice messages reach the session (below) |

Also set `NEXUS_PET_APP` / `--app` (`claude-code`, `codex`, `agy`): the hub
shows it in its status, nothing more.

### Delivery: how a voice message wakes the agent

- **`listen`** (Claude Code): the session runs `nexus-pet listen` with a tool
  that watches a background command and wakes on each line (Claude Code's
  Monitor). The MCP server's instructions tell it to.
- **`tmux`** (Codex, agy, anything with a terminal UI): when no listener takes
  the message, nexus-pet **types it into the agent's own tmux pane** and
  presses Enter, as if you had typed it:
  `[Pluto] Message from the user, by voice through the board: …`.
  The agent must run **inside tmux**. nexus-pet finds the pane from
  `$TMUX_PANE`, or, when the agent starts MCP servers with a bare
  environment (Codex does), from the tmux pane whose shell is its ancestor.
  - Both Codex and agy submit a typed line when idle (tested). During a
    turn it lands as if you had typed then; that case is untested.
  - Don't type into that pane at the moment a message arrives: the two mix.
  - Without tmux the message is not delivered, and Gemini says the session
    isn't listening.

## Claude Code

Use the plugin (`plugins/nexus-pet/README.md`):
```
/plugin marketplace add ~/ai-assistant/nexus
/plugin install nexus-pet@nexus
```
Defaults: id `agent-claude`, name `Claude`, delivery `listen`. Its hooks
report working / done and say "Claude needs you" on a permission prompt.

## Codex

In `~/.codex/config.toml`:

```toml
# Pluto: the Nexus board
notify = ["/home/ankitm/.local/bin/nexus-pet", "status", "--id", "agent-codex", "--state", "done"]

[mcp_servers.nexus-pet]
command = "/home/ankitm/.local/bin/nexus-pet"
args = ["mcp", "--id", "agent-codex", "--name", "Codex", "--app", "codex", "--deliver", "tmux"]
# Room tools only speak on the board or set a status line: no prompt for each.
default_tools_approval_mode = "approve"
```

- Run `codex` inside tmux.
- Codex starts MCP servers with a reduced environment, so pass everything as
  **arguments** (as above), not environment variables. nexus-pet finds the
  pane and its socket (`/run/user/<uid>/nexus-pet/`) on its own.
- `notify` runs at the end of every turn: the hub then shows Codex as
  `done`. nexus-pet ignores the JSON event Codex appends to the command.
  Without `default_tools_approval_mode = "approve"`, `codex exec` (no
  approvals) fails every room tool call.
- Codex has Claude-style hooks too, but they need trusting in the TUI first;
  `notify` is enough.
- Optional, in the project's `AGENTS.md`: "When you finish a task I'm
  waiting for, call nexus-pet `notify` with a one- or two-sentence voice
  summary." (The MCP server's instructions already say so.)

## agy (Antigravity CLI)

```bash
agy mcp add --env NEXUS_PET_ID=agent-agy --env NEXUS_PET_NAME=Antigravity \
  --env NEXUS_PET_APP=agy --env NEXUS_PET_DELIVER=tmux \
  nexus-pet /home/ankitm/.local/bin/nexus-pet mcp
```

and allow the tools in `~/.gemini/antigravity-cli/settings.json`:

```json
"permissions": { "allow": ["mcp(nexus-pet/*)"] }
```

- Run `agy` inside tmux.
- Without the allow rule, `agy --print` (headless) denies every room tool.
  In the TUI it asks each time.
- agy has no turn-end hook we use: it reports through `set_status` and
  `notify` itself, as the MCP instructions ask.

## Any other agent

1. Register `nexus-pet mcp` as a stdio MCP server, with `--id`, `--name`,
   `--app`, `--deliver tmux` as arguments.
2. Auto-approve its tools (they only speak or set a status line). The hub
   checks risk on its side anyway.
3. Run the agent in tmux, or give it a way to watch `nexus-pet listen --id <id>`.
4. Optional: on turn end, run `nexus-pet status --id <id> --state done`. On
   "needs your input", run `nexus-pet notify --id <id> --level needs_answer "<Name> needs you."`.
   Both exit 0 even with no hub, so they never break the agent.

## Without the hub (standalone)

When nexus-pet finds no hub (or loses it), it keeps working against the
board directly (design 5a):

- **Room tools** go straight to the board's `/api/announce`, from the same
  table the hub uses (`pkg/pluto`). nexus-pet finds the board over mDNS
  (`_nexus._tcp`), or pass `--board http://<board>` / `NEXUS_PET_BOARD`.
  When the hub comes back, calls go through it again.
- **The board's own Gemini** (voice backend `direct`, or `auto` with the hub
  away) reaches the agent through nexus-pet's MCP over HTTP: it serves
  `tell_agent` and `agent_status` on `:8790` (`--serve`, `off` to disable),
  with the agent token as Bearer. Set it once on the board (dashboard:
  Assistant → "Coding agent (Pluto)", or
  `POST /api/mcp/agent {"url":"http://<laptop>:8790/mcp","token":"<agent token>"}`).
  The board refreshes the agent's tools every 5 minutes and when Wi-Fi comes up.
- Only one agent is reachable this way: the one whose nexus-pet holds
  `:8790` (the first started; the next takes over when it exits). With the
  hub, the hub declares these tools itself and drops the board's copy.

Check it: `curl -s http://<hub>:8380/hub/status` lists the agent under
`agents` with its state and status line.
