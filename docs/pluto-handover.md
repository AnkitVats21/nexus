# Pluto: handover (2026-11-26)

Start here in a new chat. Design: Obsidian vault `Nexus/Pluto — design.md`
(milestones in section 9). Agent setup: `docs/pluto-agents.md`.

## State

| Milestone | State |
|---|---|
| M1 Announcer | done, tested on the board |
| M2 nexus-pet, room tools, Claude plugin | done, tested |
| M3 tell_agent, agent_status, listen | done, tested. The transcript `raw` field was removed: it sent the previous turn |
| Codex / agy | built and tested without voice: MCP, tools and tmux typing all work. Not yet tried by voice |
| M3b standalone | built. Room tools fall back to the board when the hub is away. nexus-pet serves tell_agent, agent_status and stop_agent over HTTP MCP on `:8790`. Board: `agent_mcp_url` and `/api/mcp/agent`. Dashboard card "Coding agent (Pluto)". The hub drops the board's copy of the agent tools. **Voice test in `direct` mode pending** |
| M4a key modes | done in code: `Input::KeyModes` (Alarm > Approval > Normal), Hold gesture at 1.5 s, host-tested. The alarm keys need a check on the device |
| M4 ask | built. Board: Announcer questions (risk, timeout, one at a time), `POST /api/announce/<id>/answer`, the `answer_agent` device tool, approval mode (hold key 4 to allow, key 2 to refuse), amber LED pulse. Hub and pluto: `ask` room tool (waits up to 12 min), `stop_agent` (Escape in the agent's tmux pane). **Device test pending** |
| M4 rest | not done: agent LED states, `set_mood` |
| M5, M6 | not started |

## Tests to run (with the user; ask first, audible)

1. tell_agent twice in a row: Claude gets only Gemini's text, with no old transcript.
2. Codex in tmux (`docs/pluto-agents.md` config): "tell Codex to …" types into its pane.
3. ask: from Claude, `ask("Push the fix?", risk="outward")`. The board says it, the LED pulses amber, holding key 4 gives `approved (by key)`, and saying "yes" gives `needs_key`. Then a `read` question answered by voice through `answer_agent`.
4. "Claude, stop" → stop_agent → Escape in Claude's pane.
5. Standalone: stop the hub, set the board's voice backend to `direct`, then tell_agent and notify should still work. Restart the hub and they go back through it.
6. Alarm keys after the key-mode refactor: key 2 stops, the others snooze.

## Running setup (laptop, 192.168.31.x network)

- Laptop hub in tmux pane 1:3.1. The Pi hub is unreachable on this network.
- Board 192.168.31.132, updated by OTA (`POST /api/ota`; see the memory note
  on OTA slots). Its `agent_mcp_url` = `http://192.168.31.227:8790/mcp`
  (the laptop's IP; change it if that moves).
- `/dev/ttyACM0` disappeared after the last OTA reboot: check the USB cable
  before using the serial monitor in 1:3.0.
- nexus-pet installed at `~/.local/bin/nexus-pet` (this build).
- Claude MCP tool timeout: `ask` can take up to 12 min. If Claude Code cuts
  it short, set `MCP_TOOL_TIMEOUT`.

## Known open issues

- `POST /api/assistant/wake {"text"}` loses the text when the board switches to the hub backend.
- Direct Gemini: poll_write failures ~4 s into PCM streaming (waveshare `docs/known-issues.md`).
- Only one agent is reachable in standalone mode: whichever nexus-pet holds `:8790`.
