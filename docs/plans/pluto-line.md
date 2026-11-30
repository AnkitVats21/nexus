# Pluto line: a direct voice channel to Claude (draft, 2026-12-01)

Goal: after the user starts it once (wake word, Gemini, "connect me to
Claude"), they can talk to Claude directly. Gemini is out of the loop until
the line closes. A gatekeeper on the PC decides which speech is for Claude;
the rest is dropped there and never leaves the PC.

## Decisions (user, 2026-12-01)

- Trigger phrase: **"Hey Claude"**, with a real wake-word model (openWakeWord).
- **Follow-up window**: after Claude's reply the next utterance needs no trigger.
- The smart part (gatekeeper, STT, TTS) runs on the **PC**, not the hub.
- The line can be closed from the PC side ("close the line"), by a key on
  the board, by idle timeout, or by the hub when the PC daemon goes away.

## Parts

```
board mic ─► hub (route: line) ─► PC line daemon ─► Claude (nexus-pet)
board spk ◄─ hub ◄─ PCM24 ◄──────── TTS ◄──────────────┘
```

1. **Line daemon** (`nexus/line/`, Python, uv): VAD, wake word, STT
   (faster-whisper), TTS (Kokoro), gatekeeper state machine.
   Models are shared with `~/projects/audiobook` (Kokoro, faster-whisper).
2. **Hub** (`pkg/hub`): `GET /hub/line` WebSocket for the daemon (agent
   token); `open_line` / `close_line` Gemini tools; a route switch in
   `voiceSession.mic` that sends mic PCM to the daemon instead of Gemini;
   heartbeat, and auto-close when the daemon disappears.
3. **Board firmware** (`waveshare`): new hub-to-board messages `line_open` /
   `line_close`. While open: no silence timeout, a distinct LED colour, a
   chime on open and close, the wake word does not start Gemini, and a key
   press sends `line_close`.
4. **Claude side** (`nexus-pet`): the daemon delivers text through the same
   path as `tell_agent`; a `reply` room tool speaks at once through the
   daemon (short, spoken-form).

## Gatekeeper states

`IDLE` (line open, only the wake word is checked; audio is dropped) →
`CAPTURING` (VAD until the speaker pauses, then STT) → `SENT` (text to
Claude) → `REPLYING` (TTS plays) → `FOLLOWUP` (about 8 s: next utterance
goes straight to Claude) → `IDLE`. "Close the line" in any state closes it.

## Why the firmware needs a change

The board ends a session on a silence timeout (AssistantService idle timer,
re-armed by `expectReply`). A line is mostly silence. Holding the session
with `reply_owed` frames is unreliable (the tool wait is capped). So a
`line_open` message that disables the timer is the clean fix. Needs a flash:
ask the user first.

## Wake word

Stand-in while no custom model exists: `hey_mycroft` (shipped with
openWakeWord). Custom "Hey Claude": synthetic positives (Kokoro voices, speed
and noise variations), negatives from the openWakeWord feature sets; hours
of compute, then tune the threshold against false triggers.
openWakeWord has no `tflite-runtime` wheel for Python 3.12, so install it
with `--no-deps` and run it with `inference_framework="onnx"`.

## Phases

1. Daemon core on the laptop, no hub or board: gatekeeper state machine with
   tests; WAV in, WAV out; measure STT/TTS delay.
2. Hub: `/hub/line`, route switch, `open_line`, heartbeat. Test with a fake
   board and fake daemon (Go tests).
3. Firmware: `line_open` / `line_close`. Build only; flash with approval.
4. End to end on the real board; then "Hey Claude" training; then streaming
   TTS, interruption, a distinct voice for Claude.

## Open questions

- Echo: does the board cancel its own speaker audio in the mic stream?
  (Decides whether talking over Claude can work, or only a key press.)
- Hindi: `tiny.en` is English only.
