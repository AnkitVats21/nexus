# Orbit in Rust

Status 2026-12-06: milestones 1-5 done; tried live on the Pi (playing on the
StormBox 2 through the Pi's hub). Next: the switch-over (6).

## Why
Learning Rust, and a cleaner Orbit. Memory: on the Pi Zero 2 W the Go Orbit
used 15 MB RSS; the Rust one measured 2.7 MB while playing (plus aplay,
1.9 MB), at about 5% of one core. The binary is 2.1 MB, static, libopus
inside.

## Design
Not a port. The behaviour to keep is what the hub and the Pi need
(`docs/PROTOCOL.md`); the Go code is only a record of it.

- Audio flows as a stream: memory doesn't grow with a song's length.
- Few dependencies, each earning its place. The WebM reader has none.
- Errors are typed; damaged input must never panic.
- Plain threads and channels, no async runtime: Orbit has one connection
  and one player. The hub thread reads the socket with a 200 ms timeout,
  so the same loop passes on the player's events and the timed reports.
- Dependencies: serde/serde_json, tungstenite (ws://), ureq with rustls
  (http and https, per-read timeout), tiny_http (the Bluetooth API). libopus
  through three hand-declared functions (`src/opus.rs`).

## Scope
Only what the Pi runs:

    orbit --hub=ws://127.0.0.1:8380/hub/edge --hub-token-file=... \
      --satellite-id=pi-orbit --satellite-name=Pi --player=native \
      --audio-device=bluealsa --require-bluetooth --name-from-bluetooth \
      --bluetooth-api=127.0.0.1:8390

| Keep | Go source |
|---|---|
| Hub link, `music_*` messages | `pkg/coordinator/hub.go`, `pkg/transport`, `docs/PROTOCOL.md` section 5 |
| WebM parsing, Opus decoding, `aplay` output | `pkg/webm`, `pkg/opus`, `pkg/audio/native.go` |
| Volume and remembered levels | `pkg/audio/alsavol.go`, `remembered.go` |
| Bluetooth handling and its HTTP API (the hub proxies it) | `pkg/bluetooth` |

Dropped: the older `orbit_*` mode, mpv, standalone mode, `sinkvol.go`
(PipeWire; the Pi has bluez-alsa) and `pkg/resolver`: a `music_play`
without a URL, or a URL that has expired (HTTP 403/410, after a long pause),
is answered with `music_renew` and played from `music_url`.

## Song caching
The hub is to move to the cloud, so songs are kept by the players, keyed by
track id, as the Waveshare board does (decided 2026-12-05). Orbit's cache
(`src/cache.rs`) follows the hub's rules: `<id>.webm`, at least 32 KB, at
most 20 minutes, least recently played evicted (default 2048 MB). A song in
it plays from the file and ignores `music_play`'s URL; others stream and
are saved meanwhile. On the Pi: `/var/lib/nexus-hub/cache` (446 songs moved
from the hub's cache); the hub's own cache stays off (`--cache-max-mb=0`).

## Relay
YouTube refuses datacenter addresses, so a hub in the cloud borrows a home
edge's connection: docs/PROTOCOL.md section 8. Orbit joins that hub as a
second edge (`--relay-hub`, id `<satellite-id>-relay`), up whether or not a
speaker is connected. The edge decides: port 443, YouTube host names only,
resolved at home and refused if private. Each stream is two threads; the
link wakes every 5 ms while streams are open.

Orbit speaks ws:// and wss:// (rustls with ring, the roots ureq uses).

Tried on 2026-12-06: a second hub on lightsail (`nexus-relay-test`,
transient systemd unit, Tailscale `:8382`, SOCKS on `127.0.0.1:1081`) with
the Pi's Orbit as its relay. yt-dlp on lightsail resolved a song through
it in 3.9 s (3.8 s through the SSH tunnel on 1080). Orbit stayed at 2.6 MB.

## Milestones
1. Done: streaming WebM reader with header, index, packets and resume from
   a byte offset (`src/webm.rs`).
2. Done: libopus and `aplay` (`src/opus.rs`, `src/output.rs`,
   `src/player.rs`). A cached song decodes sample for sample as ffmpeg does;
   a connection cut every 1 MB is reopened where it stopped, no gap or repeat.
3. Done: `scripts/build-pi.sh`, with zig as the ARM C compiler and linker
   (libopus 1.5.2 and ring built with it). Needs the Rust target
   `aarch64-unknown-linux-musl`.
4. Done: the hub link (`src/hub.rs`): play, pause, resume, seek, stop,
   reports, renew. Tried against a local hub and the Pi's.
5. Done: volume (`src/volume.rs`: amixer on bluealsa, remembered per speaker
   in the Go Orbit's file) and Bluetooth (`src/bluetooth.rs`,
   `src/bluetooth_api.rs`).
6. Done: switched over on the Pi (`/opt/nexus-hub/orbit`, the Go one kept
   as `orbit.go`).
7. Done: the song cache.
8. Done: the relay, live on lightsail since 2026-12-06: `nexus-relay.service`
   (localhost `:8382`, SOCKS `:1081`), reached at `wss://hub.wiztex.in/hub/relay`
   (nginx, Cloudflare) with its own token; invidious-daemon uses `:1081`. The
   SSH tunnels (Pi, ankitm-home) are retired. yt-dlp there now comes from
   PyPI (`/opt/yt-dlp`), which lightsail reaches over IPv6; GitHub it can't.

Keep the command-line flags the same, so switching is one binary swap.

## How we work
Claude writes the code; the owner reviews and follows along.
