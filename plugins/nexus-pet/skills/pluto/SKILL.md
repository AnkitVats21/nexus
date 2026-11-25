---
name: pluto
description: Use whenever the nexus-pet MCP tools (notify, announce, say_verbatim, set_status) are available, and at the start of a session that has them - how to hear the user's voice messages (nexus-pet listen) and how to talk back through the Nexus board, the speaker in their room, when a task finishes, fails or needs them.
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

## Hearing the user

The user can talk to you through the board ("tell Claude to ..."). Their
words arrive as lines from `nexus-pet listen`:

```
[Pluto] Message from the user, by voice through the board: Check why the dashboard build is slow (their words, as transcribed: "tell claude to check why the dashboard build is slow")
```

- **Start listening at the beginning of the session:** run
  `nexus-pet listen` with the Monitor tool, `timeout_ms: 1800000`, and start
  it again each time the monitor expires. Without it the hub tells the user
  "Claude's session isn't listening".
- **Each line is a request from the user.** Do it as if they had typed it,
  and say when it is done with `notify` (they are probably not at the
  laptop).
- **It came from speech.** If the line is unclear, or asks for something
  destructive or outward (pushing, deleting, sending, spending), ask first:
  `notify` with `level: "needs_answer"` and wait for the answer, here or by
  voice. "Their words" is the raw transcription; the first part is the voice
  assistant's version of it.

- If a tool says the board or the hub is unreachable, carry on and mention it
  in your answer here; don't retry in a loop.
