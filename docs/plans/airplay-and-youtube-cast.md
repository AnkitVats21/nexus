# AirPlay and YouTube casting on the Pi

Status 2026-12-06: milestone 2 (YouTube cast) works end to end on the Pi
(`src/dial.rs`, `src/lounge.rs`, `src/cast.rs`); the phone lists it as "Pi"
(kept, by choice); TV-code pairing dropped. YouTube Music casting works too.
Milestone 1 (AirPlay 1) uninstalled from the Pi: iOS 27 needs AirPlay 2,
and the home router blocks discovery (below); `src/airplay.rs` and
`orbit/pi/` stay for an AirPlay 2 build later.

## What blocks AirPlay here
1. **iOS 27 lists only AirPlay 2 receivers.** On the laptop's own hotspot
   (multicast works), shairport-sync AirPlay 2 (`mikebrady/shairport-sync`)
   was found and played; the AirPlay 1 build beside it never showed.
   Alpine's shairport-sync is AirPlay 1 only: the Pi needs its own AirPlay 2
   build (shairport-sync with `--with-airplay-2`, plus `nqptp`).
2. **The ISP router (locked) passes no multicast between wireless
   clients**, in either direction and on either band, with one exception
   seen: the iPhone's mDNS questions reached the Pi (2.4 GHz). Unicast and
   broadcast cross fine. Proven with tcpdump on the laptop (5 GHz: nothing
   from the iPhone in 40 s), and with AirPlay 2 on the laptop on Tarang
   (never found, not even right after it announced itself).

Tried and ruled out: answering the iPhone's questions unicast (iOS ignores
it); wide-area Bonjour through dnsmasq on the Pi (iOS never asked for the
browse domains; also iOS's `_dns.resolver.arpa` question, forwarded, moves
the phone to 1.1.1.1's encrypted DNS); the iPhone's DNS settings.

Gotchas: firewalld's `nm-shared` zone (a NetworkManager hotspot) shows
"target: ACCEPT" but ends in a reject; open mdns and AirPlay's ports there
for a hotspot test. A Python socket listener on the laptop never saw real
multicast: use tcpdump.

Ways forward: our own access point (any router in AP mode behind the ISP
router) for the phones and the Pi; or a wired test (cable to wireless may
pass); or the ISP. YouTube casting needs only the phone's question to reach
the Pi (it does) and answers by unicast, so it should work on Tarang.

## Goal
The Pi (Orbit on the Bluetooth speaker) shows up on a phone as:

1. an **AirPlay speaker** (iPhone: Control Center, any app), and
2. a **YouTube cast target**, like YouTube on a TV (the cast button in the
   YouTube and YouTube Music apps).

Only one plays at a time: **whoever starts last gets the speaker; the
other pauses.** Nothing resumes on its own afterwards.

## Constraints
- Pi Zero 2 W, about 120-150 MB free. Native code only: no Node or
  Python daemons.
- The hub moves to the cloud later. What must stay on the home network
  (anything the phone discovers by multicast) lives in Orbit or next to it.
- Google Cast (Chromecast) is out: senders check a Google-signed device
  certificate. YouTube's own DIAL + "Lounge" protocol is what TVs, consoles
  and Volumio's receiver use, and the apps list such devices beside
  Chromecasts. It is unofficial and could change.

## Who has the speaker
Orbit decides. It already lets go of the device when it pauses (it kills
`aplay`), so the two never hold `bluealsa` at once.

| Happens | Orbit does |
|---|---|
| AirPlay starts (shairport-sync `run_this_before_play_begins`) | pauses its song and keeps the place; reports `paused`, so the hub, the dashboard and later the YouTube app show paused |
| The hub asks Orbit to play or resume (dashboard, voice, a YouTube cast) | before playing, asks shairport-sync to pause over D-Bus (`RemoteControl.Pause`, sent on to the iPhone), so the phone stops instead of streaming into nothing |
| AirPlay ends (`run_this_after_play_ends`) | marks the speaker free; doesn't resume |

No hub change is needed for this: the hub takes the player's reported
state (`music_report` `paused`), and a later `resume` from any controller
reaches Orbit as `music_resume`.

## Milestone 1: AirPlay (shairport-sync)
- Alpine 3.21 ships shairport-sync 4.3.5, built
  `OpenSSL-Avahi-ALSA-...-metadata-dbus-mpris`: **AirPlay 1** (no `nqptp`
  in Alpine), which an iPhone plays to from any app. AirPlay 2
  (multi-room, Home app) would mean building it ourselves; not now.
- Runs as its own user `shairport-sync` in group `audio` (bluealsa's D-Bus
  policy allows that group), output `bluealsa`, D-Bus on the system bus.
- The hook `orbit/pi/airplay-hook start|end` POSTs to Orbit's local API:
  `POST /airplay/start`, `POST /airplay/end` (on `--bluetooth-api`,
  127.0.0.1:8390). It waits for Orbit to pause before AirPlay audio starts.
- Orbit, `src/airplay.rs`: the shared state (AirPlay playing or not), and
  pausing AirPlay with `dbus-send`, as Orbit already shells out to
  `bluetoothctl` and `amixer`.
- Files for the Pi in `orbit/pi/`: the config, the OpenRC `conf.d`, the
  hook. On the Pi: config in `/etc` (kept by `lbu commit`), the hook in
  `/opt/nexus-hub` (on /data).

Later, small:
- Advertise AirPlay only while a speaker is connected (start and stop the
  service from Orbit's Bluetooth watch), and name it after the speaker.
- Volume: AirPlay's volume is shairport-sync's software level for now;
  the speaker's own level (amixer) stays Orbit's.

## Milestone 2: YouTube cast receiver (in Orbit, Rust)
The part the phone finds has to be local, so it goes in Orbit, not the hub.

1. **Discovery**: an SSDP responder (UDP 1900, multicast
   239.255.255.250) answering `urn:dial-multiscreen-org:service:dial:1`,
   and a DIAL HTTP server: the device description (`Application-URL`
   header) and `/apps/YouTube` (GET state, POST launch with `pairingCode`).
   Done when the Pi shows in the YouTube app's cast list.
2. **Lounge**: get a screen id and lounge token from YouTube, register the
   pairing code, hold the `bind` long poll; read `setPlaylist`, `setVideo`,
   `play`, `pause`, `seekTo`, `setVolume`, `next`, `previous`, `stopVideo`;
   send `onStateChange`, `nowPlaying`, `onVolumeChanged`. References:
   `yt-cast-receiver` (Node, current), `plaincast` (Go, older but compact).
3. **The hub link**: a cast becomes another controller of the hub's music
   player. Orbit sends the video ids up (new edge-to-hub message, or the
   existing `music_action` if Orbit takes the controller role too); the
   hub resolves and sends `music_play` back as now. State the hub sends
   (`music_state`) goes back to the phone.
4. "Link with TV code" pairing (works off the home Wi-Fi too).

Open questions for milestone 2:
- Several controllers at once (cast, dashboard, voice): they share the
  hub's one queue; last command wins. The phone's queue view may disagree
  with the hub's when another controller changes it.
- A cast while AirPlay plays: same rule as above (the play claims the
  speaker).
