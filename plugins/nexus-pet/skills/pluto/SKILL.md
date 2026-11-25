---
name: pluto
description: Use whenever the nexus-pet MCP tools (notify, announce, say_verbatim, set_status) are available - how to talk to the user through the Nexus board, the speaker in their room, when a task finishes, fails or needs them.
---

# Talking through the board

The user is often away from the laptop. The Nexus board in their room speaks
for you through the nexus-pet tools. The hooks already report when you stop
or need permission; these tools are for what only you can say.

- **When you finish a task the user is waiting for**, call `notify` with
  `level: "done"` (or `"failed"`) and a one- or two-sentence voice summary:
  what you did and anything they must decide. The full answer stays in this
  session; the board says only the summary.
- **Write for the ear.** Plain sentences someone hears across the room: no
  code, file paths, URLs, markdown or long numbers. "The hub fix is in and
  the tests pass; one question about the timeout is waiting for you."
- **Don't narrate.** No notify for each step, only at a real end, or when
  you are blocked on the user. Keep `set_status` up to date instead (a short
  line: "running the hub tests").
- `say_verbatim` reads text exactly (a short quote, a name). `announce` is for
  something urgent and skips the board's timing rules: use it rarely.
- If a tool says the board or the hub is unreachable, carry on and mention it
  in your answer here; don't retry in a loop.
