//! The WebSocket connection to a nexus-hub (ws:// or wss://) and its
//! reconnect loop, shared by the hub player session and the relay.

use crate::log;
use std::io::{self, Read, Write};
use std::net::TcpStream;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, OnceLock};
use std::thread;
use std::time::{Duration, Instant};
use tungstenite::client::IntoClientRequest;
use tungstenite::{Message, WebSocket};

pub(crate) const PROTO: u32 = 2;
/// How often a link loop wakes when nothing arrives.
pub(crate) const TICK: Duration = Duration::from_millis(200);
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
