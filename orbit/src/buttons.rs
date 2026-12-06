//! The Bluetooth speaker's media buttons.
//!
//! While a speaker is connected, BlueZ turns the AVRCP commands it sends
//! into key presses on an input device named "<speaker> (AVRCP)". A thread
//! reads them and hands them to the hub thread, which sends them on as
//! `music_action`s, so the hub and everything showing its music follow.
//! The volume buttons send no keys: they change AVRCP absolute volume,
//! which `volume` reads.

use crate::log;
use std::fs::{self, File};
use std::io::{self, Read};
use std::sync::mpsc::{self, Receiver, Sender};
use std::thread;
use std::time::Duration;

/// Looking for the device again after it went away (or wasn't there).
const RESCAN: Duration = Duration::from_secs(2);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Button {
    /// Play, pause or play/pause. Speakers send play or pause from their
    /// own idea of the state, which can be wrong, so any of them toggles.
    Toggle,
    Next,
    Previous,
}

impl Button {
    pub fn action(self) -> &'static str {
        match self {
            Button::Toggle => "toggle",
            Button::Next => "next",
            Button::Previous => "previous",
        }
    }
}

/// Starts the reading thread; presses come out of the receiver.
pub fn start() -> Receiver<Button> {
    let (tx, rx) = mpsc::channel();
    thread::Builder::new()
        .name("buttons".into())
        .spawn(move || watch(tx))
        .expect("spawn the buttons thread");
    rx
}

fn watch(tx: Sender<Button>) {
    let mut missing_logged = false;
    loop {
        match find_device() {
            Some((name, path)) => match File::open(&path) {
                Ok(file) => {
                    log::info!("speaker buttons: {name}");
                    missing_logged = false;
                    if let Err(err) = read_keys(file, &tx) {
                        log::info!("speaker buttons: {name} gone ({err})");
                    }
                }
                Err(err) => {
                    if !missing_logged {
                        log::warn!("speaker buttons: can't open {path}: {err}");
                        missing_logged = true;
                    }
                }
            },
            None => missing_logged = false,
        }
        thread::sleep(RESCAN);
    }
}

/// The AVRCP input device: its name and /dev/input path.
fn find_device() -> Option<(String, String)> {
    let listing = fs::read_to_string("/proc/bus/input/devices").ok()?;
    parse_devices(&listing)
}

/// Picks the first "... (AVRCP)" device from /proc/bus/input/devices.
fn parse_devices(listing: &str) -> Option<(String, String)> {
    for block in listing.split("\n\n") {
        let mut name = None;
        let mut event = None;
        for line in block.lines() {
            if let Some(rest) = line.strip_prefix("N: Name=") {
                name = Some(rest.trim_matches('"').to_owned());
            } else if let Some(rest) = line.strip_prefix("H: Handlers=") {
                event = rest.split_whitespace().find(|h| h.starts_with("event")).map(str::to_owned);
            }
        }
        if let (Some(name), Some(event)) = (name, event) {
            if name.ends_with("(AVRCP)") {
                return Some((name, format!("/dev/input/{event}")));
            }
        }
    }
    None
}

// struct input_event: a timeval (two longs), then u16 type, u16 code, i32 value.
const LONG: usize = std::mem::size_of::<std::ffi::c_long>();
const EVENT_SIZE: usize = 2 * LONG + 8;
const EV_KEY: u16 = 1;

fn read_keys(mut file: File, tx: &Sender<Button>) -> io::Result<()> {
    let mut buf = [0u8; EVENT_SIZE];
    loop {
        file.read_exact(&mut buf)?;
        let Some(button) = parse_event(&buf) else {
            continue;
        };
        log::info!("speaker button: {}", button.action());
        // The receiver lives as long as Orbit: a failed send can't happen.
        let _ = tx.send(button);
    }
}

/// A key press (not its release or repeat) that means something here.
fn parse_event(buf: &[u8; EVENT_SIZE]) -> Option<Button> {
    let at = 2 * LONG;
    let kind = u16::from_ne_bytes([buf[at], buf[at + 1]]);
    let code = u16::from_ne_bytes([buf[at + 2], buf[at + 3]]);
    let value = i32::from_ne_bytes(buf[at + 4..at + 8].try_into().unwrap());
    if kind != EV_KEY || value != 1 {
        return None;
    }
    match code {
        // KEY_PLAYCD, KEY_PAUSECD, KEY_PLAYPAUSE
        200 | 201 | 164 => Some(Button::Toggle),
        163 => Some(Button::Next),     // KEY_NEXTSONG
        165 => Some(Button::Previous), // KEY_PREVIOUSSONG
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const DEVICES: &str = "I: Bus=0019 Vendor=0000 Product=0000 Version=0000
N: Name=\"vc4-hdmi\"
H: Handlers=kbd event1

I: Bus=0005 Vendor=0000 Product=0000 Version=0000
N: Name=\"Tribit StormBox 2 (AVRCP)\"
P: Phys=b8:27:eb:00:00:00
H: Handlers=kbd event0
";

    #[test]
    fn finds_the_avrcp_device() {
        assert_eq!(
            parse_devices(DEVICES),
            Some(("Tribit StormBox 2 (AVRCP)".into(), "/dev/input/event0".into()))
        );
        assert_eq!(parse_devices("N: Name=\"vc4-hdmi\"\nH: Handlers=event1\n"), None);
    }

    fn event(kind: u16, code: u16, value: i32) -> [u8; EVENT_SIZE] {
        let mut buf = [0u8; EVENT_SIZE];
        let at = 2 * LONG;
        buf[at..at + 2].copy_from_slice(&kind.to_ne_bytes());
        buf[at + 2..at + 4].copy_from_slice(&code.to_ne_bytes());
        buf[at + 4..at + 8].copy_from_slice(&value.to_ne_bytes());
        buf
    }

    #[test]
    fn presses_become_buttons() {
        assert_eq!(parse_event(&event(EV_KEY, 200, 1)), Some(Button::Toggle));
        assert_eq!(parse_event(&event(EV_KEY, 201, 1)), Some(Button::Toggle));
        assert_eq!(parse_event(&event(EV_KEY, 163, 1)), Some(Button::Next));
        // Releases, repeats, sync events and other keys are ignored.
        assert_eq!(parse_event(&event(EV_KEY, 200, 0)), None);
        assert_eq!(parse_event(&event(EV_KEY, 200, 2)), None);
        assert_eq!(parse_event(&event(0, 0, 0)), None);
        assert_eq!(parse_event(&event(EV_KEY, 115, 1)), None);
    }
}
