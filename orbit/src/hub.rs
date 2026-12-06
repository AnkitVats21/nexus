//! The hub link: Orbit as an edge of nexus-hub with the player role
//! (docs/PROTOCOL.md sections 3 and 5).
//!
//! One thread holds the WebSocket and runs the session: it reads the hub's
//! messages, drives the player, and sends reports. The socket has a short
//! read timeout so the same loop also passes on the player's events and
//! the timed reports, with no async runtime.

use crate::airplay::AirPlay;
use crate::cache::Cache;
use crate::cast::Cast;
use crate::log;
use crate::player::{self, Event, Player, Source};
use crate::volume::Volume;
use serde::Deserialize;
use serde_json::json;
use std::io::{self, Read, Write};
use std::net::TcpStream;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::Receiver;
use std::sync::{Arc, OnceLock};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};
use tungstenite::client::IntoClientRequest;
use tungstenite::{Message, WebSocket};

pub(crate) const PROTO: u32 = 2;
/// How often the loop wakes when nothing arrives.
pub(crate) const TICK: Duration = Duration::from_millis(200);
const REPORT_EVERY: Duration = Duration::from_secs(1);
const VOLUME_EVERY: Duration = Duration::from_secs(3);
pub(crate) const PING_EVERY: Duration = Duration::from_secs(5);
/// Nothing from the hub for this long (it pings every 5 s): the link is down.
pub(crate) const SILENCE: Duration = Duration::from_secs(15);
const BACKOFF_MAX: Duration = Duration::from_secs(30);
/// After the hub refuses the token.
const REJECTED_WAIT: Duration = Duration::from_secs(300);

pub struct Settings {
    pub url: String,
    pub token: String,
    pub id: String,
    pub name: String,
}

/// What the session uses besides the hub.
pub struct Parts {
    pub player: Arc<Player>,
    pub events: Receiver<Event>,
    pub volume: Arc<dyn Volume>,
    /// Songs kept here: a song in it plays from the file and ignores the
    /// hub's URL; others are saved as they play.
    pub cache: Option<Arc<Cache>>,
    /// Asked when the output fails: is the speaker gone? Then the song
    /// isn't reported as an error (which would skip to the next one): the
    /// session is about to end anyway.
    pub speaker_gone: Option<Box<dyn Fn() -> bool + Send>>,
    /// AirPlay, sharing the speaker: playing here stops it, and it
    /// starting pauses the song here.
    pub airplay: Option<Arc<AirPlay>>,
    /// A phone casting from YouTube: Orbit is a controller for it too.
    pub cast: Option<Arc<Cast>>,
}

/// A running session. Ends (stopping the music) when stopped or dropped.
pub struct Session {
    stop: Arc<AtomicBool>,
    thread: Option<JoinHandle<Parts>>,
}

impl Session {
    pub fn start(settings: Settings, parts: Parts) -> Session {
        let stop = Arc::new(AtomicBool::new(false));
        let flag = stop.clone();
        let thread = thread::Builder::new()
            .name("hub".into())
            .spawn(move || {
                let mut link = Link::new(settings, parts, flag);
                link.run();
                link.parts.player.stop();
                link.parts
            })
            .expect("spawn the hub thread");
        Session {
            stop,
            thread: Some(thread),
        }
    }

    /// Leaves the hub and stops the music; gives the parts back.
    pub fn stop(mut self) -> Option<Parts> {
        self.end()
    }

    fn end(&mut self) -> Option<Parts> {
        self.stop.store(true, Ordering::Relaxed);
        self.thread.take()?.join().ok()
    }
}

impl Drop for Session {
    fn drop(&mut self) {
        self.end();
    }
}

/// The song the hub asked for.
#[derive(Debug, Default)]
struct Track {
    id: String,
    seq: u64,
    duration: Duration,
    /// Playing from the cache.
    from_cache: bool,
    /// The player's load number, once it has a URL.
    load: Option<u64>,
    /// Waiting for a URL (music_renew sent): play from here when it comes.
    renew_at: Option<Duration>,
    paused: bool,
}

#[derive(Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
enum FromHub {
    Welcome,
    Rejected {
        #[serde(default)]
        reason: String,
    },
    MusicPlay {
        track: TrackInfo,
        #[serde(default)]
        url: String,
        #[serde(default)]
        position_ms: u64,
        #[serde(default)]
        paused: bool,
        #[serde(default)]
        seq: u64,
    },
    MusicPause,
    MusicResume,
    MusicStop,
    MusicSeek {
        position_ms: u64,
    },
    MusicUrl {
        id: String,
        #[serde(default)]
        url: String,
        #[serde(default)]
        error: String,
    },
    MusicVolume {
        volume: i64,
    },
    MusicState,
    #[serde(other)]
    Other,
}

#[derive(Deserialize)]
struct TrackInfo {
    id: String,
    /// Seconds; 0 when unknown.
    #[serde(default)]
    duration: u64,
}

pub(crate) type Socket = WebSocket<Stream>;

/// The connection under the WebSocket: plain (ws://) or TLS (wss://).
pub(crate) enum Stream {
    Plain(TcpStream),
    Tls(Box<rustls::StreamOwned<rustls::ClientConnection, TcpStream>>),
}

impl Stream {
    /// Reads give up after `time` (a TLS record cut short is kept, not lost).
    pub(crate) fn set_read_timeout(&self, time: Option<Duration>) -> io::Result<()> {
        match self {
            Stream::Plain(tcp) => tcp.set_read_timeout(time),
            Stream::Tls(tls) => tls.get_ref().set_read_timeout(time),
        }
    }
}

impl Read for Stream {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        match self {
            Stream::Plain(tcp) => tcp.read(buf),
            Stream::Tls(tls) => tls.read(buf),
        }
    }
}

impl Write for Stream {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        match self {
            Stream::Plain(tcp) => tcp.write(buf),
            Stream::Tls(tls) => tls.write(buf),
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match self {
            Stream::Plain(tcp) => tcp.flush(),
            Stream::Tls(tls) => tls.flush(),
        }
    }
}

/// TLS settings: the public roots (webpki-roots), as ureq uses.
// ring, as ureq: rustls now prefers aws-lc-rs (post-quantum key exchange),
// a large C build that the Pi's cross-compile would have to carry.
#[allow(deprecated)]
fn tls_config() -> Arc<rustls::ClientConfig> {
    static CONFIG: OnceLock<Arc<rustls::ClientConfig>> = OnceLock::new();
    CONFIG
        .get_or_init(|| {
            let roots = rustls::RootCertStore {
                roots: webpki_roots::TLS_SERVER_ROOTS.to_vec(),
            };
            let config = rustls::ClientConfig::builder_with_provider(Arc::new(rustls::crypto::ring::default_provider()))
                .with_safe_default_protocol_versions()
                .expect("ring supports TLS 1.2 and 1.3")
                .with_root_certificates(roots)
                .with_no_client_auth();
            Arc::new(config)
        })
        .clone()
}

/// How a connection to the hub ended.
pub(crate) enum Ended {
    Stopped,
    Dropped(String),
    Rejected,
}

struct Link {
    settings: Settings,
    parts: Parts,
    stop: Arc<AtomicBool>,
    track: Track,
    last_volume: Option<u8>,
}

impl Link {
    fn new(settings: Settings, parts: Parts, stop: Arc<AtomicBool>) -> Self {
        Link {
            settings,
            parts,
            stop,
            track: Track::default(),
            last_volume: None,
        }
    }

    fn stopped(&self) -> bool {
        self.stop.load(Ordering::Relaxed)
    }

    fn run(&mut self) {
        let (url, stop) = (self.settings.url.clone(), self.stop.clone());
        stay_joined("hub", &url, &stop, |socket| {
            let ended = self.session(socket);
            // The hub owns the queue and the position: without it the music
            // stops (docs/PROTOCOL.md section 5.4, no queue_copy).
            self.parts.player.stop();
            self.track = Track::default();
            ended
        });
    }

    fn session(&mut self, mut socket: Socket) -> Ended {
        let mut hello = json!({
            "type": "hello", "proto": PROTO, "id": self.settings.id, "name": self.settings.name,
            "kind": "orbit", "fw": concat!("orbit-rs ", env!("CARGO_PKG_VERSION")),
            "token": self.settings.token,
            "roles": {"player": {"url": true, "resolves": false, "queue_copy": false}},
        });
        if let Some(cast) = &self.parts.cast {
            hello["roles"]["controller"] = true.into();
            cast.joined();
        }
        if let Err(err) = send(&mut socket, hello) {
            return Ended::Dropped(err.to_string());
        }
        // Events from before this connection are about nothing it knows.
        while self.parts.events.try_recv().is_ok() {}

        let now = Instant::now();
        let (mut heard, mut reported, mut pinged, mut volume_checked) = (now, now, now, now);
        loop {
            if self.stopped() {
                let _ = socket.close(None);
                let _ = socket.flush();
                return Ended::Stopped;
            }
            match socket.read() {
                Ok(message) => {
                    heard = Instant::now();
                    if let Message::Text(text) = message {
                        match self.handle(&mut socket, &text) {
                            Ok(true) => {}
                            Ok(false) => return Ended::Rejected,
                            Err(err) => return Ended::Dropped(err.to_string()),
                        }
                    }
                }
                Err(tungstenite::Error::Io(err)) if timed_out(&err) => {}
                Err(err) => return Ended::Dropped(err.to_string()),
            }

            let result = (|| -> tungstenite::Result<()> {
                let mut changed = false;
                self.yield_to_airplay();
                while let Ok(event) = self.parts.events.try_recv() {
                    match event {
                        Event::Changed => changed = true,
                        Event::Ended { load, result } => self.ended(&mut socket, load, result)?,
                    }
                }
                if changed || reported.elapsed() >= REPORT_EVERY {
                    reported = Instant::now();
                    self.report(&mut socket)?;
                }
                if volume_checked.elapsed() >= VOLUME_EVERY {
                    volume_checked = Instant::now();
                    self.report_volume(&mut socket, false)?;
                }
                self.cast(&mut socket)?;
                if pinged.elapsed() >= PING_EVERY {
                    pinged = Instant::now();
                    socket.send(Message::Ping(Default::default()))?;
                }
                Ok(())
            })();
            if let Err(err) = result {
                return Ended::Dropped(err.to_string());
            }
            if heard.elapsed() >= SILENCE {
                return Ended::Dropped(format!("nothing from the hub for {} s", SILENCE.as_secs()));
            }
        }
    }

    /// Acts on one message. `Ok(false)`: the hub refused us.
    fn handle(&mut self, socket: &mut Socket, text: &str) -> tungstenite::Result<bool> {
        let Ok(message) = serde_json::from_str::<FromHub>(text) else {
            log::debug!("unreadable message from the hub: {text}");
            return Ok(true);
        };
        let player = &self.parts.player;
        match message {
            FromHub::Welcome => {
                log::info!("joined the hub as {:?}", self.settings.name);
                self.report_volume(socket, true)?;
            }
            FromHub::Rejected { reason } => {
                log::error!("hub: rejected ({reason})");
                return Ok(false);
            }
            FromHub::MusicPlay { track, url, position_ms, paused, seq } => {
                let at = Duration::from_millis(position_ms);
                // Log the host only: stream URLs are signed.
                log::info!("hub: play {} at {} ms (seq {seq}) from {}", track.id, position_ms, host(&url));
                self.track = Track {
                    id: track.id,
                    seq,
                    duration: Duration::from_secs(track.duration),
                    paused,
                    ..Track::default()
                };
                if !paused {
                    self.claim_speaker();
                }
                self.play(socket, &url, at)?;
            }
            FromHub::MusicUrl { id, url, error } if id == self.track.id => {
                let Some(at) = self.track.renew_at.take() else {
                    return Ok(true);
                };
                if url.is_empty() {
                    let reason = if error.is_empty() { "no stream URL".into() } else { error };
                    self.event(socket, json!({"event": "error", "reason": reason}))?;
                } else {
                    log::info!("hub: new URL for {id} from {}", host(&url));
                    self.play(socket, &url, at)?;
                }
            }
            FromHub::MusicUrl { .. } => {}
            FromHub::MusicPause => {
                self.track.paused = true;
                player.pause();
            }
            FromHub::MusicResume => {
                self.claim_speaker();
                self.track.paused = false;
                player.resume();
            }
            FromHub::MusicStop => {
                self.track = Track::default();
                player.stop();
            }
            FromHub::MusicSeek { position_ms } => {
                let at = Duration::from_millis(position_ms);
                match &mut self.track.renew_at {
                    Some(waiting) => *waiting = at,
                    None => player.seek(at),
                }
            }
            FromHub::MusicVolume { volume } => {
                let level = volume.clamp(0, 100) as u8;
                log::info!("hub: volume {level}");
                if let Err(err) = self.parts.volume.set(level) {
                    log::warn!("could not set the volume: {err}");
                }
                self.report_volume(socket, true)?;
            }
            FromHub::MusicState => {
                if let (Some(cast), Ok(state)) = (&self.parts.cast, serde_json::from_str(text)) {
                    cast.from_hub(&state);
                }
            }
            FromHub::Other => {}
        }
        Ok(true)
    }

    /// Plays the current song from `at`: from the cache if it is there,
    /// else from `url` (saving it meanwhile), else asks for a URL.
    fn play(&mut self, socket: &mut Socket, url: &str, at: Duration) -> tungstenite::Result<()> {
        let player = &self.parts.player;
        let cached = self.parts.cache.as_ref().and_then(|c| c.get(&self.track.id));
        self.track.from_cache = cached.is_some();
        if let Some(path) = cached {
            log::info!("{} from the cache", self.track.id);
            self.track.load = Some(player.load(Source::File(path), at, self.track.paused));
        } else if !url.is_empty() {
            self.track.load = Some(player.load(Source::Url(url.to_owned()), at, self.track.paused));
            if let Some(cache) = &self.parts.cache {
                cache.fetch(&self.track.id, url, self.track.duration);
            }
        } else {
            player.stop();
            self.renew(socket, at)?;
        }
        Ok(())
    }

    /// Asks the hub for a URL for the current song, to play from `at`.
    fn renew(&mut self, socket: &mut Socket, at: Duration) -> tungstenite::Result<()> {
        self.track.load = None;
        self.track.renew_at = Some(at);
        send(socket, json!({"type": "music_renew", "id": self.track.id}))
    }

    fn ended(
        &mut self,
        socket: &mut Socket,
        load: u64,
        result: Result<(), player::Failure>,
    ) -> tungstenite::Result<()> {
        if self.track.load != Some(load) {
            return Ok(()); // a song the hub has moved on from
        }
        match result {
            Ok(()) => {
                log::info!("{} played to the end", self.track.id);
                self.track.load = None;
                self.event(socket, json!({"event": "ended"}))
            }
            // An expired URL (a long pause): a fresh one, from where it was.
            Err(player::Failure::Refused { status: 403 | 410 }) => {
                let at = self.parts.player.status().position;
                log::info!("the stream URL for {} expired; asking for a new one", self.track.id);
                self.renew(socket, at)
            }
            // A broken file in the cache: dropped, and the song streamed.
            Err(player::Failure::Stream(why)) if self.track.from_cache => {
                log::warn!("{} would not play from the cache: {why}", self.track.id);
                if let Some(cache) = &self.parts.cache {
                    cache.remove(&self.track.id);
                }
                self.track.from_cache = false;
                let at = self.parts.player.status().position;
                self.renew(socket, at)
            }
            Err(player::Failure::Output(why)) if self.speaker_gone() => {
                log::info!("speaker gone mid-song ({why}); leaving without an error");
                Ok(())
            }
            Err(failure) => {
                self.track.load = None;
                self.event(socket, json!({"event": "error", "reason": failure.reason()}))
            }
        }
    }

    /// AirPlay stops before a song plays here.
    fn claim_speaker(&self) {
        if let Some(airplay) = &self.parts.airplay {
            airplay.claim();
        }
    }

    /// AirPlay started (and paused the player): the song stays paused.
    fn yield_to_airplay(&mut self) {
        if self.parts.airplay.as_ref().is_some_and(|a| a.take_yield()) && !self.track.id.is_empty() {
            self.track.paused = true;
            self.parts.player.pause();
        }
    }

    fn speaker_gone(&self) -> bool {
        self.parts.speaker_gone.as_ref().is_some_and(|gone| gone())
    }

    fn event(&self, socket: &mut Socket, mut body: serde_json::Value) -> tungstenite::Result<()> {
        body["type"] = "music_event".into();
        body["seq"] = self.track.seq.into();
        body["id"] = self.track.id.clone().into();
        send(socket, body)
    }

    fn report(&self, socket: &mut Socket) -> tungstenite::Result<()> {
        let status = self.parts.player.status();
        let state = if self.track.renew_at.is_some() {
            "buffering"
        } else {
            match status.state {
                player::State::Idle => "idle",
                player::State::Buffering => "buffering",
                player::State::Playing => "playing",
                player::State::Paused => "paused",
            }
        };
        let position = match self.track.renew_at {
            Some(at) => at,
            None => status.position,
        };
        send(
            socket,
            json!({
                "type": "music_report", "seq": self.track.seq, "id": self.track.id, "state": state,
                "position_ms": position.as_millis() as u64,
                "duration_ms": status.duration.unwrap_or_default().as_millis() as u64,
            }),
        )
    }

    /// Sends what the casting phone asked of the hub, and sets the volume
    /// it asked for.
    fn cast(&mut self, socket: &mut Socket) -> tungstenite::Result<()> {
        let Some(cast) = self.parts.cast.clone() else {
            return Ok(());
        };
        for action in cast.take_actions() {
            log::info!("YouTube cast: {}", action["action"].as_str().unwrap_or("?"));
            send(socket, action)?;
        }
        if let Some(level) = cast.take_volume() {
            log::info!("YouTube cast: volume {level}");
            if let Err(err) = self.parts.volume.set(level) {
                log::warn!("could not set the volume: {err}");
            }
            self.report_volume(socket, true)?;
        }
        Ok(())
    }

    /// Sends volume_state when the level changed (always with `force`).
    fn report_volume(&mut self, socket: &mut Socket, force: bool) -> tungstenite::Result<()> {
        let Ok(level) = self.parts.volume.get() else {
            return Ok(());
        };
        if let Some(cast) = &self.parts.cast {
            cast.volume_is(level);
        }
        if force || self.last_volume != Some(level) {
            self.last_volume = Some(level);
            send(socket, json!({"type": "volume_state", "volume": level}))?;
        }
        Ok(())
    }
}

/// Connects to `url` and runs `session` on each connection, reconnecting
/// with backoff, until `stop`. `what` names the link in logs.
pub(crate) fn stay_joined(what: &str, url: &str, stop: &AtomicBool, mut session: impl FnMut(Socket) -> Ended) {
    let wait = |time: Duration| {
        let until = Instant::now() + time;
        while !stop.load(Ordering::Relaxed) && Instant::now() < until {
            thread::sleep(TICK);
        }
    };
    let mut backoff = Duration::from_secs(1);
    while !stop.load(Ordering::Relaxed) {
        log::info!("{what}: joining {url}");
        let ended = match connect(url) {
            Ok(socket) => {
                backoff = Duration::from_secs(1);
                session(socket)
            }
            Err(err) => Ended::Dropped(err.to_string()),
        };
        match ended {
            Ended::Stopped => return,
            Ended::Rejected => {
                log::error!("{what}: the hub refused this satellite (token?); trying again in 5 minutes");
                wait(REJECTED_WAIT);
            }
            Ended::Dropped(why) => {
                log::warn!("{what}: link down: {why}; again in {} s", backoff.as_secs());
                wait(backoff);
                backoff = (backoff * 2).min(BACKOFF_MAX);
            }
        }
    }
}

pub(crate) fn connect(url: &str) -> Result<Socket, Box<dyn std::error::Error>> {
    let request = url.into_client_request()?;
    let uri = request.uri();
    let tls = match uri.scheme_str() {
        Some("ws") => false,
        Some("wss") => true,
        _ => return Err(format!("the hub URL must be ws:// or wss://, not {url:?}").into()),
    };
    let host = uri.host().ok_or("no host in the hub URL")?.to_owned();
    let port = uri.port_u16().unwrap_or(if tls { 443 } else { 80 });
    let bare = host.trim_matches(['[', ']']);
    let addr = std::net::ToSocketAddrs::to_socket_addrs(&(bare, port))?
        .next()
        .ok_or("the hub's name doesn't resolve")?;
    let stream = TcpStream::connect_timeout(&addr, Duration::from_secs(5))?;
    stream.set_nodelay(true)?;
    stream.set_read_timeout(Some(Duration::from_secs(5)))?;
    stream.set_write_timeout(Some(Duration::from_secs(3)))?;
    let stream = if tls {
        let name = rustls::pki_types::ServerName::try_from(bare.to_owned())?;
        let conn = rustls::ClientConnection::new(tls_config(), name)?;
        Stream::Tls(Box::new(rustls::StreamOwned::new(conn, stream)))
    } else {
        Stream::Plain(stream)
    };
    let (socket, _) = tungstenite::client(request, stream).map_err(|e| e.to_string())?;
    socket.get_ref().set_read_timeout(Some(TICK))?;
    Ok(socket)
}

pub(crate) fn send(socket: &mut Socket, body: serde_json::Value) -> tungstenite::Result<()> {
    socket.send(Message::text(body.to_string()))
}

pub(crate) fn timed_out(err: &io::Error) -> bool {
    matches!(err.kind(), io::ErrorKind::WouldBlock | io::ErrorKind::TimedOut)
}

/// The host of a URL, for logs.
fn host(url: &str) -> &str {
    let rest = url.split_once("://").map_or(url, |(_, rest)| rest);
    rest.split(['/', '?']).next().unwrap_or("")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn logs_only_the_host() {
        assert_eq!(host("https://rr1.googlevideo.com/videoplayback?sig=x"), "rr1.googlevideo.com");
        assert_eq!(host("http://127.0.0.1:8380/hub/cache/a.webm"), "127.0.0.1:8380");
        assert_eq!(host(""), "");
    }

    #[test]
    fn reads_hub_messages() {
        let play: FromHub = serde_json::from_str(
            r#"{"type":"music_play","track":{"id":"abc","title":"T","duration":3},"url":"u","position_ms":5,"seq":7}"#,
        )
        .unwrap();
        assert!(matches!(play, FromHub::MusicPlay { seq: 7, position_ms: 5, paused: false, .. }));
        let other: FromHub = serde_json::from_str(r#"{"type":"music_queue","tracks":[]}"#).unwrap();
        assert!(matches!(other, FromHub::Other));
    }
}
