//! The player: a WebM/Opus URL in, PCM into an output.
//!
//! Each load or seek starts a run on its own thread: HTTP from a byte offset,
//! the WebM reader, libopus, the output. A run checks the generation number
//! between packets and quits once a newer run (or a stop) has replaced it.
//! Pause kills the output, so the speaker goes quiet at once and the
//! Bluetooth sink is released, and the run waits; resume opens a new one.

use crate::output::{Abort, Open, Output};
use crate::webm::{self, Header, Reader};
use crate::{log, opus};
use std::fs::File;
use std::io::{self, Read, Seek, SeekFrom};
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc::Sender;
use std::sync::{Arc, Condvar, Mutex, MutexGuard};
use std::thread;
use std::time::Duration;

/// A connection that drops is reopened where it stopped; this many times in
/// a row without playing anything in between, and the song fails.
const MAX_RECONNECTS: u32 = 3;
/// A read that gets nothing for this long fails (and is reopened).
const READ_TIMEOUT: Duration = Duration::from_secs(20);
/// After a seek, packets this far before the target are decoded but not
/// played, so the decoder has settled when the target is reached.
const PREROLL: Duration = Duration::from_millis(80);

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum State {
    Idle,
    Buffering,
    Playing,
    Paused,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Status {
    pub state: State,
    pub position: Duration,
    pub duration: Option<Duration>,
}

/// Where a song comes from.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Source {
    /// The hub's copy or a YouTube stream URL, read with Range requests.
    Url(String),
    /// A song in the cache.
    File(PathBuf),
}

/// Why a song stopped before its end.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Failure {
    /// The audio output failed (aplay exited: the speaker went, say).
    Output(String),
    /// The server refused the URL (expired, say). `status` is the HTTP code.
    Refused { status: u16 },
    /// The stream: unreachable, cut short too often, or not WebM/Opus.
    Stream(String),
}

impl Failure {
    pub fn reason(&self) -> String {
        match self {
            Failure::Output(why) => format!("audio output: {why}"),
            Failure::Refused { status } => format!("HTTP {status}"),
            Failure::Stream(why) => why.clone(),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Event {
    /// The state changed (started playing, paused, ...).
    Changed,
    /// Load number `load` ended: played to the end, or failed.
    Ended { load: u64, result: Result<(), Failure> },
}

pub struct Player {
    shared: Arc<Shared>,
    open: Open,
    events: Sender<Event>,
    http: ureq::Agent,
    loads: AtomicU64,
}

struct Shared {
    inner: Mutex<Inner>,
    wake: Condvar,
}

struct Inner {
    gen: u64,
    load: u64,
    source: Option<Source>,
    /// The header of `source`, kept for seeks.
    header: Option<Header>,
    status: Status,
    paused: bool,
    /// Software volume, 0-100 (when the speaker's own isn't used).
    volume: u8,
    abort: Option<Abort>,
}

impl Inner {
    /// Ends the current run, if any.
    fn supersede(&mut self) {
        self.gen += 1;
        if let Some(abort) = self.abort.take() {
            abort();
        }
    }

    fn stop_output(&mut self) {
        if let Some(abort) = self.abort.take() {
            abort();
        }
    }
}

impl Player {
    pub fn new(open: Open, events: Sender<Event>) -> Self {
        let http = ureq::AgentBuilder::new()
            .timeout_connect(Duration::from_secs(10))
            .timeout_read(READ_TIMEOUT)
            .build();
        Player {
            shared: Arc::new(Shared {
                inner: Mutex::new(Inner {
                    gen: 0,
                    load: 0,
                    source: None,
                    header: None,
                    status: Status {
                        state: State::Idle,
                        position: Duration::ZERO,
                        duration: None,
                    },
                    paused: false,
                    volume: 100,
                    abort: None,
                }),
                wake: Condvar::new(),
            }),
            open,
            events,
            http,
            loads: AtomicU64::new(0),
        }
    }

    fn lock(&self) -> MutexGuard<'_, Inner> {
        self.shared.inner.lock().unwrap()
    }

    /// Plays `source` from `start`, replacing what plays. Returns the load
    /// number its `Ended` event will carry.
    pub fn load(&self, source: Source, start: Duration, paused: bool) -> u64 {
        let load = self.loads.fetch_add(1, Ordering::Relaxed) + 1;
        let mut inner = self.lock();
        if inner.source.as_ref() != Some(&source) {
            inner.header = None;
            inner.status.duration = None;
        }
        inner.source = Some(source);
        inner.load = load;
        inner.paused = paused;
        self.start(inner, start);
        load
    }

    /// Moves to `position` in the current song.
    pub fn seek(&self, position: Duration) {
        let inner = self.lock();
        if inner.source.is_some() && inner.status.state != State::Idle {
            self.start(inner, position);
        }
    }

    fn start(&self, mut inner: MutexGuard<'_, Inner>, start: Duration) {
        inner.supersede();
        inner.status.state = if inner.paused { State::Paused } else { State::Buffering };
        inner.status.position = start;
        let run = Run {
            shared: self.shared.clone(),
            open: self.open.clone(),
            events: self.events.clone(),
            http: self.http.clone(),
            gen: inner.gen,
            load: inner.load,
            source: inner.source.clone().expect("a source to play"),
        };
        drop(inner);
        self.shared.wake.notify_all();
        thread::Builder::new()
            .name("player".into())
            .spawn(move || run.run(start))
            .expect("spawn the player thread");
        let _ = self.events.send(Event::Changed);
    }

    pub fn pause(&self) {
        let mut inner = self.lock();
        inner.paused = true;
        if inner.status.state != State::Idle {
            inner.status.state = State::Paused;
            inner.stop_output();
        }
        drop(inner);
        let _ = self.events.send(Event::Changed);
    }

    pub fn resume(&self) {
        let mut inner = self.lock();
        inner.paused = false;
        if inner.status.state == State::Paused {
            inner.status.state = State::Playing;
        }
        drop(inner);
        self.shared.wake.notify_all();
        let _ = self.events.send(Event::Changed);
    }

    pub fn stop(&self) {
        let mut inner = self.lock();
        inner.supersede();
        inner.source = None;
        inner.header = None;
        inner.paused = false;
        inner.status = Status {
            state: State::Idle,
            position: Duration::ZERO,
            duration: None,
        };
        drop(inner);
        self.shared.wake.notify_all();
        let _ = self.events.send(Event::Changed);
    }

    pub fn status(&self) -> Status {
        self.lock().status
    }

    pub fn volume(&self) -> u8 {
        self.lock().volume
    }

    pub fn set_volume(&self, volume: u8) {
        self.lock().volume = volume.min(100);
    }
}

impl Drop for Player {
    fn drop(&mut self) {
        self.stop();
    }
}

/// How one attempt at the stream ended.
enum Stop {
    /// Played to the end.
    End,
    /// A newer run took over.
    Superseded,
    /// The connection: worth reopening at the position reached.
    Dropped(String),
    Failed(Failure),
}

impl From<Failure> for Stop {
    fn from(f: Failure) -> Self {
        Stop::Failed(f)
    }
}

struct Run {
    shared: Arc<Shared>,
    open: Open,
    events: Sender<Event>,
    http: ureq::Agent,
    gen: u64,
    load: u64,
    source: Source,
}

impl Run {
    fn lock(&self) -> MutexGuard<'_, Inner> {
        self.shared.inner.lock().unwrap()
    }

    fn current(&self, inner: &Inner) -> bool {
        inner.gen == self.gen
    }

    fn run(self, start: Duration) {
        // Where to play from; after a drop, strictly after the last packet
        // played.
        let mut from = Resume::At(start);
        let mut reconnects = 0;
        let result = loop {
            let mut reached = None;
            match self.stream(from, &mut reached) {
                Stop::End => break Ok(()),
                Stop::Superseded => return,
                Stop::Failed(f) => break Err(f),
                Stop::Dropped(why) if reconnects < MAX_RECONNECTS || reached.is_some() => {
                    reconnects = if reached.is_some() { 1 } else { reconnects + 1 };
                    if let Some(last) = reached {
                        from = Resume::After(last);
                    }
                    log::warn!("stream dropped at {:.1} s, reopening: {why}", from.time().as_secs_f64());
                }
                Stop::Dropped(why) => break Err(Failure::Stream(why)),
            }
        };
        let mut inner = self.lock();
        if !self.current(&inner) {
            return;
        }
        inner.status.state = State::Idle;
        inner.abort = None;
        drop(inner);
        if let Err(f) = &result {
            log::warn!("playback failed: {}", f.reason());
        }
        let _ = self.events.send(Event::Ended {
            load: self.load,
            result,
        });
    }

    /// Opens the source at byte `offset`.
    fn get(&self, offset: u64) -> Result<Body, Stop> {
        let url = match &self.source {
            Source::Url(url) => url,
            Source::File(path) => return open_file(path, offset).map_err(|e| Failure::Stream(e.to_string()).into()),
        };
        // Always with a Range header: googlevideo throttles requests without.
        let response = self
            .http
            .get(url)
            .set("Range", &format!("bytes={offset}-"))
            .call();
        let response = match response {
            Ok(r) if r.status() == 206 || (r.status() == 200 && offset == 0) => r,
            Ok(r) => return Err(Failure::Refused { status: r.status() }.into()),
            Err(ureq::Error::Status(code, _)) if code >= 500 => {
                return Err(Stop::Dropped(format!("HTTP {code}")))
            }
            Err(ureq::Error::Status(code, _)) => return Err(Failure::Refused { status: code }.into()),
            Err(err) => return Err(Stop::Dropped(err.to_string())),
        };
        // The file's full length, to tell a cut connection from the end.
        let total = response
            .header("Content-Range")
            .and_then(|range| range.rsplit('/').next()?.parse().ok())
            .or_else(|| {
                let length: u64 = response.header("Content-Length")?.parse().ok()?;
                Some(offset + length)
            });
        Ok(Body {
            inner: response.into_reader(),
            at: offset,
            total,
        })
    }

    /// Plays from `from`; `reached` is set to each packet played.
    fn stream(&self, from: Resume, reached: &mut Option<Duration>) -> Stop {
        match self.try_stream(from, reached) {
            Ok(()) => Stop::End,
            Err(stop) => stop,
        }
    }

    fn try_stream(&self, from: Resume, reached: &mut Option<Duration>) -> Result<(), Stop> {
        let start = from.time();
        let cached = self.lock().header.clone();
        let mut fresh = None;
        let header = match cached {
            Some(header) => header,
            None => {
                let reader = Reader::open(self.get(0)?).map_err(stream_error)?;
                let header = reader.header().clone();
                let mut inner = self.lock();
                if self.current(&inner) {
                    inner.header = Some(header.clone());
                    inner.status.duration = header.duration;
                }
                fresh = Some(reader);
                header
            }
        };
        // Start from the index's cluster before `start`, or else from the
        // top (skipping up to `start`).
        let reader = match header.cue_at(start).filter(|_| !start.is_zero()) {
            Some(cue) => Reader::resume(self.get(cue.offset)?, cue.offset, header.clone()),
            None => match fresh {
                Some(reader) => reader,
                None => Reader::open(self.get(0)?).map_err(stream_error)?,
            },
        };

        let mut decoder = opus::Decoder::new().map_err(|e| Failure::Stream(e.to_string()))?;
        // The encoder's delay, at the very start of the song only.
        let mut pre_skip = if matches!(from, Resume::At(t) if t.is_zero()) {
            usize::from(header.pre_skip) * opus::CHANNELS
        } else {
            0
        };
        let mut pcm = vec![0i16; opus::MAX_FRAME * opus::CHANNELS];
        let mut bytes = Vec::with_capacity(pcm.len() * 2);
        let mut output: Option<Box<dyn Output>> = None;

        for packet in reader {
            let packet = packet.map_err(stream_error)?;
            if packet.time + PREROLL < start {
                continue;
            }
            let frames = match decoder.decode(&packet.data, &mut pcm) {
                Ok(n) => n,
                Err(err) => {
                    log::debug!("bad packet at {:?} skipped: {err}", packet.time);
                    continue;
                }
            };
            if !from.plays(packet.time) {
                continue; // preroll
            }
            let mut samples = &pcm[..frames * opus::CHANNELS];
            let skip = pre_skip.min(samples.len());
            samples = &samples[skip..];
            pre_skip -= skip;

            // Paused: no output, and wait.
            let mut inner = self.lock();
            while inner.paused && self.current(&inner) {
                output = None;
                inner = self.shared.wake.wait(inner).unwrap();
            }
            if !self.current(&inner) {
                return Err(Stop::Superseded);
            }
            let started = inner.status.state != State::Playing;
            inner.status.state = State::Playing;
            inner.status.position = packet.time;
            *reached = Some(packet.time);
            let volume = inner.volume;
            drop(inner);
            if started {
                let _ = self.events.send(Event::Changed);
            }

            if output.is_none() {
                let opened = (self.open)().map_err(|e| Failure::Output(e.to_string()))?;
                let mut inner = self.lock();
                if !self.current(&inner) {
                    return Err(Stop::Superseded);
                }
                if inner.paused {
                    continue; // paused while it opened: this packet is lost
                }
                inner.abort = Some(opened.abort_handle());
                output = Some(opened);
            }
            to_bytes(&mut bytes, samples, volume);
            if let Err(err) = output.as_mut().unwrap().write(&bytes) {
                output = None;
                let inner = self.lock();
                if !self.current(&inner) {
                    return Err(Stop::Superseded);
                }
                if inner.paused {
                    continue; // pause killed it
                }
                return Err(Failure::Output(err.to_string()).into());
            }
        }

        // The end: let the output play what it holds.
        self.lock().abort = None;
        if let Some(output) = output {
            if let Err(err) = output.finish() {
                if self.current(&self.lock()) {
                    return Err(Failure::Output(err.to_string()).into());
                }
            }
        }
        if self.current(&self.lock()) {
            Ok(())
        } else {
            Err(Stop::Superseded)
        }
    }
}

#[derive(Debug, Clone, Copy)]
enum Resume {
    /// From this time on (a load or a seek).
    At(Duration),
    /// After the packet at this time (a dropped connection).
    After(Duration),
}

impl Resume {
    fn time(self) -> Duration {
        match self {
            Resume::At(t) | Resume::After(t) => t,
        }
    }

    fn plays(self, packet: Duration) -> bool {
        match self {
            Resume::At(t) => packet >= t,
            Resume::After(t) => packet > t,
        }
    }
}

/// A WebM error, sorted: a cut connection is worth reopening.
fn stream_error(err: webm::Error) -> Stop {
    match err {
        webm::Error::Truncated | webm::Error::Io(_) => Stop::Dropped(err.to_string()),
        _ => Stop::Failed(Failure::Stream(err.to_string())),
    }
}

/// The HTTP body. Ending before the file's length is a cut connection, not
/// the end of the song.
struct Body {
    inner: Box<dyn Read + Send + Sync>,
    at: u64,
    total: Option<u64>,
}

impl Read for Body {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        let n = self.inner.read(buf)?;
        self.at += n as u64;
        if n == 0 && !buf.is_empty() && self.total.is_some_and(|total| self.at < total) {
            return Err(io::Error::new(
                io::ErrorKind::ConnectionAborted,
                format!("connection closed at byte {} of {}", self.at, self.total.unwrap()),
            ));
        }
        Ok(n)
    }
}

fn open_file(path: &Path, offset: u64) -> io::Result<Body> {
    let mut file = File::open(path)?;
    let total = file.metadata()?.len();
    file.seek(SeekFrom::Start(offset))?;
    Ok(Body {
        inner: Box::new(file),
        at: offset,
        total: Some(total),
    })
}

/// Samples as 16-bit little endian, at `volume` percent.
fn to_bytes(out: &mut Vec<u8>, samples: &[i16], volume: u8) {
    out.clear();
    for &s in samples {
        let s = if volume < 100 {
            (i32::from(s) * i32::from(volume) / 100) as i16
        } else {
            s
        };
        out.extend_from_slice(&s.to_le_bytes());
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn volume_scales_samples() {
        let mut out = Vec::new();
        to_bytes(&mut out, &[1000, -1000], 50);
        assert_eq!(out, [0xF4, 0x01, 0x0C, 0xFE]);
    }
}
