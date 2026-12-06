//! The relay role (docs/PROTOCOL.md section 8): Orbit lends a hub in a
//! datacenter its home connection, for YouTube only.
//!
//! The thread holding the WebSocket hands the hub's messages to [`Relay`]
//! and sends what [`Relay::pump`] gives it. Each open stream has two threads
//! of its own: one reads from the host and sends to the hub within the hub's
//! credit; the other writes what the hub sent and acknowledges it.

use crate::link::{self, Ended, Settings, Socket};
use crate::log;
pub use crate::relay_policy::{public, youtube, Policy};
use serde::Deserialize;
use serde_json::json;
use std::collections::HashMap;
use std::io::{self, Read, Write};
use std::net::{Shutdown, SocketAddr, TcpStream, ToSocketAddrs};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::mpsc::{self, Receiver, Sender};
use std::sync::{Arc, Condvar, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};
use tungstenite::Message;

/// Most streams open at once.
pub const STREAMS: usize = 4;
/// Bytes in flight on a stream, each way.
pub const WINDOW: usize = 64 << 10;
const CHANNEL: u8 = 3;
const CHUNK: usize = 16 << 10;
const CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
const WRITE_TIMEOUT: Duration = Duration::from_secs(30);
/// How often the link wakes while streams are open, to pass data on.
const BUSY_TICK: Duration = Duration::from_millis(5);

/// The hub's credit on a stream: bytes the edge may still send.
struct Credit {
    state: Mutex<(usize, bool)>, // (credit, closed)
    wake: Condvar,
}

impl Credit {
    fn new() -> Credit {
        Credit {
            state: Mutex::new((WINDOW, false)),
            wake: Condvar::new(),
        }
    }

    /// Waits for credit and reserves up to `max` of it. None: the stream
    /// closed. What isn't used goes back with `refund`.
    fn take(&self, max: usize) -> Option<usize> {
        let mut s = self.state.lock().unwrap();
        while s.0 == 0 && !s.1 {
            s = self.wake.wait(s).unwrap();
        }
        if s.1 {
            return None;
        }
        let room = s.0.min(max);
        s.0 -= room;
        Some(room)
    }

    fn refund(&self, n: usize) {
        self.state.lock().unwrap().0 += n;
    }

    fn give(&self, n: usize) {
        let mut s = self.state.lock().unwrap();
        s.0 = (s.0 + n).min(WINDOW);
        self.wake.notify_all();
    }

    fn close(&self) {
        self.state.lock().unwrap().1 = true;
        self.wake.notify_all();
    }
}

/// From the stream threads to the WebSocket thread.
enum Note {
    Send(Message),
    Opened {
        id: u32,
        tcp: TcpStream,
        to_host: Sender<Vec<u8>>,
        unacked: Arc<AtomicUsize>,
    },
    Ended {
        id: u32,
        reason: String,
    },
}

struct Stream {
    credit: Arc<Credit>,
    /// Once connected.
    open: Option<Open>,
}

struct Open {
    tcp: TcpStream,
    to_host: Sender<Vec<u8>>,
    /// Bytes from the hub not yet written to the host.
    unacked: Arc<AtomicUsize>,
}

/// The streams of one hub connection. Dropping it closes them all.
pub struct Relay {
    policy: Policy,
    streams: HashMap<u32, Stream>,
    notes_in: Sender<Note>,
    notes: Receiver<Note>,
}

#[derive(Deserialize)]
struct FromHub {
    #[serde(rename = "type")]
    kind: String,
    #[serde(default)]
    stream: u32,
    #[serde(default)]
    host: String,
    #[serde(default)]
    port: u16,
    #[serde(default)]
    bytes: usize,
}

impl Relay {
    pub fn new(policy: Policy) -> Relay {
        let (notes_in, notes) = mpsc::channel();
        Relay {
            policy,
            streams: HashMap::new(),
            notes_in,
            notes,
        }
    }

    /// The role, for the hello.
    pub fn role() -> serde_json::Value {
        json!({"streams": STREAMS, "window": WINDOW})
    }

    /// Streams are open: data may be waiting to go to the hub.
    pub fn busy(&self) -> bool {
        !self.streams.is_empty()
    }

    /// A text message from the hub; false when it isn't the relay's.
    pub fn text(&mut self, text: &str) -> bool {
        let Ok(m) = serde_json::from_str::<FromHub>(text) else {
            return false;
        };
        match m.kind.as_str() {
            "relay_open" => self.open(m.stream, &m.host, m.port),
            "relay_ack" => {
                if let Some(s) = self.streams.get(&m.stream) {
                    s.credit.give(m.bytes);
                }
            }
            "relay_close" => self.close(m.stream),
            _ => return false,
        }
        true
    }

    /// A binary message from the hub: data for a stream (channel 3).
    pub fn binary(&mut self, data: &[u8]) {
        if data.len() < 6 || data[0] != CHANNEL {
            return;
        }
        let id = u32::from_be_bytes([data[2], data[3], data[4], data[5]]);
        let Some(open) = self.streams.get(&id).and_then(|s| s.open.as_ref()) else {
            return; // closed or unknown: dropped
        };
        let n = data.len() - 6;
        if open.unacked.fetch_add(n, Ordering::SeqCst) + n > WINDOW {
            log::warn!("relay: the hub overran the window on stream {id}; closing it");
            self.close(id);
            self.say(json!({"type": "relay_close", "stream": id, "reason": "window overrun"}));
            return;
        }
        // A writer that is gone has said so (Note::Ended).
        let _ = open.to_host.send(data[6..].to_vec());
    }

    /// Sends what the streams have for the hub.
    pub fn pump(&mut self, send: &mut dyn FnMut(Message) -> tungstenite::Result<()>) -> tungstenite::Result<()> {
        while let Ok(note) = self.notes.try_recv() {
            match note {
                Note::Send(message) => send(message)?,
                Note::Opened { id, tcp, to_host, unacked } => match self.streams.get_mut(&id) {
                    Some(stream) => {
                        stream.open = Some(Open { tcp, to_host, unacked });
                        send(text(json!({"type": "relay_opened", "stream": id})))?;
                    }
                    None => drop(tcp.shutdown(Shutdown::Both)), // closed while connecting
                },
                Note::Ended { id, reason } => {
                    if self.streams.contains_key(&id) {
                        self.close(id);
                        send(text(json!({"type": "relay_close", "stream": id, "reason": reason})))?;
                    }
                }
            }
        }
        Ok(())
    }

    fn say(&self, body: serde_json::Value) {
        let _ = self.notes_in.send(Note::Send(text(body)));
    }

    fn open(&mut self, id: u32, host: &str, port: u16) {
        if self.streams.contains_key(&id) {
            return;
        }
        let host = host.trim_end_matches('.').to_ascii_lowercase();
        let refuse = |why: &str| json!({"type": "relay_close", "stream": id, "reason": why});
        if !(self.policy.allowed)(&host, port) {
            let shown = if host.contains(':') { format!("[{host}]") } else { host.clone() };
            log::warn!("relay: refused {shown}:{port}");
            return self.say(refuse("not allowed"));
        }
        if self.streams.len() >= STREAMS {
            return self.say(refuse("busy"));
        }
        let credit = Arc::new(Credit::new());
        self.streams.insert(id, Stream { credit: credit.clone(), open: None });
        let (notes, public_only) = (self.notes_in.clone(), self.policy.public_only);
        let started = thread::Builder::new()
            .name(format!("relay-{id}"))
            .spawn(move || run_stream(id, &host, port, public_only, &credit, &notes));
        if let Err(err) = started {
            self.close(id);
            self.say(refuse(&err.to_string()));
        }
    }

    fn close(&mut self, id: u32) {
        if let Some(stream) = self.streams.remove(&id) {
            stream.credit.close();
            if let Some(open) = stream.open {
                let _ = open.tcp.shutdown(Shutdown::Both);
            }
        }
    }
}

impl Drop for Relay {
    fn drop(&mut self) {
        let ids: Vec<u32> = self.streams.keys().copied().collect();
        for id in ids {
            self.close(id);
        }
    }
}

fn text(body: serde_json::Value) -> Message {
    Message::text(body.to_string())
}

/// One stream: connects, then copies from the host to the hub (this thread)
/// and from the hub to the host (a second one).
fn run_stream(id: u32, host: &str, port: u16, public_only: bool, credit: &Credit, notes: &Sender<Note>) {
    let mut tcp = match dial(host, port, public_only) {
        Ok(tcp) => tcp,
        Err(reason) => {
            log::info!("relay: {host}:{port}: {reason}");
            let _ = notes.send(Note::Ended { id, reason });
            return;
        }
    };
    log::debug!("relay: stream {id} to {host}:{port}");
    let (Ok(mut writer), Ok(shutdown)) = (tcp.try_clone(), tcp.try_clone()) else {
        let _ = notes.send(Note::Ended { id, reason: "out of sockets".into() });
        return;
    };
    let (to_host, from_hub) = mpsc::channel::<Vec<u8>>();
    let unacked = Arc::new(AtomicUsize::new(0));
    let opened = Note::Opened { id, tcp: shutdown, to_host, unacked: unacked.clone() };
    if notes.send(opened).is_err() {
        return; // the link is gone
    }

    let writer_notes = notes.clone();
    let wrote = thread::Builder::new().name(format!("relay-{id}-w")).spawn(move || {
        for data in from_hub {
            if let Err(err) = writer.write_all(&data) {
                let _ = writer_notes.send(Note::Ended { id, reason: err.to_string() });
                return;
            }
            unacked.fetch_sub(data.len(), Ordering::SeqCst);
            let ack = json!({"type": "relay_ack", "stream": id, "bytes": data.len()});
            let _ = writer_notes.send(Note::Send(text(ack)));
        }
    });
    if wrote.is_err() {
        let _ = notes.send(Note::Ended { id, reason: "no thread".into() });
        return;
    }

    let mut buf = vec![0u8; 6 + CHUNK];
    buf[0] = CHANNEL;
    buf[2..6].copy_from_slice(&id.to_be_bytes());
    let reason = loop {
        let Some(room) = credit.take(CHUNK) else {
            return; // closed by the hub
        };
        match tcp.read(&mut buf[6..6 + room]) {
            Ok(0) => break String::new(),
            Ok(n) => {
                credit.refund(room - n);
                if notes.send(Note::Send(Message::binary(buf[..6 + n].to_vec()))).is_err() {
                    return;
                }
            }
            Err(err) if err.kind() == io::ErrorKind::Interrupted => credit.refund(room),
            Err(err) => break err.to_string(),
        }
    };
    let _ = notes.send(Note::Ended { id, reason });
}

/// Resolves `host` here, at home, and connects to an address it may reach.
fn dial(host: &str, port: u16, public_only: bool) -> Result<TcpStream, String> {
    let found: Vec<SocketAddr> = (host, port).to_socket_addrs().map_err(|e| e.to_string())?.collect();
    let allowed: Vec<&SocketAddr> = found.iter().filter(|a| !public_only || public(a.ip())).collect();
    if allowed.is_empty() {
        return Err(if found.is_empty() { "no address" } else { "a private address" }.into());
    }
    let mut last = String::new();
    for addr in allowed {
        match TcpStream::connect_timeout(addr, CONNECT_TIMEOUT) {
            Ok(tcp) => {
                let _ = tcp.set_nodelay(true);
                let _ = tcp.set_write_timeout(Some(WRITE_TIMEOUT));
                return Ok(tcp);
            }
            Err(err) => last = err.to_string(),
        }
    }
    Err(last)
}

/// A link to a hub with only the relay role, kept up until dropped.
pub struct Link {
    stop: Arc<AtomicBool>,
    thread: Option<JoinHandle<()>>,
}

impl Link {
    pub fn start(settings: Settings, policy: Policy) -> Link {
        let stop = Arc::new(AtomicBool::new(false));
        let flag = stop.clone();
        let thread = thread::Builder::new()
            .name("relay-hub".into())
            .spawn(move || {
                link::stay_joined("relay", &settings.url, &flag, |socket| session(socket, &settings, policy, &flag));
            })
            .expect("spawn the relay thread");
        Link { stop, thread: Some(thread) }
    }
}

impl Drop for Link {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Relaxed);
        if let Some(thread) = self.thread.take() {
            let _ = thread.join();
        }
    }
}

#[derive(Deserialize)]
struct Reply {
    #[serde(rename = "type")]
    kind: String,
    #[serde(default)]
    reason: String,
}

fn session(mut socket: Socket, settings: &Settings, policy: Policy, stop: &AtomicBool) -> Ended {
    let hello = json!({
        "type": "hello", "proto": link::PROTO, "id": settings.id, "name": settings.name,
        "kind": "orbit", "fw": concat!("orbit-rs ", env!("CARGO_PKG_VERSION")),
        "token": settings.token,
        "roles": {"relay": Relay::role()},
    });
    if let Err(err) = link::send(&mut socket, hello) {
        return Ended::Dropped(err.to_string());
    }
    let mut relay = Relay::new(policy);
    let (mut heard, mut pinged, mut busy) = (Instant::now(), Instant::now(), false);
    loop {
        if stop.load(Ordering::Relaxed) {
            let _ = socket.close(None);
            let _ = socket.flush();
            return Ended::Stopped;
        }
        if relay.busy() != busy {
            busy = !busy;
            let tick = if busy { BUSY_TICK } else { link::TICK };
            if let Err(err) = socket.get_ref().set_read_timeout(Some(tick)) {
                return Ended::Dropped(err.to_string());
            }
        }
        match socket.read() {
            Ok(message) => {
                heard = Instant::now();
                match message {
                    Message::Binary(data) => relay.binary(&data),
                    Message::Text(body) if !relay.text(&body) => match serde_json::from_str::<Reply>(&body) {
                        Ok(r) if r.kind == "welcome" => log::info!("relay: lending this connection to {}", settings.url),
                        Ok(r) if r.kind == "rejected" => {
                            log::error!("relay: rejected ({})", r.reason);
                            return Ended::Rejected;
                        }
                        _ => {}
                    },
                    _ => {}
                }
            }
            Err(tungstenite::Error::Io(err)) if link::timed_out(&err) => {}
            Err(err) => return Ended::Dropped(err.to_string()),
        }
        if let Err(err) = relay.pump(&mut |m| socket.send(m)) {
            return Ended::Dropped(err.to_string());
        }
        if pinged.elapsed() >= link::PING_EVERY {
            pinged = Instant::now();
            if let Err(err) = socket.send(Message::Ping(Default::default())) {
                return Ended::Dropped(err.to_string());
            }
        }
        if heard.elapsed() >= link::SILENCE {
            return Ended::Dropped(format!("nothing from the hub for {} s", link::SILENCE.as_secs()));
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::net::TcpListener;

    fn local(host: &str, _: u16) -> bool {
        host == "localhost"
    }

    /// Runs the relay against messages, as the WebSocket thread would.
    struct Hub {
        relay: Relay,
        sent: Vec<Message>,
    }

    impl Hub {
        fn new() -> Hub {
            Hub {
                relay: Relay::new(Policy { allowed: local, public_only: false }),
                sent: Vec::new(),
            }
        }

        fn say(&mut self, body: serde_json::Value) {
            assert!(self.relay.text(&body.to_string()));
        }

        /// Pumps until `done` holds of what was sent.
        fn until(&mut self, done: impl Fn(&[Message]) -> bool) {
            let until = Instant::now() + Duration::from_secs(5);
            loop {
                let sent = &mut self.sent;
                self.relay.pump(&mut |m| Ok(sent.push(m))).unwrap();
                if done(&self.sent) {
                    return;
                }
                assert!(Instant::now() < until, "timed out; sent {:?}", self.sent);
                thread::sleep(Duration::from_millis(2));
            }
        }

        fn texts(&self) -> Vec<serde_json::Value> {
            self.sent
                .iter()
                .filter_map(|m| m.to_text().ok().and_then(|t| serde_json::from_str(t).ok()))
                .collect()
        }

        /// The data sent on `id`, acknowledging it.
        fn take_data(&mut self, id: u32) -> Vec<u8> {
            let mut data = Vec::new();
            for m in std::mem::take(&mut self.sent) {
                match m {
                    Message::Binary(b) if b[..6] == [3, 0, 0, 0, 0, id as u8] => data.extend_from_slice(&b[6..]),
                    other => self.sent.push(other),
                }
            }
            self.say(json!({"type": "relay_ack", "stream": id, "bytes": data.len()}));
            data
        }
    }

    fn has(kind: &str, sent: &[Message]) -> bool {
        sent.iter().any(|m| m.to_text().is_ok_and(|t| t.contains(&format!("\"{kind}\""))))
    }

    #[test]
    fn carries_a_stream_both_ways() {
        let server = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = server.local_addr().unwrap().port();
        let big: Vec<u8> = (0..300_000u32).map(|i| (i * 7 % 251) as u8).collect();
        let sent_big = big.clone();
        let target = thread::spawn(move || {
            let (mut c, _) = server.accept().unwrap();
            c.write_all(&sent_big).unwrap();
            let mut got = vec![0; 100_000];
            c.read_exact(&mut got).unwrap();
            got
        });

        let mut hub = Hub::new();
        hub.say(json!({"type": "relay_open", "stream": 1, "host": "router.local", "port": 80}));
        hub.until(|s| has("relay_close", s));
        assert_eq!(hub.texts()[0]["reason"], "not allowed");
        hub.sent.clear();

        hub.say(json!({"type": "relay_open", "stream": 7, "host": "localhost", "port": port}));
        hub.until(|s| has("relay_opened", s));
        assert!(hub.sent[0].is_text(), "data before relay_opened");
        hub.sent.retain(|m| m.is_binary());

        // Down: never more than the window unacknowledged.
        let mut down = Vec::new();
        while down.len() < big.len() {
            hub.until(|s| s.iter().any(|m| m.is_binary()));
            thread::sleep(Duration::from_millis(5));
            let more = hub.take_data(7);
            assert!(more.len() <= WINDOW, "{} bytes past the window", more.len());
            down.extend(more);
        }
        assert!(down == big);

        // Up, in frames; each is acknowledged once written.
        let up: Vec<u8> = (0..100_000u32).map(|i| (i % 13) as u8).collect();
        for chunk in up.chunks(20_000) {
            let mut frame = vec![3, 0, 0, 0, 0, 7];
            frame.extend_from_slice(chunk);
            hub.relay.binary(&frame);
            hub.until(|s| has("relay_ack", s));
            hub.sent.retain(|m| !has("relay_ack", std::slice::from_ref(m)));
        }
        assert!(target.join().unwrap() == up);
        // The host hung up.
        hub.until(|s| has("relay_close", s));
        assert!(!hub.relay.busy());
    }

    #[test]
    fn the_hub_closing_ends_the_stream() {
        let server = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = server.local_addr().unwrap().port();
        let target = thread::spawn(move || {
            let (mut c, _) = server.accept().unwrap();
            c.read(&mut [0; 16]).unwrap() // 0: closed
        });
        let mut hub = Hub::new();
        hub.say(json!({"type": "relay_open", "stream": 2, "host": "localhost", "port": port}));
        hub.until(|s| has("relay_opened", s));
        hub.say(json!({"type": "relay_close", "stream": 2}));
        assert_eq!(target.join().unwrap(), 0);
        assert!(!hub.relay.busy());
        // An overrun of the window closes it too.
        let mut hub = Hub::new();
        let server = TcpListener::bind("127.0.0.1:0").unwrap();
        let port = server.local_addr().unwrap().port();
        let _keep = thread::spawn(move || {
            let conn = server.accept();
            thread::sleep(Duration::from_secs(2));
            drop(conn);
        });
        hub.say(json!({"type": "relay_open", "stream": 3, "host": "localhost", "port": port}));
        hub.until(|s| has("relay_opened", s));
        let mut frame = vec![3, 0, 0, 0, 0, 3];
        frame.resize(6 + WINDOW + 1, 0);
        hub.relay.binary(&frame);
        hub.until(|s| has("relay_close", s));
        assert!(!hub.relay.busy());
    }
}
