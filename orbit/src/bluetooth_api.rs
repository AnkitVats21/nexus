//! The dashboard's Bluetooth card, served through the hub's /hub/bluetooth
//! proxy (Orbit listens on localhost only):
//!
//! ```text
//! GET  /bluetooth             adapter, devices, the action running, its last error
//! POST /bluetooth/scan        {"seconds": 20} discovery (5-60 s)
//! POST /bluetooth/pair        {"mac"} pair, trust, connect
//! POST /bluetooth/connect     {"mac"}
//! POST /bluetooth/disconnect  {"mac"}
//! POST /bluetooth/remove      {"mac"} forget it
//! POST /bluetooth/power       {"on": true}
//! ```
//!
//!
//! And, local only (shairport-sync's hooks, `pi/airplay-hook`):
//!
//! ```text
//! GET  /airplay        {"playing": true}
//! POST /airplay/start  AirPlay is about to play: the song here pauses
//! POST /airplay/end
//! ```
//!
//! Scan, pair and connect take seconds: they run in the background, one at
//! a time (409 while one runs), and GET shows "busy" until they finish.

use crate::airplay::AirPlay;
use crate::bluetooth::{valid_mac, Ctl, Device};
use crate::log;
use serde::Deserialize;
use serde_json::{json, Value};
use std::io::{self, Read};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;
use tiny_http::{Header, Method, Request, Response, Server};

pub struct Api {
    pub ctl: Arc<Ctl>,
    /// The speaker Orbit plays on, for the card.
    pub active: Arc<Mutex<Option<Device>>>,
    pub airplay: Arc<AirPlay>,
    jobs: Mutex<Jobs>,
}

#[derive(Default)]
struct Jobs {
    busy: String,
    last_error: String,
}

#[derive(Deserialize, Default)]
struct Body {
    #[serde(default)]
    mac: String,
    #[serde(default)]
    seconds: u64,
    on: Option<bool>,
}

impl Api {
    /// Serves on `addr` from a thread of its own.
    pub fn serve(
        addr: &str,
        ctl: Arc<Ctl>,
        active: Arc<Mutex<Option<Device>>>,
        airplay: Arc<AirPlay>,
    ) -> io::Result<()> {
        let server = Server::http(addr).map_err(io::Error::other)?;
        let api = Arc::new(Api {
            ctl,
            active,
            airplay,
            jobs: Mutex::default(),
        });
        log::info!("Bluetooth API on {addr}");
        thread::Builder::new().name("bluetooth-api".into()).spawn(move || {
            for request in server.incoming_requests() {
                // GET runs bluetoothctl for seconds: one thread each.
                let api = api.clone();
                thread::spawn(move || api.answer(request));
            }
        })?;
        Ok(())
    }

    fn answer(self: Arc<Self>, mut request: Request) {
        let path = request.url().split('?').next().unwrap_or("").to_owned();
        let (code, body) = match (request.method(), path.as_str()) {
            (Method::Get, "/bluetooth") => self.status(),
            (Method::Get, "/airplay") => (200, json!({"playing": self.airplay.playing()})),
            (Method::Post, "/airplay/start") => {
                self.airplay.started();
                (200, json!({"status": "ok"}))
            }
            (Method::Post, "/airplay/end") => {
                self.airplay.ended();
                (200, json!({"status": "ok"}))
            }
            (Method::Post, path) => match path.strip_prefix("/bluetooth/") {
                Some(action) => {
                    let mut raw = Vec::new();
                    let read = request.as_reader().take(4096).read_to_end(&mut raw);
                    match read {
                        Ok(_) => self.action(action, &raw),
                        Err(_) => fail(400, "bad body"),
                    }
                }
                None => fail(404, "not found"),
            },
            _ => fail(404, "not found"),
        };
        let header = Header::from_bytes("Content-Type", "application/json").expect("valid header");
        let response = Response::from_string(body.to_string())
            .with_status_code(code)
            .with_header(header);
        let _ = request.respond(response);
    }

    fn status(&self) -> (u16, Value) {
        let adapter = match self.ctl.adapter() {
            Ok(a) => a,
            Err(err) => return fail(503, &format!("no Bluetooth adapter: {err}")),
        };
        let devices = match self.ctl.devices("") {
            Ok(d) => d,
            Err(err) => return fail(503, &err.to_string()),
        };
        let jobs = self.jobs.lock().unwrap();
        let mut body = json!({
            "status": "ok", "adapter": adapter, "devices": devices,
            "busy": jobs.busy, "last_error": jobs.last_error,
        });
        if let Some(active) = self.active.lock().unwrap().as_ref() {
            body["active"] = json!(active);
        }
        (200, body)
    }

    fn action(self: &Arc<Self>, action: &str, raw: &[u8]) -> (u16, Value) {
        let body: Body = match serde_json::from_slice(raw) {
            Ok(body) => body,
            Err(_) if action == "scan" => Body::default(),
            Err(_) => return fail(400, "bad JSON"),
        };
        let mac = body.mac.trim().to_ascii_uppercase();
        let ctl = self.ctl.clone();
        let (label, job): (String, Box<dyn FnOnce() -> io::Result<()> + Send>) = match action {
            "scan" => {
                let secs = if body.seconds == 0 { 20 } else { body.seconds.clamp(5, 60) };
                ("scan".into(), Box::new(move || ctl.scan(Duration::from_secs(secs))))
            }
            "power" => match body.on {
                Some(on) => ("power".into(), Box::new(move || ctl.power(on))),
                None => return fail(400, r#"need "on""#),
            },
            "pair" | "connect" | "disconnect" | "remove" => {
                if !valid_mac(&mac) {
                    return fail(400, r#"need "mac" (AA:BB:CC:DD:EE:FF)"#);
                }
                let label = format!("{action} {mac}");
                let job: Box<dyn FnOnce() -> io::Result<()> + Send> = match action {
                    // The speaker chosen here takes over from the one in use.
                    "pair" => Box::new(move || {
                        ctl.prefer(&mac);
                        ctl.pair(&mac)
                    }),
                    "connect" => Box::new(move || {
                        ctl.prefer(&mac);
                        ctl.connect(&mac)
                    }),
                    "disconnect" => Box::new(move || ctl.disconnect(&mac)),
                    _ => Box::new(move || ctl.remove(&mac)),
                };
                (label, job)
            }
            _ => return fail(404, "not found"),
        };

        let mut jobs = self.jobs.lock().unwrap();
        if !jobs.busy.is_empty() {
            return fail(409, &format!("busy: {}", jobs.busy));
        }
        jobs.busy = label.clone();
        jobs.last_error.clear();
        drop(jobs);
        let api = self.clone();
        let running = label.clone();
        thread::spawn(move || {
            let result = job();
            let mut jobs = api.jobs.lock().unwrap();
            jobs.busy.clear();
            if let Err(err) = result {
                jobs.last_error = format!("{running}: {err}");
            }
        });
        (202, json!({"status": "started", "busy": label}))
    }
}

fn fail(code: u16, message: &str) -> (u16, Value) {
    (code, json!({"status": "error", "message": message}))
}
