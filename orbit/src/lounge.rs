//! The YouTube "Lounge": how a phone that cast to Orbit controls it, as it
//! does a TV (docs/plans/airplay-and-youtube-cast.md, milestone 2).
//!
//! Orbit is a "screen" with a screen id and a lounge token. It opens a
//! session (`bind`, initSession), then holds a long poll (`bind`, RPC) that
//! streams the phone's commands, and posts its state back (`bind`,
//! sendMessage). When the phone picks Orbit, DIAL hands over a pairing code
//! that registers the phone with the screen.
//!
//! Unofficial; read from yt-cast-receiver (v2.1.1, March 2026).

use crate::log;
use serde_json::{json, Value};
use std::fs;
use std::io::{self, Read};
use std::path::PathBuf;
use std::sync::mpsc::{self, Receiver, Sender};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

const BASE: &str = "https://www.youtube.com/api/lounge";
/// The screen app name YouTube knows receivers like this one by.
const SCREEN_APP: &str = "ytcr";
/// The long poll ends now and then; its reads may sit quiet this long.
const POLL_READ: Duration = Duration::from_secs(120);
const BACKOFF_MAX: Duration = Duration::from_secs(300);

/// A command from the phone, or a session event: `[AID, ["name", args...]]`.
#[derive(Clone, Debug, PartialEq)]
pub struct Incoming {
    pub aid: u64,
    pub name: String,
    pub args: Vec<Value>,
}

impl Incoming {
    /// The first argument, the payload object of most commands.
    pub fn payload(&self) -> &Value {
        self.args.first().unwrap_or(&Value::Null)
    }

    /// A payload field as text (YouTube sends numbers as strings).
    pub fn field(&self, key: &str) -> Option<String> {
        match self.payload().get(key)? {
            Value::String(s) => Some(s.clone()),
            Value::Null => None,
            other => Some(other.to_string()),
        }
    }
}

/// A message to the phone: a name and string fields.
#[derive(Clone, Debug, PartialEq)]
pub struct Outgoing {
    pub name: &'static str,
    pub fields: Vec<(&'static str, String)>,
}

/// Which app the phone casts from.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub enum Theme {
    YouTube,
    Music,
}

impl Theme {
    pub fn code(self) -> &'static str {
        match self {
            Theme::YouTube => "cl",
            Theme::Music => "m",
        }
    }

    pub fn from_code(code: &str) -> Option<Theme> {
        match code {
            "cl" => Some(Theme::YouTube),
            "m" => Some(Theme::Music),
            _ => None,
        }
    }
}

/// What makes the screen the same screen after a restart, so paired phones
/// find it again.
#[derive(Clone, Debug, Default, PartialEq, serde::Serialize, serde::Deserialize)]
struct Identity {
    screen_id: String,
    device_id: String,
}

/// The `bind` request's changing parameters.
#[derive(Debug, Default)]
struct Bind {
    token: String,
    sid: String,
    gsessionid: String,
    rid: u64,
    aid: u64,
    ofs: u64,
}

/// One lounge session (one theme). Runs its own threads; commands arrive
/// through the handler given to `start`.
pub struct Session {
    pub theme: Theme,
    name: String,
    state_file: PathBuf,
    identity: Mutex<Identity>,
    bind: Mutex<Bind>,
    http: ureq::Agent,
    out: Sender<(Option<u64>, Vec<Outgoing>)>,
}

impl Session {
    /// Starts the session; `handle` gets the phone's commands, on the
    /// session's thread.
    pub fn start(
        theme: Theme,
        name: String,
        state_dir: PathBuf,
        handle: impl Fn(&Session, Vec<Incoming>) + Send + Sync + 'static,
    ) -> Arc<Session> {
        let state_file = state_dir.join(format!("lounge-{}.json", theme.code()));
        let identity = fs::read(&state_file)
            .ok()
            .and_then(|raw| serde_json::from_slice::<Identity>(&raw).ok())
            .unwrap_or_default();
        let (out, outbox) = mpsc::channel();
        let session = Arc::new(Session {
            theme,
            name,
            state_file,
            identity: Mutex::new(identity),
            bind: Mutex::default(),
            http: ureq::AgentBuilder::new()
                .timeout_connect(Duration::from_secs(10))
                .timeout_read(POLL_READ)
                .build(),
            out,
        });
        {
            let session = session.clone();
            thread::Builder::new()
                .name(format!("lounge-{}", theme.code()))
                .spawn(move || session.run(handle))
                .expect("spawn the lounge thread");
        }
        {
            let session = session.clone();
            thread::Builder::new()
                .name(format!("lounge-{}-send", theme.code()))
                .spawn(move || session.send_loop(outbox))
                .expect("spawn the lounge sender");
        }
        session
    }

    /// Queues messages for the phone, as answers to `aid` if given.
    pub fn send(&self, aid: Option<u64>, messages: Vec<Outgoing>) {
        if !messages.is_empty() {
            let _ = self.out.send((aid, messages));
        }
    }

    /// Registers the phone that picked Orbit (DIAL's pairing code).
    pub fn pair(&self, code: &str) -> io::Result<()> {
        let identity = self.identity.lock().unwrap().clone();
        if identity.screen_id.is_empty() {
            return Err(io::Error::other("no screen id yet"));
        }
        self.http
            .post(&format!("{BASE}/pairing/register_pairing_code"))
            .send_form(&[
                ("access_type", "permanent"),
                ("app", SCREEN_APP),
                ("pairing_code", code),
                ("screen_id", &identity.screen_id),
                ("screen_name", &self.name),
                ("device_id", &identity.device_id),
            ])
            .map_err(io::Error::other)?;
        log::info!("YouTube cast ({}): phone paired", self.theme.code());
        Ok(())
    }

    /// Opens the session and holds the long poll, again and again.
    fn run(&self, handle: impl Fn(&Session, Vec<Incoming>)) {
        let mut backoff = Duration::from_secs(2);
        let mut fresh_screen = false;
        loop {
            match self.open(fresh_screen, &handle) {
                Ok(()) => {
                    backoff = Duration::from_secs(2);
                    fresh_screen = false;
                    if let Err(err) = self.poll(&handle) {
                        log::info!("YouTube cast ({}): long poll ended: {err}", self.theme.code());
                    }
                    continue; // a new session; a long poll ending is normal
                }
                Err(err) => {
                    log::warn!(
                        "YouTube cast ({}): no session: {err}; again in {} s",
                        self.theme.code(),
                        backoff.as_secs()
                    );
                    // A screen id YouTube no longer knows: a new one next time.
                    fresh_screen = true;
                }
            }
            thread::sleep(backoff);
            backoff = (backoff * 2).min(BACKOFF_MAX);
        }
    }

    /// Screen id (kept), lounge token, then initSession.
    fn open(&self, fresh_screen: bool, handle: &impl Fn(&Session, Vec<Incoming>)) -> io::Result<()> {
        let mut identity = self.identity.lock().unwrap().clone();
        if identity.device_id.is_empty() {
            identity.device_id = random_uuid();
        }
        if identity.screen_id.is_empty() || fresh_screen {
            identity.screen_id = self.get_text(&format!("{BASE}/pairing/generate_screen_id"))?.trim().to_owned();
            log::info!("YouTube cast ({}): new screen id", self.theme.code());
        }
        if *self.identity.lock().unwrap() != identity {
            *self.identity.lock().unwrap() = identity.clone();
            self.save(&identity);
        }

        let tokens: Value = self
            .http
            .post(&format!("{BASE}/pairing/get_lounge_token_batch"))
            .send_form(&[("screen_ids", &identity.screen_id)])
            .map_err(io::Error::other)?
            .into_string()
            .and_then(|text| serde_json::from_str(&text).map_err(io::Error::other))?;
        let token = tokens["screens"][0]["loungeToken"]
            .as_str()
            .ok_or_else(|| io::Error::other("no lounge token"))?
            .to_owned();

        let mut bind = Bind {
            token,
            rid: 41000 + u64::from(random_u16()) % 9000,
            aid: 3,
            ..Bind::default()
        };
        let url = format!("{BASE}/bc/bind?{}", self.query(&identity, &mut bind, Kind::Init));
        let body = self
            .http
            .post(&url)
            .send_form(&[("count", "0")])
            .map_err(io::Error::other)?
            .into_string()?;
        let mut first = Vec::new();
        for message in Stream::default().push(&body) {
            bind.aid = bind.aid.max(message.aid);
            match message.name.as_str() {
                "c" => bind.sid = message.args.first().and_then(Value::as_str).unwrap_or("").to_owned(),
                "S" => bind.gsessionid = message.args.first().and_then(Value::as_str).unwrap_or("").to_owned(),
                _ => first.push(message),
            }
        }
        if bind.sid.is_empty() || bind.gsessionid.is_empty() {
            return Err(io::Error::other("the session had no SID or gsessionid"));
        }
        *self.bind.lock().unwrap() = bind;
        log::info!("YouTube cast ({}): session open", self.theme.code());
        if !first.is_empty() {
            handle(self, first);
        }
        Ok(())
    }

    /// Reads the long poll until it ends, passing the commands on.
    fn poll(&self, handle: &impl Fn(&Session, Vec<Incoming>)) -> io::Result<()> {
        let identity = self.identity.lock().unwrap().clone();
        let url = {
            let mut bind = self.bind.lock().unwrap();
            format!("{BASE}/bc/bind?{}", self.query(&identity, &mut bind, Kind::Rpc))
        };
        let response = self.http.get(&url).call().map_err(io::Error::other)?;
        let mut reader = response.into_reader();
        let mut stream = Stream::default();
        let mut buf = [0u8; 4096];
        loop {
            let n = reader.read(&mut buf)?;
            if n == 0 {
                return Err(io::Error::other("closed by YouTube"));
            }
            let messages = stream.push(&String::from_utf8_lossy(&buf[..n]));
            let mut wanted = Vec::new();
            for message in messages {
                {
                    let mut bind = self.bind.lock().unwrap();
                    bind.aid = bind.aid.max(message.aid);
                }
                if message.name != "noop" {
                    log::debug!("YouTube cast ({}): {} {:?}", self.theme.code(), message.name, message.args);
                    wanted.push(message);
                }
            }
            if !wanted.is_empty() {
                handle(self, wanted);
            }
        }
    }

    fn send_loop(&self, outbox: Receiver<(Option<u64>, Vec<Outgoing>)>) {
        for (aid, messages) in outbox {
            let identity = self.identity.lock().unwrap().clone();
            let (url, form) = {
                let mut bind = self.bind.lock().unwrap();
                if bind.sid.is_empty() {
                    continue; // no session: the phone isn't listening either
                }
                if let Some(aid) = aid {
                    bind.aid = bind.aid.max(aid);
                }
                let url = format!("{BASE}/bc/bind?{}", self.query(&identity, &mut bind, Kind::Send));
                let form = send_form(&messages, bind.ofs);
                bind.ofs += messages.len() as u64;
                (url, form)
            };
            let pairs: Vec<(&str, &str)> = form.iter().map(|(k, v)| (k.as_str(), v.as_str())).collect();
            let names: Vec<_> = messages.iter().map(|m| m.name).collect();
            match self.http.post(&url).send_form(&pairs) {
                Ok(_) => log::debug!("YouTube cast ({}): sent {}", self.theme.code(), names.join("+")),
                Err(err) => log::warn!("YouTube cast ({}): sending {}: {err}", self.theme.code(), names.join("+")),
            }
        }
    }

    fn get_text(&self, url: &str) -> io::Result<String> {
        self.http.get(url).call().map_err(io::Error::other)?.into_string()
    }

    fn save(&self, identity: &Identity) {
        if let Some(dir) = self.state_file.parent() {
            let _ = fs::create_dir_all(dir);
        }
        if let Err(err) = fs::write(&self.state_file, serde_json::to_vec(identity).unwrap_or_default()) {
            log::warn!("YouTube cast: saving {}: {err}", self.state_file.display());
        }
    }

    fn query(&self, identity: &Identity, bind: &mut Bind, kind: Kind) -> String {
        let device_info = json!({
            "brand": "Nexus", "model": "Orbit", "year": 0, "os": "Windows", "osVersion": "10.0",
            "chipset": "", "clientName": "TVHTML5", "dialAdditionalDataSupportLevel": "unsupported",
            "mdxDialServerType": "MDX_DIAL_SERVER_TYPE_UNKNOWN",
        })
        .to_string();
        let mut params: Vec<(&str, String)> = vec![
            ("device", "LOUNGE_SCREEN".into()),
            ("id", identity.device_id.clone()),
            ("obfuscatedGaiaId", String::new()),
            ("name", self.name.clone()),
            ("app", SCREEN_APP.into()),
            ("theme", self.theme.code().into()),
            ("capabilities", "dsp,mic,dpa,ntb".into()),
            ("cst", "m".into()),
            ("mdxVersion", "2".into()),
            ("loungeIdToken", bind.token.clone()),
            ("VER", "8".into()),
            ("v", "2".into()),
            ("zx", random_hex(12)),
            ("t", "1".into()),
        ];
        match kind {
            Kind::Init => {
                params.push(("deviceInfo", device_info));
                params.push(("RID", bind.rid.to_string()));
                params.push(("CVER", "1".into()));
                bind.rid += 1;
            }
            Kind::Send => {
                params.push(("deviceInfo", device_info));
                params.push(("SID", bind.sid.clone()));
                params.push(("RID", bind.rid.to_string()));
                params.push(("AID", bind.aid.to_string()));
                params.push(("gsessionid", bind.gsessionid.clone()));
                bind.rid += 1;
            }
            Kind::Rpc => {
                params.push(("RID", "rpc".into()));
                params.push(("SID", bind.sid.clone()));
                params.push(("CI", "0".into()));
                params.push(("AID", bind.aid.to_string()));
                params.push(("gsessionid", bind.gsessionid.clone()));
                params.push(("TYPE", "xmlhttp".into()));
            }
        }
        encode_query(&params)
    }
}

#[derive(Clone, Copy)]
enum Kind {
    Init,
    Send,
    Rpc,
}

/// `count`, `ofs`, then `req{i}__sc` (the name) and `req{i}_{field}`.
fn send_form(messages: &[Outgoing], ofs: u64) -> Vec<(String, String)> {
    let mut form = vec![("count".to_owned(), messages.len().to_string()), ("ofs".to_owned(), ofs.to_string())];
    for (i, message) in messages.iter().enumerate() {
        form.push((format!("req{i}__sc"), message.name.to_owned()));
        for (key, value) in &message.fields {
            form.push((format!("req{i}_{key}"), value.clone()));
        }
    }
    form
}

/// The bind stream: chunks of `LENGTH\n` then a JSON array of
/// `[AID, ["name", args...]]`, split anywhere across reads.
#[derive(Default)]
pub struct Stream {
    buf: String,
}

impl Stream {
    pub fn push(&mut self, text: &str) -> Vec<Incoming> {
        self.buf.push_str(text);
        let mut out = Vec::new();
        loop {
            let rest = self.buf.trim_start();
            let skipped = self.buf.len() - rest.len();
            // The length line (not trusted: the JSON's own end is used).
            let digits = rest.bytes().take_while(u8::is_ascii_digit).count();
            let after = &rest[digits..];
            let json_start = if digits > 0 {
                match after.find('\n') {
                    Some(nl) => skipped + digits + nl + 1,
                    None => return out, // the length line isn't whole yet
                }
            } else {
                skipped
            };
            if json_start >= self.buf.len() {
                return out;
            }
            let mut values = serde_json::Deserializer::from_str(&self.buf[json_start..]).into_iter::<Value>();
            match values.next() {
                Some(Ok(value)) => {
                    let used = json_start + values.byte_offset();
                    out.extend(messages_in(&value));
                    self.buf.drain(..used);
                }
                Some(Err(err)) if err.is_eof() => return out,
                Some(Err(_)) => {
                    // Not what was expected: drop it rather than stall.
                    self.buf.clear();
                    return out;
                }
                None => return out,
            }
        }
    }
}

fn messages_in(value: &Value) -> Vec<Incoming> {
    let Some(items) = value.as_array() else {
        return Vec::new();
    };
    items
        .iter()
        .filter_map(|item| {
            let item = item.as_array()?;
            let aid = item.first()?.as_u64()?;
            let inner = item.get(1)?.as_array()?;
            let name = inner.first()?.as_str()?.to_owned();
            Some(Incoming {
                aid,
                name,
                args: inner[1..].to_vec(),
            })
        })
        .collect()
}

pub fn encode_query(params: &[(&str, String)]) -> String {
    params
        .iter()
        .map(|(k, v)| format!("{}={}", encode(k), encode(v)))
        .collect::<Vec<_>>()
        .join("&")
}

fn encode(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    for b in text.bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => out.push(b as char),
            _ => out.push_str(&format!("%{b:02X}")),
        }
    }
    out
}

fn random_bytes<const N: usize>() -> [u8; N] {
    let mut bytes = [0u8; N];
    if fs::File::open("/dev/urandom").and_then(|mut f| f.read_exact(&mut bytes)).is_err() {
        // Not secret, only unlikely to repeat.
        let t = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap_or_default()
            .as_nanos();
        for (i, b) in bytes.iter_mut().enumerate() {
            *b = (t >> ((i % 16) * 8)) as u8 ^ (i as u8).wrapping_mul(151);
        }
    }
    bytes
}

fn random_u16() -> u16 {
    u16::from_be_bytes(random_bytes::<2>())
}

pub fn random_hex(len: usize) -> String {
    random_bytes::<16>()
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect::<String>()[..len.min(32)]
        .to_owned()
}

fn random_uuid() -> String {
    let mut b = random_bytes::<16>();
    b[6] = (b[6] & 0x0f) | 0x40;
    b[8] = (b[8] & 0x3f) | 0x80;
    let h: String = b.iter().map(|x| format!("{x:02x}")).collect();
    format!("{}-{}-{}-{}-{}", &h[0..8], &h[8..12], &h[12..16], &h[16..20], &h[20..32])
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_messages_split_across_reads() {
        let mut stream = Stream::default();
        let body = "48\n[[0,[\"c\",\"SID1\",\"\",8]],[1,[\"S\",\"GS1\"]]]\n130\n[[2,[\"setPlaylist\",{\"videoId\":\"abc\",\"currentTime\":\"12\",\"currentIndex\":\"0\",\"videoIds\":\"abc,def\"}]]]\n";
        let (a, b) = body.split_at(30);
        let mut got = stream.push(a);
        got.extend(stream.push(b));
        assert_eq!(got.len(), 3);
        assert_eq!(got[0].name, "c");
        assert_eq!(got[0].args[0], "SID1");
        assert_eq!(got[1].args[0], "GS1");
        assert_eq!(got[2].aid, 2);
        assert_eq!(got[2].field("videoIds").as_deref(), Some("abc,def"));
        assert_eq!(got[2].field("currentTime").as_deref(), Some("12"));
    }

    #[test]
    fn reads_noop_and_nested_brackets() {
        let mut stream = Stream::default();
        let got = stream.push("27\n[[7,[\"noop\"]]]\n60\n[[8,[\"loungeStatus\",{\"devices\":\"[{\\\"type\\\":\\\"x\\\"}]\"}]]]\n");
        assert_eq!(got.iter().map(|m| m.name.as_str()).collect::<Vec<_>>(), ["noop", "loungeStatus"]);
        assert_eq!(got[1].field("devices").as_deref(), Some("[{\"type\":\"x\"}]"));
    }

    #[test]
    fn send_form_names_each_message() {
        let messages = [
            Outgoing {
                name: "onStateChange",
                fields: vec![("state", "1".into()), ("currentTime", "3.5".into())],
            },
            Outgoing {
                name: "nowPlaying",
                fields: vec![("videoId", "abc".into())],
            },
        ];
        let form = send_form(&messages, 4);
        assert_eq!(form[0], ("count".into(), "2".into()));
        assert_eq!(form[1], ("ofs".into(), "4".into()));
        assert!(form.contains(&("req0__sc".into(), "onStateChange".into())));
        assert!(form.contains(&("req0_currentTime".into(), "3.5".into())));
        assert!(form.contains(&("req1_videoId".into(), "abc".into())));
    }

    #[test]
    fn encodes_queries() {
        assert_eq!(encode_query(&[("a b", "x/y&z".into()), ("n", "{\"k\":1}".into())]), "a%20b=x%2Fy%26z&n=%7B%22k%22%3A1%7D");
    }

    #[test]
    fn random_ids_are_shaped() {
        assert_eq!(random_hex(12).len(), 12);
        let u = random_uuid();
        assert_eq!(u.len(), 36);
        assert_eq!(&u[14..15], "4");
    }
}
