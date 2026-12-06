# Orbit (Rust)

A satellite player for nexus-hub, for the way it is used: on the Pi, in hub
mode, playing on a Bluetooth speaker. Plan and design:
`../docs/plans/orbit-rust.md`.

Same flags as the Go Orbit (`orbit --help`), so switching is a binary swap,
plus `--cache-dir`/`--cache-max-mb` (its song cache) and `--relay-hub` (lend
this connection to a hub that can't reach YouTube; docs/PROTOCOL.md
section 8).

## Build and test

Needs Rust and libopus (`opus-devel` / `libopus-dev`).

    cargo test
    cargo run -- --play-url http://host/song.webm   # play one URL, no hub
    cargo run -- --hub=ws://127.0.0.1:8380/hub/edge --hub-token-file=...

For the Pi (64-bit ARM, Alpine): `scripts/build-pi.sh` needs zig and the
Rust target `aarch64-unknown-linux-musl`, and builds one static binary at
`target/aarch64-unknown-linux-musl/release/orbit`.

| Module | Job |
|---|---|
| `webm` | Streaming reader for WebM/Opus |
| `opus` | libopus decoder (three functions, declared by hand) |
| `output` | `aplay` as the audio output |
| `player` | HTTP(S) with Range, seek, pause, reconnect; one thread per run |
| `link` | Shared WebSocket/TLS hub connection and reconnect loop |
| `hub` | The hub player role: `music_*` messages, reports, volume, AirPlay/Cast coordination |
| `cache` | Songs kept by track id; one plays from the file, others are saved as they play |
| `relay`, `relay_policy` | The relay role: TCP streams for the hub, YouTube on port 443 only, public addresses only |
| `volume` | The speaker's level through `amixer -D bluealsa`, remembered per speaker |
| `bluetooth`, `local_api` | `bluetoothctl`, the speaker watch, and the local HTTP API (Bluetooth + AirPlay hooks) |
| `buttons` | The speaker's media buttons (AVRCP keys from BlueZ's input device) sent to the hub as `music_action`s |
| `airplay` | Speaker sharing with `shairport-sync` over D-Bus |
| `dial`, `lounge`, `cast` | YouTube Cast receiver: SSDP/DIAL discovery, Lounge long-poll, and hub bridge |
| `config` | Flags, environment, and XDG cache/state directories, as the Go Orbit's |
| `process`, `log` | Timed subprocess runner and leveled stderr logger |
