//! A phone casting from YouTube drives the hub's music player through
//! Orbit (docs/plans/airplay-and-youtube-cast.md, milestone 2).
//!
//! The phone's commands (`lounge`) become `music_action`s, which the hub
//! thread sends (Orbit is a controller too); the hub's `music_state` comes
//! back here and becomes what the phone shows. The phone's list stays here:
//! the hub gets the playing video and, once it plays, the one after it.

use crate::log;
use crate::lounge::{Incoming, Outgoing, Session, Theme};
use serde_json::{json, Value};
use std::collections::VecDeque;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

// The phone's player states.
const IDLE: i32 = -1;
const PLAYING: i32 = 1;
const PAUSED: i32 = 2;
const LOADING: i32 = 3;
const STOPPED: i32 = 4;

/// How long a play waits for the hub to move the music here first.
const OUTPUT_WAIT: Duration = Duration::from_secs(4);
/// Positions within this of where the phone thinks it is aren't sent.
const DRIFT: Duration = Duration::from_secs(3);
/// The same video asked for again within this is the same request.
const REPEAT: Duration = Duration::from_secs(3);

pub struct Cast {
    /// Orbit's edge id: where the music has to play.
    satellite_id: String,
    sessions: Mutex<Vec<Arc<Session>>>,
    state: Mutex<State>,
}

#[derive(Default)]
struct State {
    /// The session the phone last used.
    active: Option<Theme>,
    list_id: String,
    ids: Vec<String>,
    index: usize,
    /// Asked of the hub, waiting for it to play.
    want: Option<Want>,
    /// Asked to come next (`play_next`), for this current video.
    queued_after: Option<String>,
    hub: Hub,
    /// What the phone was told last.
    told: Option<Told>,
    actions: VecDeque<Value>,
    volume: Option<u8>,
    set_volume: Option<u8>,
    /// Changes with each video, as YouTube's own players do.
    cpn: String,
    /// The last video asked for, and when: phones send the same one twice.
    last_want: Option<(String, Instant)>,
    /// Phones connected, by session (the latest `loungeStatus`).
    phones: Vec<(Theme, usize)>,
    /// The hub's autoplay before a phone connected: while one is, its list
    /// says what comes next, not the hub's recommendations.
    hub_autoplay: Option<bool>,
    /// The hub's autoplay as it last said.
    hub_on: Option<bool>,
}

/// A video the phone asked for, sent to the hub once the output is here.
struct Want {
    id: String,
    at: Duration,
    since: Instant,
    sent: bool,
    /// The hub's track when the play went: a new one playing is this one
    /// (even under another id).
    before: String,
}

#[derive(Default, Clone)]
struct Hub {
    output: String,
    state: String,
    id: String,
    position: Duration,
    duration: Duration,
}

#[derive(Clone, PartialEq)]
struct Told {
    id: String,
    status: i32,
    position: Duration,
    at: Instant,
}

impl Cast {
    pub fn new(satellite_id: String) -> Arc<Cast> {
        Arc::new(Cast {
            satellite_id,
            sessions: Mutex::default(),
            state: Mutex::default(),
        })
    }

    pub fn add_session(&self, session: Arc<Session>) {
        self.sessions.lock().unwrap().push(session);
    }

    /// The session for a theme (the DIAL launch names it).
    pub fn session(&self, theme: Theme) -> Option<Arc<Session>> {
        self.sessions.lock().unwrap().iter().find(|s| s.theme == theme).cloned()
    }

    /// The phone's commands, from a lounge session's thread.
    pub fn from_phone(&self, session: &Session, messages: Vec<Incoming>) {
        for (aid, out) in self.handle(session.theme, messages) {
            session.send(aid, out);
        }
        self.tell();
    }

    /// Acts on the phone's commands; gives the answers.
    fn handle(&self, theme: Theme, messages: Vec<Incoming>) -> Vec<(Option<u64>, Vec<Outgoing>)> {
        let mut st = self.state.lock().unwrap();
        let mut replies = Vec::new();
        for message in messages {
            let aid = Some(message.aid);
            let mut reply = |out: Vec<Outgoing>| replies.push((aid, out));
            match message.name.as_str() {
                "loungeStatus" => {
                    let phones = phones(&message);
                    let before = st.phones.iter().find(|(t, _)| *t == theme).map_or(0, |(_, n)| *n);
                    if phones.len() != before {
                        log::info!("YouTube cast ({}): phones connected: {}", theme.code(), phones.join(", "));
                    }
                    st.phones.retain(|(t, _)| *t != theme);
                    st.phones.push((theme, phones.len()));
                    if !phones.is_empty() {
                        st.active = Some(theme);
                    }
                    self.phones_changed(&mut st);
                    let out = self.everything(&st);
                    reply(out);
                }
                "remoteConnected" | "remoteDisconnected" => {
                    log::info!("YouTube cast ({}): {} {:?}", theme.code(), message.name, message.payload());
                }
                "getNowPlaying" => {
                    let out = vec![self.now_playing(&st)];
                    reply(out);
                }
                "setPlaylist" => {
                    st.active = Some(theme);
                    st.list_id = message.field("listId").unwrap_or_default();
                    st.ids = split_ids(message.field("videoIds"));
                    let Some(id) = message.field("videoId") else {
                        continue;
                    };
                    let index = message.field("currentIndex").and_then(|i| i.parse().ok());
                    st.index = index.or_else(|| st.ids.iter().position(|v| *v == id)).unwrap_or(0);
                    let at = message
                        .field("currentTime")
                        .and_then(|t| t.parse::<f64>().ok())
                        .filter(|t| t.is_finite() && *t > 0.0)
                        .map_or(Duration::ZERO, Duration::from_secs_f64);
                    let repeated = st.last_want.as_ref().is_some_and(|(last, when)| *last == id && when.elapsed() < REPEAT);
                    if !repeated {
                        log::info!("YouTube cast: play {id} ({} of {})", st.index + 1, st.ids.len());
                        self.want(&mut st, id, at);
                    }
                    let out = vec![self.now_playing(&st), self.has_previous_next(&st)];
                    reply(out);
                }
                "updatePlaylist" => {
                    st.list_id = message.field("listId").unwrap_or_default();
                    st.ids = split_ids(message.field("videoIds"));
                    let current = st.want.as_ref().map_or(st.hub.id.clone(), |w| w.id.clone());
                    if let Some(i) = st.ids.iter().position(|v| *v == current) {
                        st.index = i;
                    }
                    st.queued_after = None; // what comes next may have changed
                    self.queue_next(&mut st);
                    let out = vec![self.has_previous_next(&st)];
                    reply(out);
                }
                "play" => self.action(&mut st, json!({"action": "resume"})),
                "pause" => self.action(&mut st, json!({"action": "pause"})),
                "stopVideo" => {
                    st.want = None;
                    self.action(&mut st, json!({"action": "stop"}));
                }
                "seekTo" => {
                    let at = message.field("newTime").and_then(|t| t.parse::<f64>().ok()).unwrap_or(0.0);
                    let ms = (at.max(0.0) * 1000.0) as u64;
                    if let Some(want) = st.want.as_mut().filter(|w| !w.sent) {
                        want.at = Duration::from_millis(ms);
                    } else {
                        self.action(&mut st, json!({"action": "seek", "position_ms": ms}));
                    }
                }
                "next" | "previous" => {
                    let index = if message.name == "next" {
                        st.index + 1
                    } else {
                        st.index.wrapping_sub(1)
                    };
                    if let Some(id) = st.ids.get(index).cloned() {
                        st.index = index;
                        self.want(&mut st, id, Duration::ZERO);
                    } else if message.name == "next" {
                        self.action(&mut st, json!({"action": "next"})); // the hub's own next
                    }
                }
                "setVolume" => {
                    if let Some(level) = message.field("volume").and_then(|v| v.parse::<f64>().ok()) {
                        st.set_volume = Some(level.clamp(0.0, 100.0) as u8);
                    }
                }
                "getVolume" => {
                    let out = vec![volume_changed(st.volume.unwrap_or(50))];
                    reply(out);
                }
                "setAutoplayMode" => {
                    let out = vec![autoplay_unsupported()];
                    reply(out);
                }
                other => log::debug!("YouTube cast: not handled: {other}"),
            }
        }
        replies
    }

    /// The hub's music state, from the hub thread.
    pub fn from_hub(&self, msg: &Value) {
        let mut st = self.state.lock().unwrap();
        st.hub_on = msg["autoplay"].as_bool();
        self.phones_changed(&mut st); // a phone may have connected before the hub said
        let track = &msg["track"];
        st.hub = Hub {
            output: msg["output"].as_str().unwrap_or("").to_owned(),
            state: msg["state"].as_str().unwrap_or("idle").to_owned(),
            id: track["id"].as_str().unwrap_or("").to_owned(),
            position: Duration::from_millis(msg["position_ms"].as_u64().unwrap_or(0)),
            duration: match msg["duration_ms"].as_u64().unwrap_or(0) {
                0 => Duration::from_secs(track["duration"].as_u64().unwrap_or(0)),
                ms => Duration::from_millis(ms),
            },
        };
        self.advance(&mut st);
        drop(st);
        self.tell();
    }

    /// The hub's link came up: it will send the state, and wants nothing old.
    pub fn joined(&self) {
        let mut st = self.state.lock().unwrap();
        st.actions.clear();
        st.queued_after = None;
    }

    /// Music actions for the hub; the hub thread sends them.
    pub fn take_actions(&self) -> Vec<Value> {
        let mut st = self.state.lock().unwrap();
        self.advance(&mut st); // a play may have waited long enough
        st.actions.drain(..).collect()
    }

    /// A volume the phone asked for, for the hub thread to set.
    pub fn take_volume(&self) -> Option<u8> {
        self.state.lock().unwrap().set_volume.take()
    }

    /// The speaker's volume, as the hub thread reads it.
    pub fn volume_is(&self, level: u8) {
        let mut st = self.state.lock().unwrap();
        if st.volume == Some(level) {
            return;
        }
        st.volume = Some(level);
        if let Some(session) = st.active.and_then(|theme| self.session(theme)) {
            session.send(None, vec![volume_changed(level)]);
        }
    }

    /// While a phone is connected the hub's autoplay is off and its
    /// recommendations gone; after the last one leaves, autoplay is back as
    /// it was.
    fn phones_changed(&self, st: &mut State) {
        let connected = st.phones.iter().any(|(_, n)| *n > 0);
        let Some(on) = st.hub_on else {
            return; // the hub hasn't said yet
        };
        if connected && st.hub_autoplay.is_none() {
            st.hub_autoplay = Some(on);
            if on {
                log::info!("YouTube cast: the phone's list plays next, not the hub's picks");
                self.action(st, json!({"action": "autoplay", "on": false}));
                self.action(st, json!({"action": "clear"}));
                st.queued_after = None;
                self.queue_next(st);
            }
        } else if !connected {
            if st.hub_autoplay.take() == Some(true) {
                log::info!("YouTube cast: no phone; the hub's autoplay is back");
                self.action(st, json!({"action": "autoplay", "on": true}));
            }
        }
    }

    fn want(&self, st: &mut State, id: String, at: Duration) {
        st.last_want = Some((id.clone(), Instant::now()));
        st.cpn = crate::lounge::random_hex(16);
        st.queued_after = None;
        st.want = Some(Want {
            id,
            at,
            since: Instant::now(),
            sent: false,
            before: String::new(),
        });
        if st.hub.output != self.satellite_id {
            self.action(st, json!({"action": "output", "target": self.satellite_id}));
        }
        self.advance(st);
    }

    /// Moves a wanted video along: play once the output is here (the hub
    /// runs actions side by side, so the play mustn't overtake the output),
    /// seek once it plays; and queues the one after the current video.
    fn advance(&self, st: &mut State) {
        if let Some(want) = &mut st.want {
            if !want.sent && (st.hub.output == self.satellite_id || want.since.elapsed() >= OUTPUT_WAIT) {
                want.sent = true;
                want.before = st.hub.id.clone();
                let id = want.id.clone();
                st.actions.push_back(json!({"type": "music_action", "action": "play", "id": id}));
            } else if want.sent
                && (st.hub.id == want.id || st.hub.id != want.before)
                && matches!(st.hub.state.as_str(), "playing" | "paused")
            {
                if want.at >= Duration::from_secs(2) {
                    let ms = want.at.as_millis() as u64;
                    st.actions.push_back(json!({"type": "music_action", "action": "seek", "position_ms": ms}));
                }
                st.want = None;
            }
        }
        if st.want.is_none() {
            if let Some(i) = st.ids.iter().position(|v| *v == st.hub.id) {
                st.index = i;
            }
            self.queue_next(st);
        }
    }

    /// Queues the phone's next video after the current one. A song played
    /// from elsewhere (the dashboard, voice) while a phone is connected is
    /// followed by the phone's list too, from where it was.
    fn queue_next(&self, st: &mut State) {
        let listed = st.ids.get(st.index) == Some(&st.hub.id);
        let connected = st.phones.iter().any(|(_, n)| *n > 0);
        if st.want.is_some() || st.hub.id.is_empty() || !(listed || connected) {
            return;
        }
        let Some(next) = st.ids.get(st.index + 1).cloned() else {
            return;
        };
        if st.queued_after.as_ref() != Some(&st.hub.id) {
            st.queued_after = Some(st.hub.id.clone());
            st.actions.push_back(json!({"type": "music_action", "action": "play_next", "id": next}));
        }
    }

    fn action(&self, st: &mut State, mut body: Value) {
        body["type"] = "music_action".into();
        st.actions.push_back(body);
    }

    /// The phone's view of the player now.
    fn status(&self, st: &State) -> (String, i32, Duration, Duration) {
        if let Some(want) = &st.want {
            return (want.id.clone(), LOADING, want.at, Duration::ZERO);
        }
        let hub = &st.hub;
        if hub.output != self.satellite_id && !hub.output.is_empty() {
            return (hub.id.clone(), STOPPED, Duration::ZERO, hub.duration);
        }
        let status = match hub.state.as_str() {
            "playing" => PLAYING,
            "paused" => PAUSED,
            "resolving" | "buffering" => LOADING,
            _ if st.ids.is_empty() => IDLE,
            _ => STOPPED,
        };
        (hub.id.clone(), status, hub.position, hub.duration)
    }

    /// Sends what changed: the video or the status, or a position that
    /// moved other than by playing.
    fn tell(&self) {
        if let Some((theme, out)) = self.changes() {
            if let Some(session) = self.session(theme) {
                session.send(None, out);
            }
        }
    }

    fn changes(&self) -> Option<(Theme, Vec<Outgoing>)> {
        let mut st = self.state.lock().unwrap();
        let theme = st.active?;
        let (id, status, position, _) = self.status(&st);
        let now = Instant::now();
        let mut out = Vec::new();
        let expected = st.told.as_ref().map(|t| {
            if t.status == PLAYING {
                t.position + now.duration_since(t.at)
            } else {
                t.position
            }
        });
        let changed_video = st.told.as_ref().is_none_or(|t| t.id != id);
        let changed_status = st.told.as_ref().is_none_or(|t| t.status != status);
        let jumped = expected.is_some_and(|e| e.abs_diff(position) > DRIFT);
        if changed_video || changed_status {
            out.push(self.now_playing(&st));
            out.push(self.has_previous_next(&st));
        }
        if changed_video || changed_status || jumped {
            out.push(self.state_change(&st));
            st.told = Some(Told { id, status, position, at: now });
        }
        (!out.is_empty()).then_some((theme, out))
    }

    fn everything(&self, st: &State) -> Vec<Outgoing> {
        vec![
            self.has_previous_next(st),
            self.now_playing(st),
            self.state_change(st),
            autoplay_unsupported(),
            volume_changed(st.volume.unwrap_or(50)),
        ]
    }

    fn now_playing(&self, st: &State) -> Outgoing {
        let (id, status, position, duration) = self.status(st);
        if id.is_empty() || status == IDLE {
            return Outgoing { name: "nowPlaying", fields: vec![] };
        }
        let mut fields = self.times(st, status, position, duration);
        let listed = st.ids.get(st.index) == Some(&id);
        fields.push(("videoId", id));
        if listed && !st.list_id.is_empty() {
            fields.push(("listId", st.list_id.clone()));
            fields.push(("currentIndex", st.index.to_string()));
        }
        Outgoing { name: "nowPlaying", fields }
    }

    fn state_change(&self, st: &State) -> Outgoing {
        let (_, status, position, duration) = self.status(st);
        Outgoing {
            name: "onStateChange",
            fields: self.times(st, status, position, duration),
        }
    }

    fn times(&self, st: &State, status: i32, position: Duration, duration: Duration) -> Vec<(&'static str, String)> {
        let secs = |d: Duration| format!("{:.3}", d.as_secs_f64());
        let loaded = if matches!(status, PLAYING | PAUSED | LOADING) { duration } else { Duration::ZERO };
        vec![
            ("state", status.to_string()),
            ("currentTime", secs(position)),
            ("duration", secs(duration)),
            ("loadedTime", secs(loaded)),
            ("seekableStartTime", "0".into()),
            ("seekableEndTime", secs(duration)),
            ("cpn", st.cpn.clone()),
        ]
    }

    fn has_previous_next(&self, st: &State) -> Outgoing {
        let listed = !st.ids.is_empty();
        Outgoing {
            name: "onHasPreviousNextChanged",
            fields: vec![
                ("hasPrevious", (listed && st.index > 0).to_string()),
                ("hasNext", (listed && st.index + 1 < st.ids.len()).to_string()),
            ],
        }
    }
}

fn split_ids(ids: Option<String>) -> Vec<String> {
    ids.unwrap_or_default()
        .split(',')
        .filter(|s| !s.is_empty())
        .map(str::to_owned)
        .collect()
}

/// The phones in a `loungeStatus` (its `devices` is JSON in a string).
fn phones(message: &Incoming) -> Vec<String> {
    let devices: Value = message
        .field("devices")
        .and_then(|d| serde_json::from_str(&d).ok())
        .unwrap_or(Value::Null);
    devices
        .as_array()
        .map(|list| {
            list.iter()
                .filter(|d| d["type"] == "REMOTE_CONTROL")
                .map(|d| d["name"].as_str().unwrap_or("a phone").to_owned())
                .collect()
        })
        .unwrap_or_default()
}

fn volume_changed(level: u8) -> Outgoing {
    Outgoing {
        name: "onVolumeChanged",
        fields: vec![("volume", level.to_string()), ("muted", "false".into())],
    }
}

fn autoplay_unsupported() -> Outgoing {
    Outgoing {
        name: "onAutoplayModeChanged",
        fields: vec![("autoplayMode", "UNSUPPORTED".into())],
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn msg(name: &str, payload: Value) -> Vec<Incoming> {
        vec![Incoming {
            aid: 5,
            name: name.into(),
            args: vec![payload],
        }]
    }

    fn state(output: &str, state: &str, id: &str, position_ms: u64) -> Value {
        json!({"type": "music_state", "output": output, "state": state, "position_ms": position_ms,
               "duration_ms": 200_000, "track": {"id": id, "duration": 200}})
    }

    fn actions(cast: &Cast) -> Vec<String> {
        cast.take_actions()
            .iter()
            .map(|a| {
                let what = a["id"].as_str().or(a["target"].as_str()).map(str::to_owned).or(a["position_ms"].as_u64().map(|p| p.to_string()));
                format!("{} {}", a["action"].as_str().unwrap(), what.unwrap_or_default()).trim().to_owned()
            })
            .collect()
    }

    #[test]
    fn a_cast_moves_the_music_here_then_plays_seeks_and_queues() {
        let cast = Cast::new("pi".into());
        cast.from_hub(&state("board", "playing", "old", 0));
        let replies = cast.handle(
            Theme::YouTube,
            msg("setPlaylist", json!({"videoId": "b", "videoIds": "a,b,c", "currentIndex": "1", "currentTime": "30", "listId": "L"})),
        );
        let now_playing = &replies[0].1[0];
        assert_eq!(now_playing.name, "nowPlaying");
        assert!(now_playing.fields.contains(&("state", LOADING.to_string())));
        assert!(now_playing.fields.contains(&("videoId", "b".into())));
        // The play waits for the output to move.
        assert_eq!(actions(&cast), ["output pi"]);
        cast.from_hub(&state("pi", "idle", "", 0));
        assert_eq!(actions(&cast), ["play b"]);
        cast.from_hub(&state("pi", "resolving", "", 0));
        assert!(actions(&cast).is_empty());
        cast.from_hub(&state("pi", "playing", "b", 0));
        assert_eq!(actions(&cast), ["seek 30000", "play_next c"]);
        cast.from_hub(&state("pi", "playing", "b", 31_000));
        assert!(actions(&cast).is_empty(), "queued once");
        // The hub went on to c: the end of the list, nothing more to queue.
        cast.from_hub(&state("pi", "playing", "c", 0));
        assert!(actions(&cast).is_empty());
        let nav = cast.handle(Theme::YouTube, msg("getNowPlaying", json!({})));
        assert!(nav[0].1[0].fields.contains(&("currentIndex", "2".into())));
    }

    #[test]
    fn controls_and_next_previous() {
        let cast = Cast::new("pi".into());
        cast.from_hub(&state("pi", "idle", "", 0));
        cast.handle(Theme::YouTube, msg("setPlaylist", json!({"videoId": "a", "videoIds": "a,b", "currentIndex": "0", "listId": "L"})));
        assert_eq!(actions(&cast), ["play a"]);
        cast.handle(Theme::YouTube, msg("setPlaylist", json!({"videoId": "a", "videoIds": "a,b", "currentIndex": "0", "listId": "L"})));
        assert!(actions(&cast).is_empty(), "the same request twice");
        cast.from_hub(&state("pi", "playing", "a", 0));
        assert_eq!(actions(&cast), ["play_next b"]);
        cast.handle(Theme::YouTube, msg("pause", json!({})));
        cast.handle(Theme::YouTube, msg("seekTo", json!({"newTime": "12.5"})));
        cast.handle(Theme::YouTube, msg("play", json!({})));
        assert_eq!(actions(&cast), ["pause", "seek 12500", "resume"]);
        cast.handle(Theme::YouTube, msg("next", json!({})));
        assert_eq!(actions(&cast), ["play b"]);
        cast.from_hub(&state("pi", "playing", "b", 0));
        cast.handle(Theme::YouTube, msg("previous", json!({})));
        assert_eq!(actions(&cast), ["play a"]);
        cast.handle(Theme::YouTube, msg("setVolume", json!({"volume": "35", "muted": "false"})));
        assert_eq!(cast.take_volume(), Some(35));
    }

    #[test]
    fn a_connected_phone_turns_the_hub_autoplay_off_until_it_leaves() {
        let cast = Cast::new("pi".into());
        let connected = |n: usize| {
            let devices: Vec<Value> = (0..n).map(|_| json!({"type": "REMOTE_CONTROL", "name": "iPhone"})).collect();
            msg("loungeStatus", json!({"devices": Value::Array(devices).to_string()}))
        };
        let mut on = state("pi", "playing", "x", 0);
        on["autoplay"] = true.into();
        cast.from_hub(&on);
        cast.handle(Theme::YouTube, connected(1));
        let sent = cast.take_actions();
        assert_eq!(sent[0]["action"], "autoplay");
        assert_eq!(sent[0]["on"], false);
        assert_eq!(sent[1]["action"], "clear");
        let mut off = on.clone();
        off["autoplay"] = false.into();
        cast.from_hub(&off);
        cast.handle(Theme::YouTube, connected(1));
        assert!(cast.take_actions().is_empty());
        cast.handle(Theme::YouTube, connected(0));
        let sent = cast.take_actions();
        assert_eq!((sent[0]["action"].as_str(), sent[0]["on"].as_bool()), (Some("autoplay"), Some(true)));
        // A song from the dashboard: the phone's list goes on after it.
        cast.handle(Theme::YouTube, connected(1));
        cast.handle(Theme::YouTube, msg("setPlaylist", json!({"videoId": "a", "videoIds": "a,b", "currentIndex": "0", "listId": "L"})));
        cast.from_hub(&state("pi", "playing", "a", 0));
        cast.take_actions();
        cast.from_hub(&state("pi", "playing", "dash", 0));
        assert_eq!(cast.take_actions()[0]["id"], "b");
        cast.handle(Theme::YouTube, connected(0));
        cast.take_actions();
        // Off to begin with: left off.
        cast.handle(Theme::YouTube, connected(1));
        cast.handle(Theme::YouTube, connected(0));
        assert!(cast.take_actions().is_empty());
    }

    #[test]
    fn tells_the_phone_changes_not_every_tick() {
        let cast = Cast::new("pi".into());
        cast.handle(
            Theme::YouTube,
            msg("loungeStatus", json!({"devices": "[{\"type\":\"REMOTE_CONTROL\",\"name\":\"iPhone\"}]"})),
        );
        cast.state.lock().unwrap().hub = Hub {
            output: "pi".into(),
            state: "playing".into(),
            id: "a".into(),
            ..Hub::default()
        };
        let (_, first) = cast.changes().unwrap();
        assert_eq!(first.iter().map(|m| m.name).collect::<Vec<_>>(), ["nowPlaying", "onHasPreviousNextChanged", "onStateChange"]);
        assert!(cast.changes().is_none(), "playing on as expected");
        cast.state.lock().unwrap().hub.position = Duration::from_secs(60);
        let (_, jumped) = cast.changes().unwrap();
        assert_eq!(jumped.iter().map(|m| m.name).collect::<Vec<_>>(), ["onStateChange"]);
        cast.state.lock().unwrap().hub.state = "paused".into();
        assert!(cast.changes().unwrap().1.iter().any(|m| m.fields.contains(&("state", PAUSED.to_string()))));
    }
}
