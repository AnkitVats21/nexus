# Skills on the hub: direct tool runs, saved routines, schedules

Status 2026-12-06: step 3 built (gateway in `pkg/gateway`, `fetch_page`) and
merged; memory built natively instead (`pkg/tools/memory.go`, the
`memory` tool, server-memory's file format) and running in the hub on the
Pi with `--memory-file`. Everything runs on the Pi for now; Lightsail later.
Brave search and Home Assistant (`ha-mcp`) are deferred: not configured
anywhere. Step 2 (grouped tools) built behind `--grouped-tools`; voice
test on the Pi next. Step 6b (conversation recaps) built: `pkg/hub/recap`, hub flags
`--transcript-dir`, `--transcript-days`, `--recap-model`.

## Goal
1. Gemini can use what today only the HTTP APIs offer (reminders, recordings,
   device health, ...) and other MCP servers (memory, Brave search, fetch),
   with a short tool list: grouped tools in hub mode.
2. Saved routines ("bedtime", "study mode"): a bounded JSON workflow written
   once, then run by voice, by a schedule or by an event without Gemini:
   milliseconds, no quota, no misheard steps.
3. No free-form code: Gemini never writes Python or anything the hub runs
   as-is. Workflows are data, checked against the tool list before saving.

## Why the hub
- Voice already runs through the hub (`voice_gemini.go`), and its tool set
  already merges music, volume, Bluetooth, agent tools, nexus-mcp and the
  local registry (`pkg/tools`).
- Only the hub sees every edge: board, Pi (Orbit), phone casts. "Move the
  music to the Pi", "pause wherever it plays" are hub ideas.
- Go is easier to test and change than C++ within the ESP32's RAM.
- Cost: routines need the hub (and, once the hub is in the cloud, internet).
  Standalone mode keeps scheduled actions through a Gemini session as today.
  The workflow format stays portable so a small board runner can read it
  later if standalone ever needs it.

## Steps

### 1. One tool dispatcher
Today `voiceSession` picks the destination of each function call inline
(`voice_gemini.go`, the `ToolCall` loop): music, volume, Bluetooth, agent
tools, MCP, else `tool_call` to the board. Move that into a hub-level
`h.tools.Run(ctx, from, name, args) (json.RawMessage, error)` used by both the
voice session and the runner. The voice session keeps its own bits around it
(`reply_owed`, progress kinds).

Board tools (`set_alarm`, `set_led_strip`, ...) are the open question: the
board answers `tool_call` with `tool_response` inside a voice session.
Check whether it answers outside one; if not, add a `tool_call` the board
answers whenever (an id prefix such as `direct:`), or call its REST routes
through the board proxy.

### 2. Grouped tools in hub mode
Gemini Live fixes its tools when the session starts, and the hub caps their
number and size (`DefaultMCPMaxTools` 32, `mcpMaxDeclarationBytes` 24 KB).
On 2026-12-06 a hub session already offered 29 tools in ~20 KB, which
leaves no room for new ones (step 3). So in hub mode the hub offers a few
grouped tools, as `playback` already does, and decodes each call into the
real one: a board tool (`tool_call` with the board's own name and args), a
board REST route (through the proxy it holds), or a hub function.

| Tool | Actions |
|---|---|
| `music` | play, pause / resume / next / stop, move output, status |
| `device` | volume, mic mute, LED, Bluetooth, device health |
| `schedule` | alarm, timer, reminder, list, cancel |
| `memory` | remember, recall, forget, list: done, a hub tool already |
| `weather`, `news_headlines`, `web_search` | stay as they are |
| `skill_help`, `skill_run` | the long tail |

Rules:
- `action` is an enum; each action gets one line in the tool's description,
  so frequent actions need no help call first.
- Arguments flat and optional (`level`, `color`, `time`, `text`, ...); the
  hub checks what each action needs and answers with a clear error Gemini
  can retry from. No nested schemas (Gemini Live closes with 1007).
- 4 to 7 actions per tool: one tool with 30 actions picks worse arguments.
- The hub hides the board's own declarations it covers; the firmware does
  not change. Standalone mode keeps the board's long list.

The long tail: `skill_help(name)` returns a short guide for one area,
`skill_run(name, action, args)` does one action. The prompt gets one line
of skill names. First skills: reminders, recordings. Later: profiles, local
library, announcements. Each action is an allowlisted route with checked
arguments: no raw HTTP from Gemini.

Test that voice picks the same actions as with the separate tools before
switching over (a flag, both sets side by side for a while).

Built (`--grouped-tools`, `Config.GroupedTools`, `pkg/hub/grouped_tools.go`):
`music` (`play`, `pause`, `resume`, `stop`, `next`, `previous`, `output`, `status`, `settings`),
`device` (`volume`, `led`, `info`, `bluetooth_status`, `bluetooth_scan`, `bluetooth_connect`, `bluetooth_disconnect`), and
`schedule` (`alarm`, `timer`, `reminder`, `list`, `cancel`, `stop_ringing`, `snooze`, `heard`).
Each group only offers actions whose underlying tool is available in the session, validates required arguments, decodes to the existing hub or board tool call path, and preserves the grouped tool name on Gemini's `functionResponse`. (`skill_help`/`skill_run` deferred.)

### 3. Other MCP servers through nexus-mcp
`nexus-mcp` (Lightsail, `https://nexus.ankitm.xyz/mcp`) becomes a gateway:
besides its own tools it starts other MCP servers as stdio children and
passes their tools on under the same address and token. The board (which
takes one MCP URL and can't run Node or Python) and the hub both get them;
the Pi runs none of it.

First servers:
- `@modelcontextprotocol/server-memory`: search_nodes, open_nodes,
  create_entities, add_observations, delete_observations (not read_graph:
  the whole graph at once). Surfaced in hub mode as the `memory` tool.
  The graph file holds personal facts: back it up; per user later.
- `@brave/brave-search-mcp-server`: web, local, news search. Key in a file
  on the server. Overlaps `web_search` and `news_headlines`: choose per job
  or keep both with clear descriptions.
- Fetch: not `@modelcontextprotocol/server-fetch` (it follows redirects, so
  a public link could lead it to the server's metadata service or LAN).
  Built instead as `fetch_page` in `pkg/tools`: every connection checked
  after DNS, redirects included; text in parts (`start`, `max_chars`). It
  runs in the hub too.
- `homeassistant-ai/ha-mcp` (replaces the Tuya light tool): needs a way
  for the server to reach Home Assistant at home, and a short allowlist of
  its many tools.

Gateway config: per upstream server the command, its env/secret files, a
tool allowlist and optional renames. Schemas Gemini Live rejects (nested
objects, as in `create_entities`) are flattened by the gateway if a live
test shows they need it.

Also: the Pi's hub runs with `--mcp-url` but an empty
`/etc/nexus-hub/mcp_token`, so the server answers 401 and the hub gets
nothing from it. Fill in the token.

### 4. Saved routines
- Store: a JSON file in the hub's state dir (no database on main).
- Workflow: a list of steps, first version linear only:
  - `call` {`tool`, `args`, `on_error`: continue | abort}
  - `wait` {`seconds` 1..3600}, without holding a thread
  - `say` {`text`}: spoken on the board (clip from step 6, until then the
    board's TTS path or a chime)
- Limits: 24 steps, one routine running per name, a timeout per call;
  blocked tools: the routine and schedule tools themselves (no recursion,
  no unattended schedule edits).
- Voice: `run_routine(name)`, `manage_routine(action, name, request)`.
  Creating one: Gemini Live passes the user's request in plain words;
  a text model (Gemini Flash or Pro, or Claude) writes the workflow, the
  hub checks it against the tool list, Gemini reads a summary back and
  saves only after a yes. Live models are poor at nested JSON in a string.
- Saved routines go into the prompt as `name: description` lines.
- HTTP: `GET/POST/DELETE /hub/routines`, `POST /hub/routines/run`, for the
  dashboard and tests.

### 5. Schedules and events
- The board stays the one place schedules live (alarms, reminders,
  `list_schedule`). A reminder gains `routine` (a name); when it fires in hub
  mode the board asks the hub to run it. In standalone mode, or with the
  hub unreachable, it falls back to today's action path (a Gemini session).
- Events the hub already sees: speaker connected, a speaker button,
  music started or stopped. "When the speaker connects, play my morning mix."

### 6. Spoken clips
Gemini's text-to-speech API (not Live) makes a clip from the routine's `say`
text when it's saved, in the same voice as the assistant. That avoids the
"wrong tense" problem of recording Live's reply and the silent capture turn
in the brainstorm. The hub keeps the clips and sends them to the board to
play; check what the board needs (format, a play path that ducks music).

### 6b. Conversation recaps and memory after the session
Today the transcription Gemini sends goes to the board (the dashboard shows
it) and is dropped; continuity is only Gemini's resumption handle (the
board's `resume_min`, at most about 2 h) plus the memory summary, and the
memory only grows when the model calls the `memory` tool mid-conversation.

- **Transcript:** the hub keeps each session's lines (user, model, tool
  calls and short results) and writes them to `/data` when the session ends
  (`/var/lib/nexus-hub/transcripts/`, a few days kept, a size cap, a setting
  to turn it off). The hub asks for input/output transcription in the setup
  itself, and forwards the text to the board only when the board asked.
- **Summary, after the session:** once the session is idle, one Gemini text
  call (Flash, not Live) gets the transcript and the current memory and
  returns a two- or three-line recap and memory changes (remember / forget),
  applied through `MemoryStore`. Only facts the user stated clearly; a
  misheard name is not a fact. No added latency: nothing runs while talking.
- **Next session:** the setup gets the memory summary and the last few
  recaps ("Earlier today: ..."), so a conversation can pick up after the
  resumption handle has expired.
- **Live prompt:** the `memory` tool stays for "remember this"; the
  instruction to remember things on its own goes, the summariser does that.
- `contextWindowCompression`: the board already sets it.

Built with: the last 3 recaps from 7 days (labelled "about 3 hours ago",
no time zone), transcripts kept 3 days, 50 recaps kept, summariser
`gemini-3.5-flash-lite` (3.8 Flash Lite exists only as TTS). Sessions with
fewer than 4 words from the user are not summarised. What tools did (list
items, reminders, music) is not remembered.

### 7. Later
- `if`/`else` over hub state (`music.state`, `music.output`, time) and step
  results (`save_as`, `vars.*`), nesting depth 3.
- `ai_turn`: wakes Gemini only when that branch runs.
- Dashboard routine builder.
- A board runner for standalone mode, same format, board tools only.

## Open questions
- Board tool calls outside a voice session (step 1).
- Brave vs Gemini search for web and news: one or both (step 3).
- Where routines live once the hub moves to the cloud: per home, with the
  hub's other state.
- A routine deleted while a schedule names it: the schedule turns into a
  plain reminder and says so.
