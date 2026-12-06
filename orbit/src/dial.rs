//! DIAL: how the YouTube app finds Orbit as a cast target, like a TV
//! (docs/plans/airplay-and-youtube-cast.md, milestone 2).
//!
//! The phone multicasts an SSDP M-SEARCH for the DIAL service; Orbit answers
//! it unicast, which crosses the home router where multicast from the Pi
//! doesn't. The answer's LOCATION is the device description, whose
//! `Application-URL` header leads to `/apps/YouTube`: GET says whether the
//! app runs, POST launches it with the phone's pairing code.
//!
//! ```text
//! GET  /ssdp/device-desc.xml   the device; Application-URL: http://IP:PORT/apps/
//! GET  /apps/YouTube           the app's state (DIAL XML)
//! POST /apps/YouTube           launch: pairingCode=...&theme=cl&... (form)
//! ```

use crate::log;
use std::collections::HashMap;
use std::io::{self, Read};
use std::net::{IpAddr, Ipv4Addr, SocketAddr, UdpSocket};
use std::sync::{Arc, Mutex};
use std::thread;
use tiny_http::{Header, Method, Request, Response, Server};

const SSDP_ADDR: Ipv4Addr = Ipv4Addr::new(239, 255, 255, 250);
const SSDP_PORT: u16 = 1900;
const DIAL_SERVICE: &str = "urn:dial-multiscreen-org:service:dial:1";
const DIAL_DEVICE: &str = "urn:dial-multiscreen-org:device:dial:1";
/// The DIAL application the YouTube app launches.
pub const YOUTUBE: &str = "YouTube";

/// What a launch carried: the form the phone posted.
pub type Launch = HashMap<String, String>;

pub struct Settings {
    /// The name the phone lists.
    pub name: String,
    /// Stable, so phones recognise the device across restarts.
    pub uuid: String,
    pub port: u16,
}

/// The YouTube app's state, as DIAL reports it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum AppState {
    Stopped,
    Running,
}

pub struct Dial {
    settings: Settings,
    state: Mutex<AppState>,
    on_launch: Box<dyn Fn(Launch) -> io::Result<()> + Send + Sync>,
}

impl Dial {
    /// Answers SSDP and serves DIAL, each from a thread of its own.
    /// `on_launch` gets the phone's launch form (the pairing code).
    pub fn start(
        settings: Settings,
        on_launch: impl Fn(Launch) -> io::Result<()> + Send + Sync + 'static,
    ) -> io::Result<Arc<Dial>> {
        let server = Server::http(("0.0.0.0", settings.port)).map_err(io::Error::other)?;
        let ssdp = UdpSocket::bind(("0.0.0.0", SSDP_PORT))?;
        ssdp.join_multicast_v4(&SSDP_ADDR, &Ipv4Addr::UNSPECIFIED)?;
        let dial = Arc::new(Dial {
            settings,
            state: Mutex::new(AppState::Stopped),
            on_launch: Box::new(on_launch),
        });
        log::info!(
            "YouTube cast: {:?} on port {} (DIAL, uuid {})",
            dial.settings.name,
            dial.settings.port,
            dial.settings.uuid
        );
        {
            let dial = dial.clone();
            thread::Builder::new().name("ssdp".into()).spawn(move || dial.answer_searches(ssdp))?;
        }
        {
            let dial = dial.clone();
            thread::Builder::new().name("dial".into()).spawn(move || {
                for request in server.incoming_requests() {
                    dial.serve(request);
                }
            })?;
        }
        Ok(dial)
    }

    pub fn set_state(&self, state: AppState) {
        *self.state.lock().unwrap() = state;
    }

    fn answer_searches(&self, socket: UdpSocket) {
        let mut buf = [0u8; 2048];
        loop {
            let (n, from) = match socket.recv_from(&mut buf) {
                Ok(got) => got,
                Err(err) => {
                    log::warn!("SSDP: {err}");
                    continue;
                }
            };
            let Some(st) = search_target(&buf[..n]) else {
                continue;
            };
            let Some(st) = answer_for(&st, &self.settings.uuid) else {
                continue;
            };
            let Some(ip) = local_ip_for(from) else {
                log::debug!("SSDP: no route back to {from}");
                continue;
            };
            let reply = search_reply(&st, &self.settings, ip);
            log::debug!("SSDP: {from} searched {st}; answering");
            if let Err(err) = socket.send_to(reply.as_bytes(), from) {
                log::debug!("SSDP: answering {from}: {err}");
            }
        }
    }

    fn serve(&self, mut request: Request) {
        // Some phones join Application-URL and the app name with a slash.
        let path = squeeze_slashes(request.url().split('?').next().unwrap_or(""));
        let local = request.remote_addr().copied().and_then(local_ip_for);
        let base = format!("http://{}:{}", host(local), self.settings.port);
        let response = match (request.method(), path.trim_end_matches('/')) {
            (Method::Get, "/ssdp/device-desc.xml") => xml(device_description(&self.settings, &base))
                .with_header(header("Application-URL", &format!("{base}/apps/"))),
            (Method::Get, "/apps") => Response::from_string("").with_status_code(204),
            (Method::Get, p) if p == format!("/apps/{YOUTUBE}") => {
                xml(app_description(*self.state.lock().unwrap()))
            }
            (Method::Post, p) if p == format!("/apps/{YOUTUBE}") => {
                let mut body = String::new();
                let _ = request.as_reader().take(4096).read_to_string(&mut body);
                let form = parse_form(&body);
                log::info!(
                    "YouTube cast: launch from {} (keys: {})",
                    request.remote_addr().map_or("?".into(), |a| a.ip().to_string()),
                    form.keys().cloned().collect::<Vec<_>>().join(",")
                );
                match (self.on_launch)(form) {
                    Ok(()) => {
                        let was = std::mem::replace(&mut *self.state.lock().unwrap(), AppState::Running);
                        Response::from_string("")
                            .with_status_code(if was == AppState::Stopped { 201 } else { 200 })
                            .with_header(header("Location", &format!("{base}/apps/{YOUTUBE}/run")))
                    }
                    Err(err) => {
                        log::warn!("YouTube cast: launch failed: {err}");
                        Response::from_string("").with_status_code(503)
                    }
                }
            }
            (Method::Delete, _) => Response::from_string("").with_status_code(405),
            _ => Response::from_string("").with_status_code(404),
        };
        let _ = request.respond(response);
    }
}

/// The ST of an M-SEARCH, if `packet` is one.
fn search_target(packet: &[u8]) -> Option<String> {
    let text = std::str::from_utf8(packet).ok()?;
    let mut lines = text.split("\r\n");
    if !lines.next()?.starts_with("M-SEARCH ") {
        return None;
    }
    lines.find_map(|line| {
        let (key, value) = line.split_once(':')?;
        key.trim().eq_ignore_ascii_case("ST").then(|| value.trim().to_owned())
    })
}

/// The ST to answer a search for `st` with, if it is one Orbit has.
fn answer_for(st: &str, uuid: &str) -> Option<String> {
    match st {
        DIAL_SERVICE | DIAL_DEVICE | "upnp:rootdevice" => Some(st.to_owned()),
        "ssdp:all" => Some(DIAL_SERVICE.to_owned()),
        _ if st == format!("uuid:{uuid}") => Some(st.to_owned()),
        _ => None,
    }
}

fn search_reply(st: &str, settings: &Settings, ip: IpAddr) -> String {
    format!(
        "HTTP/1.1 200 OK\r\n\
         CACHE-CONTROL: max-age=1800\r\n\
         EXT:\r\n\
         LOCATION: http://{ip}:{port}/ssdp/device-desc.xml\r\n\
         SERVER: Linux UPnP/1.1 nexus-orbit/{version}\r\n\
         ST: {st}\r\n\
         USN: uuid:{uuid}::{st}\r\n\
         BOOTID.UPNP.ORG: 1\r\n\
         CONFIGID.UPNP.ORG: 1\r\n\
         \r\n",
        port = settings.port,
        version = env!("CARGO_PKG_VERSION"),
        uuid = settings.uuid,
    )
}

/// The address the phone reaches us at: the one the kernel would send
/// from (connecting a UDP socket sends nothing).
fn local_ip_for(peer: SocketAddr) -> Option<IpAddr> {
    let probe = UdpSocket::bind(("0.0.0.0", 0)).ok()?;
    probe.connect(peer).ok()?;
    Some(probe.local_addr().ok()?.ip())
}

fn host(ip: Option<IpAddr>) -> String {
    match ip {
        Some(IpAddr::V6(v6)) => match v6.to_ipv4_mapped() {
            Some(v4) => v4.to_string(),
            None => format!("[{v6}]"),
        },
        Some(ip) => ip.to_string(),
        None => "127.0.0.1".into(),
    }
}

fn device_description(settings: &Settings, base: &str) -> String {
    format!(
        r#"<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <URLBase>{base}</URLBase>
  <device>
    <deviceType>{DIAL_DEVICE}</deviceType>
    <friendlyName>{name}</friendlyName>
    <manufacturer>Nexus</manufacturer>
    <modelName>Orbit</modelName>
    <UDN>uuid:{uuid}</UDN>
    <serviceList>
      <service>
        <serviceType>{DIAL_SERVICE}</serviceType>
        <serviceId>urn:dial-multiscreen-org:serviceId:dial</serviceId>
        <controlURL>/ssdp/notfound</controlURL>
        <eventSubURL>/ssdp/notfound</eventSubURL>
        <SCPDURL>/ssdp/notfound</SCPDURL>
      </service>
    </serviceList>
  </device>
</root>
"#,
        name = escape(&settings.name),
        uuid = settings.uuid,
    )
}

fn app_description(state: AppState) -> String {
    let (state, link) = match state {
        AppState::Stopped => ("stopped", ""),
        AppState::Running => ("running", "\n  <link rel=\"run\" href=\"run\"/>"),
    };
    format!(
        r#"<?xml version="1.0" encoding="UTF-8"?>
<service xmlns="urn:dial-multiscreen-org:schemas:dial" dialVer="1.7">
  <name>{YOUTUBE}</name>
  <options allowStop="false"/>
  <state>{state}</state>{link}
</service>
"#
    )
}

fn xml(body: String) -> Response<io::Cursor<Vec<u8>>> {
    Response::from_string(body).with_header(header("Content-Type", "application/xml"))
}

fn header(name: &str, value: &str) -> Header {
    Header::from_bytes(name.as_bytes(), value.as_bytes()).expect("a valid header")
}

fn escape(text: &str) -> String {
    text.replace('&', "&amp;").replace('<', "&lt;").replace('>', "&gt;")
}

fn squeeze_slashes(path: &str) -> String {
    let mut out = String::with_capacity(path.len());
    for c in path.chars() {
        if !(c == '/' && out.ends_with('/')) {
            out.push(c);
        }
    }
    out
}

/// `a=1&b=x%20y` into a map (application/x-www-form-urlencoded).
pub fn parse_form(body: &str) -> HashMap<String, String> {
    body.trim()
        .split('&')
        .filter(|pair| !pair.is_empty())
        .map(|pair| {
            let (k, v) = pair.split_once('=').unwrap_or((pair, ""));
            (decode(k), decode(v))
        })
        .collect()
}

fn decode(text: &str) -> String {
    let bytes = text.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    let hex = |b: u8| (b as char).to_digit(16).map(|d| d as u8);
    while i < bytes.len() {
        match bytes[i] {
            b'+' => out.push(b' '),
            b'%' => match (bytes.get(i + 1).and_then(|&b| hex(b)), bytes.get(i + 2).and_then(|&b| hex(b))) {
                (Some(hi), Some(lo)) => {
                    out.push(hi << 4 | lo);
                    i += 2;
                }
                _ => out.push(b'%'),
            },
            b => out.push(b),
        }
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

/// A stable UUID made from `seed` (FNV-1a, shaped as a version 4 UUID).
pub fn uuid_from(seed: &str) -> String {
    let mut bytes = [0u8; 16];
    for (half, salt) in [(0usize, 0u64), (8, 0x9e37_79b9_7f4a_7c15)] {
        let mut h: u64 = 0xcbf2_9ce4_8422_2325 ^ salt;
        for b in seed.bytes() {
            h ^= u64::from(b);
            h = h.wrapping_mul(0x0000_0100_0000_01b3);
        }
        bytes[half..half + 8].copy_from_slice(&h.to_be_bytes());
    }
    bytes[6] = (bytes[6] & 0x0f) | 0x40;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    let hex: String = bytes.iter().map(|b| format!("{b:02x}")).collect();
    format!("{}-{}-{}-{}-{}", &hex[0..8], &hex[8..12], &hex[12..16], &hex[16..20], &hex[20..32])
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_the_search_target() {
        let search = b"M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: urn:dial-multiscreen-org:service:dial:1\r\n\r\n";
        assert_eq!(search_target(search).as_deref(), Some(DIAL_SERVICE));
        assert_eq!(search_target(b"NOTIFY * HTTP/1.1\r\nNT: x\r\n\r\n"), None);
    }

    #[test]
    fn answers_only_what_it_is() {
        assert_eq!(answer_for(DIAL_SERVICE, "u").as_deref(), Some(DIAL_SERVICE));
        assert_eq!(answer_for("ssdp:all", "u").as_deref(), Some(DIAL_SERVICE));
        assert_eq!(answer_for("uuid:u", "u").as_deref(), Some("uuid:u"));
        assert_eq!(answer_for("urn:schemas-upnp-org:device:InternetGatewayDevice:1", "u"), None);
    }

    #[test]
    fn decodes_the_launch_form() {
        let form = parse_form("pairingCode=ab-12%2F3&theme=cl&v=2&x+y=a+b");
        assert_eq!(form["pairingCode"], "ab-12/3");
        assert_eq!(form["theme"], "cl");
        assert_eq!(form["x y"], "a b");
        assert_eq!(parse_form("bad=%zz&end=%4")["bad"], "%zz");
    }

    #[test]
    fn uuid_is_stable_and_shaped() {
        let a = uuid_from("pi-orbit");
        assert_eq!(a, uuid_from("pi-orbit"));
        assert_ne!(a, uuid_from("other"));
        assert_eq!(a.len(), 36);
        assert_eq!(&a[14..15], "4");
    }

    #[test]
    fn squeezes_slashes() {
        assert_eq!(squeeze_slashes("//apps//YouTube"), "/apps/YouTube");
    }
}
