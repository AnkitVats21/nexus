//! Streaming reader for Opus audio in WebM (YouTube's itags 249-251, and the
//! hub's cached copies of them).
//!
//! It reads from anything that implements [`Read`], front to back, holding one
//! element at a time, so memory use doesn't grow with the length of a song.
//! Seeking is the caller's job: take the byte offset from [`Header::cue_at`],
//! request that range, and continue with [`Reader::resume`].

use std::fmt;
use std::io::{self, BufRead, BufReader, Read};
use std::time::Duration;

const EBML: u32 = 0x1A45_DFA3;
const SEGMENT: u32 = 0x1853_8067;
const INFO: u32 = 0x1549_A966;
const TIMECODE_SCALE: u32 = 0x002A_D7B1;
const DURATION: u32 = 0x4489;
const TRACKS: u32 = 0x1654_AE6B;
const TRACK_ENTRY: u32 = 0xAE;
const TRACK_NUMBER: u32 = 0xD7;
const CODEC_ID: u32 = 0x86;
const CODEC_PRIVATE: u32 = 0x63A2;
const CUES: u32 = 0x1C53_BB6B;
const CUE_POINT: u32 = 0xBB;
const CUE_TIME: u32 = 0xB3;
const CUE_TRACK_POSITIONS: u32 = 0xB7;
const CUE_CLUSTER_POSITION: u32 = 0xF1;
const CLUSTER: u32 = 0x1F43_B675;
const TIMECODE: u32 = 0xE7;
const SIMPLE_BLOCK: u32 = 0xA3;
const BLOCK_GROUP: u32 = 0xA0;
const BLOCK: u32 = 0xA1;

/// Largest element read into memory. A bigger one means a broken file.
const MAX_ELEMENT: u64 = 4 << 20;
const DEFAULT_TIMECODE_SCALE: u64 = 1_000_000; // nanoseconds per unit

#[derive(Debug)]
pub enum Error {
    Io(io::Error),
    NotWebm,
    /// The stream ended in the middle of an element or before the audio.
    Truncated,
    /// The file is WebM but has no Opus track.
    NotOpus,
    Malformed(&'static str),
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Io(e) => write!(f, "read failed: {e}"),
            Error::NotWebm => f.write_str("not a WebM stream"),
            Error::Truncated => f.write_str("the stream was cut short"),
            Error::NotOpus => f.write_str("no Opus audio track"),
            Error::Malformed(what) => write!(f, "malformed WebM: {what}"),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Error::Io(e) => Some(e),
            _ => None,
        }
    }
}

impl From<io::Error> for Error {
    fn from(e: io::Error) -> Self {
        match e.kind() {
            io::ErrorKind::UnexpectedEof => Error::Truncated,
            _ => Error::Io(e),
        }
    }
}

pub type Result<T> = std::result::Result<T, Error>;

/// An index entry: the cluster starting at byte `offset` begins at `time`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Cue {
    pub time: Duration,
    pub offset: u64,
}

/// Everything before the audio.
#[derive(Debug, Clone)]
pub struct Header {
    pub channels: u8,
    /// Samples at 48 kHz to drop from the start of the decoded audio.
    pub pre_skip: u16,
    pub duration: Option<Duration>,
    /// In time order. Empty if the file has no index before the audio.
    pub cues: Vec<Cue>,
    track: u64,
    timecode_scale: u64,
}

impl Header {
    /// Where to start reading to reach `time`: the last cue at or before it
    /// (the first cue if `time` is earlier). `None` without an index.
    pub fn cue_at(&self, time: Duration) -> Option<Cue> {
        let after = self.cues.partition_point(|cue| cue.time <= time);
        self.cues.get(after.saturating_sub(1)).copied()
    }
}

/// One Opus packet.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Packet {
    pub time: Duration,
    pub data: Vec<u8>,
}

/// The packets of one stream, as an iterator. It ends after the first error.
#[derive(Debug)]
pub struct Reader<R> {
    input: Input<R>,
    header: Header,
    cluster_time: u64,
    done: bool,
}

impl<R: Read> Reader<R> {
    /// Reads the header from the start of a file.
    pub fn open(source: R) -> Result<Self> {
        let mut input = Input::new(source, 0);
        match input.element() {
            Ok(Some((EBML, Some(size)))) => input.skip(size)?,
            Err(Error::Io(e)) => return Err(Error::Io(e)),
            _ => return Err(Error::NotWebm),
        }
        let header = read_header(&mut input)?;
        Ok(Self::new(input, header))
    }

    /// Continues from a cluster: `source` starts at byte `offset` of the file
    /// that `header` came from.
    pub fn resume(source: R, offset: u64, header: Header) -> Self {
        Self::new(Input::new(source, offset), header)
    }

    fn new(input: Input<R>, header: Header) -> Self {
        Reader {
            input,
            header,
            cluster_time: 0,
            done: false,
        }
    }

    pub fn header(&self) -> &Header {
        &self.header
    }

    fn next_packet(&mut self) -> Result<Option<Packet>> {
        while let Some((id, size)) = self.input.element()? {
            // Containers are entered by simply reading on.
            if matches!(id, SEGMENT | CLUSTER | BLOCK_GROUP) {
                continue;
            }
            let size = size.ok_or(Error::Malformed("unknown size outside a container"))?;
            match id {
                TIMECODE => self.cluster_time = uint(&self.input.payload(size)?),
                SIMPLE_BLOCK | BLOCK => {
                    let data = self.input.payload(size)?;
                    if let Some(packet) = self.packet(data)? {
                        return Ok(Some(packet));
                    }
                }
                _ => self.input.skip(size)?,
            }
        }
        Ok(None)
    }

    /// A block is: track number, a signed time relative to the cluster, flags,
    /// the frame. `None` for another track's block.
    fn packet(&self, mut block: Vec<u8>) -> Result<Option<Packet>> {
        const SHORT: Error = Error::Malformed("short block");
        let (track, len) = size_vint(&block).ok_or(SHORT)?;
        let &[high, low, flags] = block.get(len..len + 3).ok_or(SHORT)? else {
            return Err(SHORT);
        };
        if track != Some(self.header.track) {
            return Ok(None);
        }
        if flags & 0x06 != 0 {
            return Err(Error::Malformed("laced block"));
        }
        let relative = i64::from(i16::from_be_bytes([high, low]));
        let units = self.cluster_time.saturating_add_signed(relative);
        block.drain(..len + 3);
        Ok(Some(Packet {
            time: timestamp(units, self.header.timecode_scale),
            data: block,
        }))
    }
}

impl<R: Read> Iterator for Reader<R> {
    type Item = Result<Packet>;

    fn next(&mut self) -> Option<Self::Item> {
        if self.done {
            return None;
        }
        let item = self.next_packet().transpose();
        self.done = !matches!(item, Some(Ok(_)));
        item
    }
}

/// A buffered source that knows its position in the file.
#[derive(Debug)]
struct Input<R> {
    source: BufReader<R>,
    position: u64,
}

impl<R: Read> Input<R> {
    fn new(source: R, position: u64) -> Self {
        Input {
            source: BufReader::with_capacity(32 << 10, source),
            position,
        }
    }

    /// The next element's ID and size (`None` size: "unknown", as in live
    /// streams). `Ok(None)` at a clean end of the stream.
    fn element(&mut self) -> Result<Option<(u32, Option<u64>)>> {
        if self.source.fill_buf()?.is_empty() {
            return Ok(None);
        }
        let mut buf = [0; 8];
        let len = self.vint(&mut buf, 4)?;
        let id = uint(&buf[..len]) as u32;
        let len = self.vint(&mut buf, 8)?;
        let (size, _) = size_vint(&buf[..len]).ok_or(Error::Malformed("bad size"))?;
        Ok(Some((id, size)))
    }

    /// Reads one variable-length integer, marker bit included.
    fn vint(&mut self, buf: &mut [u8; 8], max: usize) -> Result<usize> {
        self.fill(&mut buf[..1])?;
        let len = buf[0].leading_zeros() as usize + 1;
        if len > max {
            return Err(Error::Malformed("integer too long"));
        }
        self.fill(&mut buf[1..len])?;
        Ok(len)
    }

    fn fill(&mut self, buf: &mut [u8]) -> Result<()> {
        self.source.read_exact(buf)?;
        self.position += buf.len() as u64;
        Ok(())
    }

    fn payload(&mut self, size: u64) -> Result<Vec<u8>> {
        if size > MAX_ELEMENT {
            return Err(Error::Malformed("element too large"));
        }
        let mut data = vec![0; size as usize];
        self.fill(&mut data)?;
        Ok(data)
    }

    fn skip(&mut self, size: u64) -> Result<()> {
        let skipped = io::copy(&mut self.source.by_ref().take(size), &mut io::sink())?;
        self.position += skipped;
        if skipped < size {
            return Err(Error::Truncated);
        }
        Ok(())
    }
}

/// Reads up to and including the first cluster's element header.
fn read_header<R: Read>(input: &mut Input<R>) -> Result<Header> {
    let mut header = Header {
        channels: 0,
        pre_skip: 0,
        duration: None,
        cues: Vec::new(),
        track: 0,
        timecode_scale: DEFAULT_TIMECODE_SCALE,
    };
    let mut segment_start = 0;
    let mut duration_units = None;
    let mut raw_cues = Vec::new();
    loop {
        let (id, size) = input.element()?.ok_or(Error::Truncated)?;
        match (id, size) {
            (SEGMENT, _) => segment_start = input.position,
            (CLUSTER, _) => break,
            (_, None) => return Err(Error::Malformed("unknown size in the header")),
            (INFO, Some(size)) => {
                for (id, data) in children(&input.payload(size)?)? {
                    match id {
                        TIMECODE_SCALE if uint(data) > 0 => header.timecode_scale = uint(data),
                        DURATION => duration_units = float(data),
                        _ => {}
                    }
                }
            }
            (TRACKS, Some(size)) => read_tracks(&input.payload(size)?, &mut header)?,
            (CUES, Some(size)) => raw_cues = read_cues(&input.payload(size)?)?,
            (_, Some(size)) => input.skip(size)?,
        }
    }
    if header.channels == 0 {
        return Err(Error::NotOpus);
    }
    header.duration = duration_units.and_then(|units| {
        Duration::try_from_secs_f64(units * header.timecode_scale as f64 / 1e9).ok()
    });
    // Cue times are in timecode units and offsets count from the segment.
    header.cues = raw_cues
        .into_iter()
        .map(|(time, offset)| Cue {
            time: timestamp(time, header.timecode_scale),
            offset: segment_start.saturating_add(offset),
        })
        .collect();
    header.cues.dedup_by_key(|cue| cue.offset);
    if !header.cues.is_sorted_by_key(|cue| (cue.time, cue.offset)) {
        header.cues.clear(); // an index that can't be searched is no index
    }
    Ok(header)
}

/// Takes the first Opus track.
fn read_tracks(data: &[u8], header: &mut Header) -> Result<()> {
    for (id, entry) in children(data)? {
        if id != TRACK_ENTRY {
            continue;
        }
        let fields = children(entry)?;
        let field = |wanted| fields.iter().find(|(id, _)| *id == wanted).map(|f| f.1);
        if field(CODEC_ID) != Some(b"A_OPUS") {
            continue;
        }
        // OpusHead: "OpusHead", version, channels, pre-skip (little endian)...
        let head = field(CODEC_PRIVATE)
            .filter(|p| p.len() >= 12 && p.starts_with(b"OpusHead"))
            .ok_or(Error::Malformed("no OpusHead"))?;
        header.channels = head[9];
        header.pre_skip = u16::from_le_bytes([head[10], head[11]]);
        header.track = field(TRACK_NUMBER).map(uint).unwrap_or(1);
        break;
    }
    Ok(())
}

/// (time, offset) pairs, still in the file's units.
fn read_cues(data: &[u8]) -> Result<Vec<(u64, u64)>> {
    let mut cues = Vec::new();
    for (id, point) in children(data)? {
        if id != CUE_POINT {
            continue;
        }
        let (mut time, mut offset) = (None, None);
        for (id, value) in children(point)? {
            match id {
                CUE_TIME => time = Some(uint(value)),
                CUE_TRACK_POSITIONS if offset.is_none() => {
                    offset = children(value)?
                        .into_iter()
                        .find(|(id, _)| *id == CUE_CLUSTER_POSITION)
                        .map(|(_, v)| uint(v));
                }
                _ => {}
            }
        }
        cues.extend(time.zip(offset));
    }
    Ok(cues)
}

/// The elements inside a payload already in memory.
fn children(data: &[u8]) -> Result<Vec<(u32, &[u8])>> {
    let mut input = Input::new(data, 0);
    let mut found = Vec::new();
    while let Some((id, size)) = input.element()? {
        let start = input.position as usize;
        let size = size.ok_or(Error::Malformed("unknown size in the header"))?;
        input.skip(size)?;
        found.push((id, &data[start..input.position as usize]));
    }
    Ok(found)
}

/// Decodes a size-style integer (marker removed) from the start of `data`,
/// with its length. The inner `None` is the reserved "unknown" value.
fn size_vint(data: &[u8]) -> Option<(Option<u64>, usize)> {
    let len = data.first()?.leading_zeros() as usize + 1;
    if len > 8 {
        return None;
    }
    let marker = 1_u64 << (7 * len);
    let value = uint(data.get(..len)?) & (marker - 1);
    Some(((value != marker - 1).then_some(value), len))
}

/// A big-endian unsigned integer of up to 8 bytes.
fn uint(data: &[u8]) -> u64 {
    data.iter()
        .fold(0, |value, &byte| (value << 8) | u64::from(byte))
}

fn float(data: &[u8]) -> Option<f64> {
    match data.len() {
        4 => Some(f64::from(f32::from_be_bytes(data.try_into().ok()?))),
        8 => Some(f64::from_be_bytes(data.try_into().ok()?)),
        _ => None,
    }
}

fn timestamp(units: u64, scale: u64) -> Duration {
    Duration::from_nanos(units.saturating_mul(scale))
}
