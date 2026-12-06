//! AirPlay (shairport-sync) and Orbit share the Bluetooth speaker: whoever
//! starts last has it (docs/plans/airplay-and-youtube-cast.md).
//!
//! shairport-sync's hooks (`pi/airplay-hook`) tell Orbit through the local
//! API when AirPlay starts, and Orbit pauses its song before AirPlay's audio
//! begins; and when it ends. Before Orbit plays again it pauses AirPlay over
//! D-Bus (the pause goes on to the phone) and drops the session, so the
//! next AirPlay play opens a new one and the hook runs again.

use crate::log;
use crate::process;
use std::sync::atomic::{AtomicBool, Ordering};
use std::thread;
use std::time::Duration;

type Action = Box<dyn Fn() + Send + Sync>;

pub struct AirPlay {
    /// AirPlay has the speaker.
    playing: AtomicBool,
    /// AirPlay started since the hub thread last looked: it marks its song
    /// paused, so a fresh URL or a reconnect doesn't start it again.
    yielded: AtomicBool,
    /// Pauses Orbit's player, from the API's thread.
    pause_orbit: Action,
    /// Stops AirPlay.
    stop_airplay: Action,
}

impl AirPlay {
    pub fn new(pause_orbit: impl Fn() + Send + Sync + 'static, stop_airplay: impl Fn() + Send + Sync + 'static) -> Self {
        AirPlay {
            playing: AtomicBool::new(false),
            yielded: AtomicBool::new(false),
            pause_orbit: Box::new(pause_orbit),
            stop_airplay: Box::new(stop_airplay),
        }
    }

    /// AirPlay is about to play: Orbit lets go of the speaker now.
    pub fn started(&self) {
        log::info!("AirPlay starts: pausing");
        self.playing.store(true, Ordering::SeqCst);
        self.yielded.store(true, Ordering::SeqCst);
        (self.pause_orbit)();
    }

    pub fn ended(&self) {
        if self.playing.swap(false, Ordering::SeqCst) {
            log::info!("AirPlay ended");
        }
    }

    pub fn playing(&self) -> bool {
        self.playing.load(Ordering::SeqCst)
    }

    /// Orbit is about to play: AirPlay stops first.
    pub(crate) fn claim(&self) {
        self.yielded.store(false, Ordering::SeqCst);
        if self.playing.swap(false, Ordering::SeqCst) {
            log::info!("playing here: stopping AirPlay");
            (self.stop_airplay)();
        }
    }

    /// Whether AirPlay started since the last call.
    pub(crate) fn take_yield(&self) -> bool {
        self.yielded.swap(false, Ordering::SeqCst)
    }
}

/// Pauses shairport-sync's sender (the phone stops) and drops the session.
pub fn stop_shairport() {
    const PAUSE: &str = "org.gnome.ShairportSync.RemoteControl.Pause";
    const DROP: &str = "org.gnome.ShairportSync.DropSession";
    for (i, method) in [PAUSE, DROP].into_iter().enumerate() {
        if i > 0 {
            // The pause goes to the phone over the network: let it arrive
            // before the session ends.
            thread::sleep(Duration::from_millis(300));
        }
        let args = [
            "--system",
            "--print-reply",
            "--reply-timeout=2000",
            "--dest=org.gnome.ShairportSync",
            "/org/gnome/ShairportSync",
            method,
        ];
        if let Err(err) = process::run("dbus-send", &args, Duration::from_secs(3)) {
            log::warn!("AirPlay: {method}: {err}");
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::AtomicUsize;
    use std::sync::Arc;

    fn counted() -> (AirPlay, Arc<AtomicUsize>, Arc<AtomicUsize>) {
        let (paused, stopped) = (Arc::new(AtomicUsize::new(0)), Arc::new(AtomicUsize::new(0)));
        let (p, s) = (paused.clone(), stopped.clone());
        let airplay = AirPlay::new(
            move || {
                p.fetch_add(1, Ordering::SeqCst);
            },
            move || {
                s.fetch_add(1, Ordering::SeqCst);
            },
        );
        (airplay, paused, stopped)
    }

    #[test]
    fn airplay_starting_pauses_orbit_once() {
        let (airplay, paused, stopped) = counted();
        airplay.started();
        assert!(airplay.playing());
        assert_eq!(paused.load(Ordering::SeqCst), 1);
        assert!(airplay.take_yield());
        assert!(!airplay.take_yield());
        assert_eq!(stopped.load(Ordering::SeqCst), 0);
    }

    #[test]
    fn orbit_playing_stops_airplay_only_while_it_plays() {
        let (airplay, _, stopped) = counted();
        airplay.claim();
        assert_eq!(stopped.load(Ordering::SeqCst), 0);
        airplay.started();
        airplay.claim();
        assert_eq!(stopped.load(Ordering::SeqCst), 1);
        assert!(!airplay.playing());
        // The claim came last: the hub thread mustn't pause the new song.
        assert!(!airplay.take_yield());
        airplay.claim();
        assert_eq!(stopped.load(Ordering::SeqCst), 1);
    }

    #[test]
    fn ended_frees_the_speaker() {
        let (airplay, _, stopped) = counted();
        airplay.started();
        airplay.ended();
        airplay.claim();
        assert_eq!(stopped.load(Ordering::SeqCst), 0);
    }
}
