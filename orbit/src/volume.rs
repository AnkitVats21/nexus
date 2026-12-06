//! The volume the hub sees and sets.
//!
//! On the Pi that is the Bluetooth speaker's own level, through bluez-alsa's
//! mixer (`amixer -D bluealsa`): bluealsa passes it to the speaker as AVRCP
//! absolute volume, so the speaker's buttons and the hub move together.
//! Elsewhere it is the player's software volume.

use crate::log;
use crate::player::Player;
use crate::process;
use std::collections::BTreeMap;
use std::io;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant};

pub trait Volume: Send + Sync {
    /// 0-100.
    fn get(&self) -> io::Result<u8>;
    fn set(&self, level: u8) -> io::Result<()>;
}

/// The player's own (software) volume.
pub struct Software(pub Arc<Player>);

impl Volume for Software {
    fn get(&self) -> io::Result<u8> {
        Ok(self.0.volume())
    }
    fn set(&self, level: u8) -> io::Result<()> {
        self.0.set_volume(level);
        Ok(())
    }
}

/// A Bluetooth speaker's level through bluez-alsa's ALSA mixer.
pub struct Amixer {
    pub device: String,
}

impl Amixer {
    pub fn available() -> bool {
        process::found("amixer")
    }

    fn run(&self, args: &[&str]) -> io::Result<String> {
        let mut all = vec!["-D", &self.device];
        all.extend_from_slice(args);
        process::run("amixer", &all, Duration::from_secs(3))
    }

    /// The speaker's control: bluealsa calls it "<speaker> A2DP".
    fn control(&self) -> io::Result<String> {
        pick_control(&self.run(&["scontrols"])?)
    }
}

impl Volume for Amixer {
    fn get(&self) -> io::Result<u8> {
        let control = self.control()?;
        parse_level(&self.run(&["sget", &control])?)
    }

    fn set(&self, level: u8) -> io::Result<()> {
        let level = level.min(100);
        let control = self.control()?;
        let switch = if level == 0 { "off" } else { "on" };
        self.run(&["-q", "sset", &control, &format!("{level}%"), switch])?;
        Ok(())
    }
}

/// From `amixer scontrols`: the A2DP control, else the only one.
fn pick_control(listing: &str) -> io::Result<String> {
    let mut all = Vec::new();
    for line in listing.lines() {
        // Simple mixer control 'JBL Flip 5 A2DP',0
        let Some(rest) = line.trim().strip_prefix("Simple mixer control '") else {
            continue;
        };
        let Some((name, index)) = rest.rsplit_once("',") else {
            continue;
        };
        let name = if index == "0" { name.to_owned() } else { format!("{name},{index}") };
        if name.ends_with("A2DP") {
            return Ok(name);
        }
        all.push(name);
    }
    match all.len() {
        1 => Ok(all.remove(0)),
        0 => Err(io::Error::other("amixer: no mixer control (is a speaker connected?)")),
        _ => Err(io::Error::other(format!("amixer: no A2DP control among {all:?}"))),
    }
}

/// From `amixer sget`: the first playback line's "[NN%]", 0 if "[off]".
fn parse_level(out: &str) -> io::Result<u8> {
    for line in out.lines().filter(|l| l.contains("Playback")) {
        let Some((_, rest)) = line.split_once('[') else { continue };
        let Some((percent, rest)) = rest.split_once("%]") else { continue };
        let Ok(level) = percent.parse::<u8>() else { continue };
        if rest.contains("[off]") {
            return Ok(0);
        }
        return Ok(level.min(100));
    }
    Err(io::Error::other(format!("amixer: no playback level in {:?}", out.trim())))
}

/// Keeps each speaker's last level in a file and puts it back when the
/// speaker comes up at 0.
///
/// Some speakers report an absolute volume of 0 when they connect. So for
/// `SETTLE` after the speaker connects a 0 is put back to the saved level,
/// and nothing read in that time is saved. A level the hub sets is always
/// saved, 0 too: a speaker turned all the way down stays down.
pub struct Remembered {
    inner: Box<dyn Volume>,
    path: PathBuf,
    speaker: String,
    since: Instant,
    file: Mutex<()>,
}

const SETTLE: Duration = Duration::from_secs(10);

impl Remembered {
    /// For the speaker (its MAC) that just connected. Starts putting its
    /// level back until `ended` is set or the settle time is over.
    pub fn begin(inner: Box<dyn Volume>, path: PathBuf, speaker: String, ended: Arc<AtomicBool>) -> Arc<Self> {
        let this = Arc::new(Remembered {
            inner,
            path,
            speaker,
            since: Instant::now(),
            file: Mutex::new(()),
        });
        if let Some(saved) = this.saved().filter(|&level| level > 0) {
            let this = this.clone();
            thread::spawn(move || {
                while this.since.elapsed() < SETTLE && !ended.load(Ordering::Relaxed) {
                    if matches!(this.inner.get(), Ok(0)) && this.inner.set(saved).is_ok() {
                        log::info!("speaker came up at 0: put its level back to {saved}");
                    }
                    thread::sleep(Duration::from_millis(500));
                }
            });
        }
        this
    }

    fn load(&self) -> BTreeMap<String, u8> {
        std::fs::read(&self.path)
            .ok()
            .and_then(|data| serde_json::from_slice(&data).ok())
            .unwrap_or_default()
    }

    fn saved(&self) -> Option<u8> {
        let _file = self.file.lock().unwrap();
        self.load().get(&self.speaker).copied()
    }

    fn save(&self, level: u8) {
        if self.speaker.is_empty() {
            return;
        }
        let _file = self.file.lock().unwrap();
        let mut levels = self.load();
        if levels.insert(self.speaker.clone(), level) == Some(level) {
            return;
        }
        let write = || -> io::Result<()> {
            if let Some(dir) = self.path.parent() {
                std::fs::create_dir_all(dir)?;
            }
            let tmp = self.path.with_extension("json.tmp");
            std::fs::write(&tmp, serde_json::to_vec(&levels)?)?;
            std::fs::rename(tmp, &self.path)
        };
        if let Err(err) = write() {
            log::warn!("could not save the speaker's level: {err}");
        }
    }
}

impl Volume for Remembered {
    /// Once settled, a changed level (the speaker's buttons) is saved.
    fn get(&self) -> io::Result<u8> {
        let level = self.inner.get()?;
        if self.since.elapsed() >= SETTLE {
            self.save(level);
        }
        Ok(level)
    }

    fn set(&self, level: u8) -> io::Result<()> {
        self.inner.set(level)?;
        self.save(level.min(100));
        Ok(())
    }
}

/// The speaker's own volume through bluez-alsa, remembered per speaker
/// (`speaker_volumes.json`, shared with the Go Orbit); else the player's.
pub fn speaker_volume(
    audio_device: &str,
    player: &Arc<Player>,
    mac: &str,
    state_dir: &Path,
    ended: Arc<AtomicBool>,
) -> Arc<dyn Volume> {
    if !audio_device.starts_with("bluealsa") || !Amixer::available() {
        return Arc::new(Software(player.clone()));
    }
    let amixer = Amixer {
        device: "bluealsa".into(),
    };
    log::info!("volume: the speaker's own, through amixer");
    Remembered::begin(
        Box::new(amixer),
        state_dir.join("speaker_volumes.json"),
        mac.to_owned(),
        ended,
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn picks_the_a2dp_control() {
        let listing = "Simple mixer control 'Master',0\nSimple mixer control 'JBL Flip 5 A2DP',0\n";
        assert_eq!(pick_control(listing).unwrap(), "JBL Flip 5 A2DP");
        assert_eq!(pick_control("Simple mixer control 'Only',1\n").unwrap(), "Only,1");
        assert!(pick_control("").is_err());
        assert!(pick_control("Simple mixer control 'A',0\nSimple mixer control 'B',0\n").is_err());
    }

    #[test]
    fn reads_the_level() {
        let out = "Simple mixer control 'X A2DP',0\n  Front Left: Playback 96 [76%] [on]\n  Front Right: Playback 96 [70%] [on]\n";
        assert_eq!(parse_level(out).unwrap(), 76);
        assert_eq!(parse_level("  Mono: Playback 0 [40%] [off]\n").unwrap(), 0);
        assert!(parse_level("nothing").is_err());
    }

    struct Fake(Mutex<u8>);
    impl Volume for Fake {
        fn get(&self) -> io::Result<u8> {
            Ok(*self.0.lock().unwrap())
        }
        fn set(&self, level: u8) -> io::Result<()> {
            *self.0.lock().unwrap() = level;
            Ok(())
        }
    }

    #[test]
    fn remembers_levels_per_speaker() {
        let dir = std::env::temp_dir().join(format!("orbit-volume-{}", std::process::id()));
        let path = dir.join("levels.json");
        let ended = Arc::new(AtomicBool::new(false));
        let first = Remembered::begin(Box::new(Fake(Mutex::new(50))), path.clone(), "AA".into(), ended.clone());
        first.set(30).unwrap();
        assert_eq!(first.saved(), Some(30));
        // The same speaker, back at 0: its level is put back.
        let fake = Box::new(Fake(Mutex::new(0)));
        let again = Remembered::begin(fake, path.clone(), "AA".into(), ended.clone());
        thread::sleep(Duration::from_millis(100));
        assert_eq!(again.inner.get().unwrap(), 30);
        ended.store(true, Ordering::Relaxed);
        let _ = std::fs::remove_dir_all(dir);
    }
}
