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
| `hub` | The hub link (ws:// or wss://): `music_*` messages, reports, volume |
| `cache` | Songs kept by track id; one plays from the file, others are saved as they play |
| `relay` | The relay role: TCP streams for the hub, YouTube on port 443 only, public addresses only |
| `volume` | The speaker's level through `amixer -D bluealsa`, remembered per speaker |
| `bluetooth`, `bluetooth_api` | `bluetoothctl`, the speaker watch, the pairing API |
| `config` | Flags and environment, as the Go Orbit's |
