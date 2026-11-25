# nexus-pet plugin (Pluto M2)

Claude Code on the Nexus board's speaker: Claude says on the board when it
finishes a task, the board says "Claude needs you" when the session waits
for you, and you can tell Claude something by voice (M3).

What it bundles:

| Piece | Does |
|---|---|
| MCP server `nexus-pet mcp` | joins nexus-hub as an agent edge and offers the hub's room tools (`notify`, `announce`, `say_verbatim`, `set_status`) |
| `UserPromptSubmit` / `Stop` hooks | `nexus-pet status --state working` / `done` (silent: the hub's registry) |
| `Notification` hook | `nexus-pet notify --level needs_answer "Claude needs you at the laptop."` |
| `nexus-pet listen` | prints each voice message from the user ("tell Claude to ..."); the session watches it with the Monitor tool |
| skill `pluto` | when and how to speak through the board, and how to listen |

Codex, agy and other agents: see `docs/pluto-agents.md` (same binary,
configured as an MCP server, with voice messages typed into their tmux pane).

## Setup

1. Build and install the binary (it must be on `PATH`):
   ```bash
   cd ~/ai-assistant/nexus && go build -o ~/.local/bin/nexus-pet ./cmd/nexus-pet
   ```
2. One agent token, shared by the hub and nexus-pet (separate from the
   boards' token):
   ```bash
   mkdir -p ~/.config/nexus-pet && head -c 24 /dev/urandom | base64 > ~/.config/nexus-pet/token
   cp ~/.config/nexus-pet/token ~/.config/nexus/agent_tokens   # the hub's -agent-token-file
   chmod 600 ~/.config/nexus-pet/token ~/.config/nexus/agent_tokens
   ```
3. Run nexus-hub (it reads `~/.config/nexus/agent_tokens` by default).
   nexus-pet finds it over mDNS; or set `NEXUS_PET_HUB=ws://<hub>:8380/hub/edge`.
4. Install the plugin from this repo's marketplace:
   ```
   /plugin marketplace add ~/ai-assistant/nexus
   /plugin install nexus-pet@nexus
   ```

`NEXUS_PET_ID` (default `agent-claude`) and `NEXUS_PET_NAME` (default
`Claude`) name the agent; a second session with the same id replaces the
first on the hub. The hooks reach the hub through the running `nexus-pet mcp`
(a socket in `$XDG_RUNTIME_DIR/nexus-pet/`), and never fail the session: with
no hub they print to stderr and exit 0.
