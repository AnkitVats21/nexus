//! BlueZ through `bluetoothctl`: which speaker is connected (Orbit joins the
//! hub only while one is), and scan / pair / connect / forget for the
//! dashboard's Bluetooth card (the API in `bluetooth_api`).
//!
//! Every call is a short non-interactive run, so nothing stays registered
//! with BlueZ when Orbit stops.

use crate::{log, process};
use serde::Serialize;
use std::io;
use std::sync::mpsc::{Receiver, RecvTimeoutError};
use std::sync::Mutex;
use std::time::{Duration, Instant};

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
pub struct Device {
    pub mac: String,
    pub name: String,
    pub paired: bool,
    pub trusted: bool,
    pub connected: bool,
    /// An A2DP sink: a speaker or headphones.
    pub audio: bool,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub icon: String,
    #[serde(skip_serializing_if = "is_zero")]
    pub rssi: i32,
}

fn is_zero(n: &i32) -> bool {
    *n == 0
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
pub struct Adapter {
    pub mac: String,
    pub powered: bool,
    pub discovering: bool,
}

/// How long a chosen speaker wins while it is not connected yet (pairing
/// and connecting take seconds); once connected it wins until it goes.
const PREFER_FOR: Duration = Duration::from_secs(120);

#[derive(Default)]
pub struct Ctl {
    /// Keep at most one speaker connected, so the one Orbit is named after
    /// is the one the music plays on.
    pub one_speaker: bool,
    preferred: Mutex<Option<(String, Instant)>>,
}

pub fn valid_mac(s: &str) -> bool {
    let parts: Vec<_> = s.split(':').collect();
    parts.len() == 6
        && parts
            .iter()
            .all(|p| p.len() == 2 && p.bytes().all(|b| b.is_ascii_digit() || (b'A'..=b'F').contains(&b)))
}

impl Ctl {
    pub fn new(one_speaker: bool) -> Self {
        Ctl {
            one_speaker,
            ..Default::default()
        }
    }

    /// The speaker the user chose (connect or pair): with `one_speaker`,
    /// the watch keeps it and lets the others go.
    pub fn prefer(&self, mac: &str) {
        *self.preferred.lock().unwrap() = Some((mac.to_owned(), Instant::now()));
    }

    /// Runs bluetoothctl. Running out of time is not an error: commands
    /// like `pair` are checked afterwards with `info`.
    fn run(&self, limit: Duration, args: &[&str]) -> io::Result<String> {
        match process::run("bluetoothctl", args, limit) {
            Ok(out) => Ok(strip_ansi(&out)),
            Err(err) if err.kind() == io::ErrorKind::TimedOut => Ok(String::new()),
            Err(err) => Err(io::Error::other(strip_ansi(&err.to_string()))),
        }
    }

    pub fn adapter(&self) -> io::Result<Adapter> {
        Ok(parse_adapter(&self.run(Duration::from_secs(5), &["show"])?))
    }

    /// The devices BlueZ knows. `filter`: "", "Paired" or "Connected".
    pub fn devices(&self, filter: &str) -> io::Result<Vec<Device>> {
        let mut args = vec!["devices"];
        if !filter.is_empty() {
            args.push(filter);
        }
        let listing = self.run(Duration::from_secs(5), &args)?;
        Ok(parse_device_list(&listing)
            .into_iter()
            .filter_map(|(mac, _)| {
                let info = self.run(Duration::from_secs(5), &["info", &mac]).ok()?;
                Some(parse_info(&mac, &info)) // gone meanwhile: skipped
            })
            .collect())
    }

    fn connected_sinks(&self) -> io::Result<Vec<Device>> {
        Ok(self
            .devices("Connected")?
            .into_iter()
            .filter(|d| d.connected && d.audio)
            .collect())
    }

    /// The first connected audio sink, if any.
    pub fn connected_sink(&self) -> io::Result<Option<Device>> {
        Ok(self.connected_sinks()?.into_iter().next())
    }

    /// The speaker to keep: the one the user chose, else the one in use,
    /// else the first. A trusted speaker switched on and reconnecting by
    /// itself does not take over.
    fn pick(&self, sinks: &[Device], current: Option<&Device>) -> Option<Device> {
        let mut preferred = self.preferred.lock().unwrap();
        if let Some((mac, at)) = preferred.as_ref() {
            if !sinks.iter().any(|d| &d.mac == mac) && at.elapsed() > PREFER_FOR {
                *preferred = None;
            }
        }
        let wanted = [preferred.as_ref().map(|p| p.0.as_str()), current.map(|d| d.mac.as_str())];
        let keep = wanted
            .into_iter()
            .flatten()
            .find_map(|mac| sinks.iter().find(|d| d.mac == mac))
            .or(sinks.first())
            .cloned();
        keep
    }

    /// Discovers devices for `time` (BR/EDR only: speakers play A2DP over
    /// classic Bluetooth). Blocks until done.
    pub fn scan(&self, time: Duration) -> io::Result<()> {
        let secs = time.as_secs().to_string();
        self.run(time + Duration::from_secs(10), &["--timeout", &secs, "scan", "bredr"])?;
        Ok(())
    }

    /// Pairs, trusts (so it may reconnect by itself) and connects. Speakers
    /// pair without a PIN.
    pub fn pair(&self, mac: &str) -> io::Result<()> {
        self.run(Duration::from_secs(5), &["pairable", "on"])?;
        let out = self.run(
            Duration::from_secs(40),
            &["--agent", "NoInputNoOutput", "--timeout", "30", "pair", mac],
        )?;
        if !self.info(mac).paired {
            return Err(io::Error::other(format!("pairing failed: {}", last_line(&out))));
        }
        self.run(Duration::from_secs(10), &["trust", mac])?;
        self.connect(mac)
    }

    pub fn connect(&self, mac: &str) -> io::Result<()> {
        let out = self.run(Duration::from_secs(30), &["--timeout", "20", "connect", mac])?;
        if !self.info(mac).connected {
            return Err(io::Error::other(format!("could not connect: {}", last_line(&out))));
        }
        Ok(())
    }

    pub fn disconnect(&self, mac: &str) -> io::Result<()> {
        self.run(Duration::from_secs(15), &["disconnect", mac]).map(drop)
    }

    /// Forgets (unpairs) a device.
    pub fn remove(&self, mac: &str) -> io::Result<()> {
        self.run(Duration::from_secs(15), &["remove", mac]).map(drop)
    }

    pub fn power(&self, on: bool) -> io::Result<()> {
        let state = if on { "on" } else { "off" };
        self.run(Duration::from_secs(10), &["power", state]).map(drop)
    }

    fn info(&self, mac: &str) -> Device {
        let info = self.run(Duration::from_secs(5), &["info", mac]).unwrap_or_default();
        parse_info(mac, &info)
    }

    /// Polls for a connected speaker every `every` (or at once on a poke)
    /// and calls `changed` when it changes: `Some` when one connects or
    /// another takes over, `None` when it goes. The first poll always
    /// reports. With `one_speaker` it disconnects every other sink. Returns
    /// when the poke channel closes.
    pub fn watch(&self, every: Duration, poke: Receiver<()>, mut changed: impl FnMut(Option<Device>)) {
        let mut current: Option<Device> = None;
        let mut first = true;
        loop {
            match self.connected_sinks() {
                Ok(sinks) => {
                    let keep = self.pick(&sinks, current.as_ref());
                    if self.one_speaker {
                        for other in sinks.iter().filter(|d| Some(&d.mac) != keep.as_ref().map(|k| &k.mac)) {
                            log::info!("one speaker at a time: disconnecting {}", other.name);
                            if let Err(err) = self.disconnect(&other.mac) {
                                log::warn!("could not disconnect {}: {err}", other.name);
                            }
                        }
                    }
                    let mac = |d: &Option<Device>| d.as_ref().map(|d| d.mac.clone());
                    if first || mac(&keep) != mac(&current) {
                        first = false;
                        current = keep.clone();
                        changed(keep);
                    }
                }
                Err(err) => log::debug!("bluetooth poll failed: {err}"),
            }
            match poke.recv_timeout(every) {
                Ok(()) | Err(RecvTimeoutError::Timeout) => {}
                Err(RecvTimeoutError::Disconnected) => return,
            }
        }
    }
}

fn strip_ansi(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    let mut chars = s.chars().peekable();
    while let Some(c) = chars.next() {
        match c {
            '\x1b' if chars.peek() == Some(&'[') => {
                chars.next();
                // Parameters, then one letter.
                for c in chars.by_ref() {
                    if c.is_ascii_alphabetic() {
                        break;
                    }
                }
            }
            '\x01' | '\x02' => {}
            c => out.push(c),
        }
    }
    out
}

fn last_line(s: &str) -> &str {
    s.trim().lines().last().unwrap_or("").trim()
}

fn parse_adapter(out: &str) -> Adapter {
    let mut adapter = Adapter::default();
    for line in out.lines().map(str::trim) {
        if let Some(rest) = line.strip_prefix("Controller ") {
            adapter.mac = rest.split_whitespace().next().unwrap_or("").to_owned();
        }
        match line.split_once(": ") {
            Some(("Powered", v)) => adapter.powered = v == "yes",
            Some(("Discovering", v)) => adapter.discovering = v == "yes",
            _ => {}
        }
    }
    adapter
}

/// "Device <mac> <name>" lines, as (mac, name).
fn parse_device_list(out: &str) -> Vec<(String, String)> {
    out.lines()
        .filter_map(|line| {
            let mut fields = line.trim().splitn(3, ' ');
            if fields.next()? != "Device" {
                return None;
            }
            let mac = fields.next().filter(|m| valid_mac(m))?;
            Some((mac.to_owned(), fields.next().unwrap_or("").to_owned()))
        })
        .collect()
}

/// `bluetoothctl info <mac>`.
fn parse_info(mac: &str, out: &str) -> Device {
    let mut d = Device {
        mac: mac.to_owned(),
        ..Default::default()
    };
    let mut name = String::new();
    for line in out.lines() {
        let Some((key, value)) = line.trim().split_once(": ") else {
            continue;
        };
        match key {
            "Name" => name = value.to_owned(),
            "Alias" => d.name = value.to_owned(),
            "Paired" => d.paired = value == "yes",
            "Trusted" => d.trusted = value == "yes",
            "Connected" => d.connected = value == "yes",
            "Icon" => {
                d.icon = value.to_owned();
                d.audio |= value.starts_with("audio-");
            }
            // "0x00240404 (2360324)": before pairing a device may list no
            // UUIDs, but its class says what it is.
            "Class" => {
                let hex = value.split_whitespace().next().unwrap_or("");
                if let Ok(class) = u32::from_str_radix(hex.trim_start_matches("0x"), 16) {
                    d.audio |= audio_class(class);
                }
            }
            "UUID" => d.audio |= value.starts_with("Audio Sink") || value.contains("0000110b-"),
            // "0xffffffc4 (-60)" or "-60"
            "RSSI" => {
                let n = value.split_once('(').map_or(value, |(_, rest)| rest.trim_end_matches(')'));
                d.rssi = n.trim().parse().unwrap_or(0);
            }
            _ => {}
        }
    }
    if d.name.is_empty() {
        d.name = name;
    }
    d
}

/// A Class of Device that plays audio: major class Audio/Video with a
/// speaker-like minor class (headset, hands-free, loudspeaker, headphones,
/// portable, car, HiFi). Microphones and cameras are left out.
fn audio_class(class: u32) -> bool {
    (class >> 8) & 0x1f == 0x04 && matches!((class >> 2) & 0x3f, 0x01 | 0x02 | 0x05..=0x08 | 0x0a)
}

#[cfg(test)]
mod tests {
    use super::*;

    const INFO: &str = "Device 11:22:33:44:55:66 (public)\n\tName: JBL Flip 5\n\tAlias: Flip\n\tClass: 0x00240414 (2360340)\n\tIcon: audio-card\n\tPaired: yes\n\tTrusted: yes\n\tConnected: yes\n\tUUID: Audio Sink                (0000110b-0000-1000-8000-00805f9b34fb)\n\tRSSI: 0xffffffc4 (-60)\n";

    #[test]
    fn reads_device_info() {
        let d = parse_info("11:22:33:44:55:66", INFO);
        assert_eq!(d.name, "Flip");
        assert!(d.paired && d.trusted && d.connected && d.audio);
        assert_eq!(d.rssi, -60);
        assert_eq!(d.icon, "audio-card");
    }

    #[test]
    fn reads_lists_and_adapter() {
        let list = "Device 11:22:33:44:55:66 JBL Flip 5\nDevice nope x\nController AA:BB:CC:DD:EE:FF pi\n";
        assert_eq!(parse_device_list(list), vec![("11:22:33:44:55:66".into(), "JBL Flip 5".into())]);
        let a = parse_adapter("Controller AA:BB:CC:DD:EE:FF (public)\n\tPowered: yes\n\tDiscovering: no\n");
        assert_eq!(a.mac, "AA:BB:CC:DD:EE:FF");
        assert!(a.powered && !a.discovering);
    }

    #[test]
    fn strips_colours() {
        assert_eq!(strip_ansi("\x1b[0;94m[bluetooth]\x1b[0m# \x01ok\x02"), "[bluetooth]# ok");
    }

    #[test]
    fn checks_macs_and_classes() {
        assert!(valid_mac("11:22:33:44:55:AA"));
        assert!(!valid_mac("11:22:33:44:55:aa"));
        assert!(!valid_mac("11:22:33:44:55"));
        assert!(audio_class(0x240414)); // loudspeaker
        assert!(!audio_class(0x240410)); // microphone
    }

    #[test]
    fn keeps_the_chosen_then_the_current_speaker() {
        let dev = |mac: &str| Device {
            mac: mac.into(),
            ..Default::default()
        };
        let ctl = Ctl::new(true);
        let sinks = [dev("A"), dev("B")];
        assert_eq!(ctl.pick(&sinks, None).unwrap().mac, "A");
        assert_eq!(ctl.pick(&sinks, Some(&dev("B"))).unwrap().mac, "B");
        ctl.prefer("A");
        assert_eq!(ctl.pick(&sinks, Some(&dev("B"))).unwrap().mac, "A");
        assert_eq!(ctl.pick(&[], None), None);
    }
}
