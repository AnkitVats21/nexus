//! Flags and environment, named as the Go Orbit's so that switching is a
//! binary swap. Go's style: `-flag value`, `--flag=value`, and booleans as
//! `--flag` or `--flag=false`.

use std::path::PathBuf;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Config {
    pub hub: String,
    pub hub_token: String,
    pub satellite_id: String,
    pub satellite_name: String,
    pub audio_device: String,
    pub require_bluetooth: bool,
    pub name_from_bluetooth: bool,
    pub one_speaker: bool,
    pub bluetooth_api: String,
    pub log_level: String,
    /// Where songs are kept, and how much (0: no cache).
    pub cache_dir: PathBuf,
    pub cache_max_mb: u64,
    /// Where persistent state lives (remembered speaker volumes, lounge ids).
    pub state_dir: PathBuf,
    /// A hub to lend this connection to (the relay role), and its token.
    pub relay_hub: String,
    pub relay_token: String,
    /// For trying the player alone: play this URL and exit (no hub).
    pub play_url: String,
    /// The YouTube cast receiver's HTTP port (DIAL); 0: off. And the name
    /// phones list (the satellite's name when empty).
    pub cast_port: u16,
    pub cast_name: String,
}

pub const USAGE: &str = "\
usage: orbit --hub=ws://HOST:8380/hub/edge [flags]

  --hub URL               the hub to join ($NEXUS_HUB)
  --hub-token-file PATH   its token, first line (~/.config/nexus/hub_tokens)
  --satellite-id ID       stable id ($SATELLITE_ID; satellite-<hostname>)
  --satellite-name NAME   what people call it ($SATELLITE_NAME; hostname)
  --player native         the only player there is
  --audio-device DEV      ALSA device for aplay ($ORBIT_AUDIO_DEVICE; default)
  --require-bluetooth     join only while a Bluetooth speaker is connected
  --name-from-bluetooth   take the speaker's name as the satellite's
  --one-speaker           keep one speaker connected (default true)
  --bluetooth-api ADDR    serve the Bluetooth API, e.g. 127.0.0.1:8390
  --log-level LEVEL       debug, info, warn, error ($LOG_LEVEL; info)
  --cache-dir DIR         songs kept here ($ORBIT_CACHE_DIR;
                          ~/.cache/nexus-orbit/music)
  --cache-max-mb MB       its size; 0 = no cache ($ORBIT_CACHE_MAX_MB; 2048)
  --relay-hub URL         lend this connection, for YouTube only, to the
                          hub at URL ($ORBIT_RELAY_HUB)
  --relay-hub-token-file PATH  its token (that of --hub-token-file)
  --play-url URL          play one WebM/Opus URL and exit (no hub)
  --cast-port PORT        be a YouTube cast target (DIAL) with HTTP on PORT;
                          0 = off ($ORBIT_CAST_PORT; 0)
  --cast-name NAME        the name phones list ($ORBIT_CAST_NAME;
                          the satellite's name)
";

const BOOLS: &[&str] = &["require-bluetooth", "name-from-bluetooth", "one-speaker"];

impl Config {
    /// From the command line (without the program name) and `env`.
    pub fn parse(
        args: impl IntoIterator<Item = String>,
        env: impl Fn(&str) -> Option<String>,
    ) -> Result<Config, String> {
        let env = |key: &str| env(key).filter(|v| !v.is_empty());
        let env_bool = |key: &str, default: bool| match env(key) {
            Some(v) => parse_bool(&v).ok_or_else(|| format!("${key}: not a boolean: {v:?}")),
            None => Ok(default),
        };
        let hostname = std::fs::read_to_string("/proc/sys/kernel/hostname")
            .map(|h| h.trim().to_owned())
            .ok()
            .filter(|h| !h.is_empty())
            .unwrap_or_else(|| "orbit-satellite".into());
        let home = env("HOME").unwrap_or_default();
        let cache_home = env("XDG_CACHE_HOME").map_or_else(|| PathBuf::from(&home).join(".cache"), PathBuf::from);
        let state_home = env("XDG_STATE_HOME").map_or_else(|| PathBuf::from(&home).join(".local/state"), PathBuf::from);

        let mut c = Config {
            hub: env("NEXUS_HUB").unwrap_or_default(),
            hub_token: String::new(),
            satellite_id: env("SATELLITE_ID").unwrap_or_else(|| format!("satellite-{hostname}")),
            satellite_name: env("SATELLITE_NAME").unwrap_or(hostname),
            audio_device: env("ORBIT_AUDIO_DEVICE").unwrap_or_else(|| "default".into()),
            require_bluetooth: env_bool("ORBIT_REQUIRE_BLUETOOTH", false)?,
            name_from_bluetooth: env_bool("ORBIT_NAME_FROM_BLUETOOTH", false)?,
            one_speaker: env_bool("ORBIT_ONE_SPEAKER", true)?,
            bluetooth_api: env("ORBIT_BLUETOOTH_API").unwrap_or_default(),
            log_level: env("LOG_LEVEL").unwrap_or_else(|| "info".into()),
            cache_dir: env("ORBIT_CACHE_DIR").map_or_else(|| cache_home.join("nexus-orbit/music"), PathBuf::from),
            cache_max_mb: match env("ORBIT_CACHE_MAX_MB") {
                Some(v) => v.parse().map_err(|_| format!("$ORBIT_CACHE_MAX_MB: not a number: {v:?}"))?,
                None => 2048,
            },
            state_dir: state_home.join("nexus-orbit"),
            relay_hub: env("ORBIT_RELAY_HUB").unwrap_or_default(),
            relay_token: String::new(),
            play_url: String::new(),
            cast_port: match env("ORBIT_CAST_PORT") {
                Some(v) => v.parse().map_err(|_| format!("$ORBIT_CAST_PORT: not a port: {v:?}"))?,
                None => 0,
            },
            cast_name: env("ORBIT_CAST_NAME").unwrap_or_default(),
        };
        let mut token_file = PathBuf::from(home).join(".config/nexus/hub_tokens");
        let mut relay_token_file = None;
        let mut player = env("ORBIT_PLAYER").unwrap_or_else(|| "native".into());

        let mut args = args.into_iter();
        while let Some(arg) = args.next() {
            let Some(flag) = arg.strip_prefix("--").or_else(|| arg.strip_prefix('-')) else {
                return Err(format!("unexpected argument {arg:?}"));
            };
            if flag == "h" || flag == "help" {
                return Err(String::new());
            }
            let (name, inline) = match flag.split_once('=') {
                Some((name, value)) => (name, Some(value.to_owned())),
                None => (flag, None),
            };
            if BOOLS.contains(&name) {
                let value = match inline {
                    Some(v) => parse_bool(&v).ok_or_else(|| format!("--{name}: not a boolean: {v:?}"))?,
                    None => true,
                };
                match name {
                    "require-bluetooth" => c.require_bluetooth = value,
                    "name-from-bluetooth" => c.name_from_bluetooth = value,
                    _ => c.one_speaker = value,
                }
                continue;
            }
            let value = match inline {
                Some(v) => v,
                None => args.next().ok_or_else(|| format!("--{name} needs a value"))?,
            };
            match name {
                "hub" => c.hub = value,
                "hub-token-file" => token_file = value.into(),
                "satellite-id" => c.satellite_id = value,
                "satellite-name" => c.satellite_name = value,
                "player" => player = value,
                "audio-device" => c.audio_device = value,
                "bluetooth-api" => c.bluetooth_api = value,
                "log-level" => c.log_level = value,
                "play-url" => c.play_url = value,
                "relay-hub" => c.relay_hub = value,
                "relay-hub-token-file" => relay_token_file = Some(PathBuf::from(value)),
                "cache-dir" => c.cache_dir = value.into(),
                "cast-port" => c.cast_port = value.parse().map_err(|_| format!("--cast-port: not a port: {value:?}"))?,
                "cast-name" => c.cast_name = value,
                "cache-max-mb" => {
                    c.cache_max_mb = value.parse().map_err(|_| format!("--cache-max-mb: not a number: {value:?}"))?
                }
                _ => return Err(format!("unknown flag --{name}")),
            }
        }

        if player != "native" {
            return Err(format!("--player: only native is supported, not {player:?}"));
        }
        if c.play_url.is_empty() {
            if c.hub.is_empty() && c.relay_hub.is_empty() && c.cast_port == 0 {
                return Err("--hub is needed".into());
            }
            let read = |file: &PathBuf| {
                std::fs::read_to_string(file)
                    .map(|tokens| first_token(&tokens).unwrap_or_default().to_owned())
                    .map_err(|e| format!("hub token: {}: {e}", file.display()))
            };
            if !c.hub.is_empty() {
                c.hub_token = read(&token_file)?;
            }
            if !c.relay_hub.is_empty() {
                c.relay_token = read(relay_token_file.as_ref().unwrap_or(&token_file))?;
            }
        }
        Ok(c)
    }
}

/// The first line that isn't empty or a comment.
fn first_token(file: &str) -> Option<&str> {
    file.lines().map(str::trim).find(|l| !l.is_empty() && !l.starts_with('#'))
}

/// As Go's strconv.ParseBool.
fn parse_bool(s: &str) -> Option<bool> {
    match s {
        "1" | "t" | "T" | "true" | "TRUE" | "True" => Some(true),
        "0" | "f" | "F" | "false" | "FALSE" | "False" => Some(false),
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn parse(args: &[&str], env: &[(&str, &str)]) -> Result<Config, String> {
        let env: Vec<(String, String)> = env.iter().map(|(k, v)| (k.to_string(), v.to_string())).collect();
        Config::parse(args.iter().map(|s| s.to_string()), move |key| {
            env.iter().find(|(k, _)| k == key).map(|(_, v)| v.clone())
        })
    }

    #[test]
    fn takes_the_pi_command_line() {
        let dir = std::env::temp_dir().join(format!("orbit-config-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let tokens = dir.join("tokens");
        std::fs::write(&tokens, "# hub\n\n secret \nother\n").unwrap();
        let file = format!("--hub-token-file={}", tokens.display());
        let c = parse(
            &[
                "--hub=ws://127.0.0.1:8380/hub/edge", &file, "--satellite-id=pi-orbit",
                "--satellite-name", "Pi", "--player=native", "-audio-device=bluealsa",
                "--require-bluetooth", "--name-from-bluetooth", "--bluetooth-api=127.0.0.1:8390",
            ],
            &[],
        )
        .unwrap();
        assert_eq!(c.hub, "ws://127.0.0.1:8380/hub/edge");
        assert_eq!(c.hub_token, "secret");
        assert_eq!((c.satellite_id.as_str(), c.satellite_name.as_str()), ("pi-orbit", "Pi"));
        assert_eq!(c.audio_device, "bluealsa");
        assert!(c.require_bluetooth && c.name_from_bluetooth && c.one_speaker);
        assert_eq!(c.bluetooth_api, "127.0.0.1:8390");
        assert_eq!(c.cache_max_mb, 2048);
        let relay = format!("--relay-hub-token-file={}", tokens.display());
        let c = parse(&["--relay-hub=ws://lightsail:8382/hub/edge", &relay], &[]).unwrap();
        assert_eq!((c.hub.as_str(), c.relay_token.as_str()), ("", "secret"));
        std::fs::remove_dir_all(dir).unwrap();
        let c = parse(&["--play-url=x", "--cache-dir=/srv/songs", "--cache-max-mb", "0"], &[]).unwrap();
        assert_eq!((c.cache_dir, c.cache_max_mb), (PathBuf::from("/srv/songs"), 0));
    }

    #[test]
    fn refuses_what_it_cannot_do() {
        assert!(parse(&["--play-url=x", "--player=mpv"], &[]).unwrap_err().contains("native"));
        assert!(parse(&["--play-url=x", "--mpv-socket=y"], &[]).unwrap_err().contains("unknown"));
        assert!(parse(&[], &[]).unwrap_err().contains("--hub"));
        assert!(parse(&["--play-url"], &[]).unwrap_err().contains("value"));
    }

    #[test]
    fn reads_the_environment() {
        let c = parse(&["--play-url=x", "--one-speaker=false"], &[("ORBIT_AUDIO_DEVICE", "hw:1"), ("ORBIT_ONE_SPEAKER", "true")]).unwrap();
        assert_eq!(c.audio_device, "hw:1");
        assert!(!c.one_speaker);
        let c = parse(&["--play-url=x"], &[("HOME", "/home/pi")]).unwrap();
        assert_eq!(c.state_dir, PathBuf::from("/home/pi/.local/state/nexus-orbit"));
        let c = parse(&["--play-url=x"], &[("HOME", "/home/pi"), ("XDG_STATE_HOME", "/var/lib")]).unwrap();
        assert_eq!(c.state_dir, PathBuf::from("/var/lib/nexus-orbit"));
    }
}
