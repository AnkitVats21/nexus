use orbit::airplay::{self, AirPlay};
use orbit::bluetooth::{Ctl, Device};
use orbit::bluetooth_api::Api;
use orbit::cache::Cache;
use orbit::config::{Config, USAGE};
use orbit::hub::{Parts, Session, Settings};
use orbit::player::{Event, Player, Source};
use orbit::volume::{Amixer, Remembered, Software, Volume};
use orbit::cast::Cast;
use orbit::lounge::{self, Theme};
use orbit::{dial, log, output, relay};
use std::path::PathBuf;
use std::process::ExitCode;
use std::sync::atomic::AtomicBool;
use std::sync::mpsc::{self, Receiver};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

fn main() -> ExitCode {
    let config = match Config::parse(std::env::args().skip(1), |key| std::env::var(key).ok()) {
        Ok(config) => config,
        Err(why) if why.is_empty() => {
            print!("{USAGE}");
            return ExitCode::SUCCESS;
        }
        Err(why) => {
            eprintln!("orbit: {why}\n\n{USAGE}");
            return ExitCode::FAILURE;
        }
    };
    if let Err(why) = log::set_level(&config.log_level) {
        eprintln!("orbit: {why}");
        return ExitCode::FAILURE;
    }

    let (events_in, events) = mpsc::channel();
    let player = Arc::new(Player::new(output::aplay(config.audio_device.clone()), events_in));
    if !config.play_url.is_empty() {
        return play_once(&player, &events, &config.play_url);
    }
    log::info!(
        "orbit {} starting: {} ({}), audio on {}",
        env!("CARGO_PKG_VERSION"),
        config.satellite_name,
        config.satellite_id,
        config.audio_device
    );

    // Lent to the relay hub whether or not a speaker is connected; its own
    // edge id, so the hub tells it from the player.
    let _relay = (!config.relay_hub.is_empty()).then(|| {
        let settings = Settings {
            url: config.relay_hub.clone(),
            token: config.relay_token.clone(),
            id: format!("{}-relay", config.satellite_id),
            name: format!("{} (relay)", config.satellite_name),
        };
        relay::Link::start(settings, relay::Policy::YOUTUBE)
    });
    // Found by phones whether or not a speaker is connected; a cast plays
    // only while Orbit is joined to the hub (a speaker is connected).
    let cast = (config.cast_port != 0).then(|| start_cast(&config));
    if config.hub.is_empty() {
        loop {
            thread::park();
        }
    }

    let airplay = {
        let player = player.clone();
        Arc::new(AirPlay::new(move || player.pause(), airplay::stop_shairport))
    };
    let ctl = Arc::new(Ctl::new(config.require_bluetooth && config.one_speaker));
    let speaker: Arc<Mutex<Option<Device>>> = Arc::default();
    if !config.bluetooth_api.is_empty() {
        if let Err(err) = Api::serve(&config.bluetooth_api, ctl.clone(), speaker.clone(), airplay.clone()) {
            log::error!("Bluetooth API on {}: {err}", config.bluetooth_api);
        }
    }

    let cache = match config.cache_max_mb {
        0 => None,
        mb => match Cache::open(config.cache_dir.clone(), mb << 20) {
            Ok(cache) => {
                log::info!("songs kept in {} (up to {mb} MB)", config.cache_dir.display());
                Some(cache)
            }
            Err(err) => {
                log::warn!("no song cache in {}: {err}", config.cache_dir.display());
                None
            }
        },
    };

    let mut parts = Some(Parts {
        player: player.clone(),
        events,
        volume: Arc::new(Software(player.clone())),
        cache,
        speaker_gone: None,
        airplay: Some(airplay),
        cast: cast.as_ref().map(|(cast, _)| cast.clone()),
    });

    if !config.require_bluetooth {
        let _session = Session::start(settings(&config, &config.satellite_name), parts.take().unwrap());
        loop {
            thread::park();
        }
    }

    // Joined only while a speaker is connected, so the hub lists Orbit only
    // when it can play. A failing output checks the speaker at once.
    let (poke, poked) = mpsc::sync_channel(1);
    let (changes_in, changes) = mpsc::channel();
    {
        let ctl = ctl.clone();
        thread::Builder::new()
            .name("bluetooth".into())
            .spawn(move || ctl.watch(Duration::from_secs(3), poked, |d| drop(changes_in.send(d))))
            .expect("spawn the Bluetooth watch");
    }
    log::info!("waiting for a Bluetooth speaker before joining");
    let mut session: Option<(Session, Arc<AtomicBool>)> = None;
    for change in changes {
        if let Some((old, volume_ended)) = session.take() {
            volume_ended.store(true, std::sync::atomic::Ordering::Relaxed);
            parts = old.stop();
        }
        *speaker.lock().unwrap() = change.clone();
        let Some(device) = change else {
            log::info!("no Bluetooth speaker: not offering playback");
            continue;
        };
        let Some(mut p) = parts.take() else {
            log::error!("the last session didn't end cleanly; restarting");
            return ExitCode::FAILURE;
        };
        let name = if config.name_from_bluetooth && !device.name.is_empty() {
            device.name.clone()
        } else {
            config.satellite_name.clone()
        };
        log::info!("Bluetooth speaker {} connected: offering playback as {name:?}", device.name);

        let volume_ended = Arc::new(AtomicBool::new(false));
        p.volume = speaker_volume(&config, &player, &device, volume_ended.clone());
        let (ctl, poke) = (ctl.clone(), poke.clone());
        p.speaker_gone = Some(Box::new(move || {
            let _ = poke.try_send(());
            matches!(ctl.connected_sink(), Ok(None))
        }));
        session = Some((Session::start(settings(&config, &name), p), volume_ended));
    }
    ExitCode::FAILURE // the watch never ends
}

/// The YouTube cast receiver: a lounge session for each app (YouTube,
/// YouTube Music), found through DIAL.
fn start_cast(config: &Config) -> (Arc<Cast>, Option<Arc<dial::Dial>>) {
    let name = if config.cast_name.is_empty() { &config.satellite_name } else { &config.cast_name };
    let cast = Cast::new(config.satellite_id.clone());
    let state_dir = levels_file().parent().map(PathBuf::from).unwrap_or_default();
    for theme in [Theme::YouTube, Theme::Music] {
        let to = cast.clone();
        let session = lounge::Session::start(theme, name.clone(), state_dir.clone(), move |session, messages| {
            to.from_phone(session, messages)
        });
        cast.add_session(session);
    }
    let settings = dial::Settings {
        name: name.clone(),
        uuid: dial::uuid_from(&format!("nexus-orbit-cast:{}", config.satellite_id)),
        port: config.cast_port,
    };
    let sessions = cast.clone();
    let launched = move |form: dial::Launch| {
        let theme = form.get("theme").and_then(|t| Theme::from_code(t)).unwrap_or(Theme::YouTube);
        let (Some(code), Some(session)) = (form.get("pairingCode").cloned(), sessions.session(theme)) else {
            log::info!("YouTube cast: launched without a pairing code");
            return Ok(());
        };
        thread::spawn(move || {
            if let Err(err) = session.pair(&code) {
                log::warn!("YouTube cast: pairing: {err}");
            }
        });
        Ok(())
    };
    let dial = match dial::Dial::start(settings, launched) {
        Ok(dial) => Some(dial),
        Err(err) => {
            log::error!("YouTube cast: {err}");
            None
        }
    };
    (cast, dial)
}

fn settings(config: &Config, name: &str) -> Settings {
    Settings {
        url: config.hub.clone(),
        token: config.hub_token.clone(),
        id: config.satellite_id.clone(),
        name: name.to_owned(),
    }
}

/// The speaker's own volume through bluez-alsa, remembered per speaker;
/// else the player's.
fn speaker_volume(config: &Config, player: &Arc<Player>, device: &Device, ended: Arc<AtomicBool>) -> Arc<dyn Volume> {
    if !config.audio_device.starts_with("bluealsa") || !Amixer::available() {
        return Arc::new(Software(player.clone()));
    }
    let amixer = Amixer {
        device: "bluealsa".into(),
    };
    log::info!("volume: the speaker's own, through amixer");
    Remembered::begin(Box::new(amixer), levels_file(), device.mac.clone(), ended)
}

/// Shared with the Go Orbit, so the levels carry over.
fn levels_file() -> PathBuf {
    let state = std::env::var_os("XDG_STATE_HOME")
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from(std::env::var_os("HOME").unwrap_or_default()).join(".local/state"));
    state.join("nexus-orbit/speaker_volumes.json")
}

/// Plays one URL to its end, showing progress.
fn play_once(player: &Player, events: &Receiver<Event>, url: &str) -> ExitCode {
    let source = if url.contains("://") {
        Source::Url(url.to_owned())
    } else {
        Source::File(url.into())
    };
    let load = player.load(source, Duration::ZERO, false);
    loop {
        match events.recv_timeout(Duration::from_secs(1)) {
            Ok(Event::Ended { load: l, result }) if l == load => {
                return match result {
                    Ok(()) => {
                        eprintln!("\nplayed to the end");
                        ExitCode::SUCCESS
                    }
                    Err(failure) => {
                        eprintln!("\nfailed: {}", failure.reason());
                        ExitCode::FAILURE
                    }
                };
            }
            _ => {
                let s = player.status();
                eprintln!(
                    "{:?} {:.1} / {:.1} s",
                    s.state,
                    s.position.as_secs_f64(),
                    s.duration.unwrap_or_default().as_secs_f64()
                );
            }
        }
    }
}
