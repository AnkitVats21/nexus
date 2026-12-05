//! Test files (ffmpeg, libopus):
//!   tone.webm    25 s stereo, index before the audio, 5 s clusters
//!   nocues.webm  3 s mono, index after the audio

use orbit::webm::{Error, Packet, Reader};
use std::io::{self, Read};
use std::time::Duration;

const TONE: &[u8] = include_bytes!("../testdata/tone.webm");
const NO_CUES: &[u8] = include_bytes!("../testdata/nocues.webm");

fn ms(n: u64) -> Duration {
    Duration::from_millis(n)
}

fn packets<R: Read>(reader: Reader<R>) -> Vec<Packet> {
    reader.collect::<Result<_, _>>().expect("a clean stream")
}

/// Hands out a few bytes at a time, as a network connection may.
struct Trickle<'a>(&'a [u8]);

impl Read for Trickle<'_> {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        let n = buf.len().min(7);
        self.0.read(&mut buf[..n])
    }
}

#[test]
fn reads_the_header() {
    let reader = Reader::open(TONE).unwrap();
    let header = reader.header();
    assert_eq!((header.channels, header.pre_skip), (2, 312));
    assert_eq!(header.duration.map(|d| d.as_millis()), Some(25_008));
    assert_eq!(header.cues.len(), 6);
    assert_eq!(header.cues[0].time, Duration::ZERO);
}

#[test]
fn reads_every_packet_in_order() {
    let all = packets(Reader::open(TONE).unwrap());
    assert_eq!(all.len(), 1251);
    assert_eq!(all.iter().map(|p| p.data.len()).sum::<usize>(), 205_762);
    assert!(all.windows(2).all(|w| w[0].time <= w[1].time));
    assert_eq!(all.last().unwrap().time, ms(25_001));
}

#[test]
fn works_on_a_slow_source() {
    assert_eq!(
        packets(Reader::open(Trickle(TONE)).unwrap()),
        packets(Reader::open(TONE).unwrap())
    );
}

#[test]
fn resumes_from_a_cue() {
    let header = Reader::open(TONE).unwrap().header().clone();
    for target in [0, 7_300, 12_000, 24_000] {
        let cue = header.cue_at(ms(target)).unwrap();
        assert!(cue.time <= ms(target));
        let rest = &TONE[cue.offset as usize..];
        let first = Reader::resume(rest, cue.offset, header.clone())
            .next()
            .unwrap()
            .unwrap();
        assert_eq!(first.time, cue.time, "target {target}");
    }
}

#[test]
fn file_without_an_index() {
    let reader = Reader::open(NO_CUES).unwrap();
    assert_eq!(reader.header().channels, 1);
    assert_eq!(reader.header().cue_at(ms(1000)), None);
    assert_eq!(packets(reader).len(), 151);
}

#[test]
fn a_cut_stream_is_an_error_and_then_ends() {
    let mut reader = Reader::open(&TONE[..TONE.len() / 2]).unwrap();
    let error = reader.find_map(Result::err);
    assert!(matches!(error, Some(Error::Truncated)), "{error:?}");
    assert!(reader.next().is_none());
}

#[test]
fn rejects_other_formats() {
    let result = Reader::open(&b"OggS\x00\x02 not webm"[..]);
    assert!(matches!(result, Err(Error::NotWebm)));
    assert!(matches!(Reader::open(&b""[..]), Err(Error::NotWebm)));
}

#[test]
fn damaged_input_never_panics() {
    for end in (0..2_000).step_by(3) {
        if let Ok(reader) = Reader::open(&TONE[..end]) {
            reader.for_each(drop);
        }
    }
    for at in 0..1_500 {
        let mut bytes = TONE[..8_000].to_vec();
        bytes[at] ^= 0xFF;
        if let Ok(reader) = Reader::open(&bytes[..]) {
            reader.for_each(drop);
        }
    }
}
