//! Opus decoding with libopus: the three functions Orbit needs, declared by
//! hand rather than through a bindings crate.

use std::ffi::c_int;
use std::fmt;
use std::ptr::NonNull;

/// Orbit always decodes to 48 kHz stereo (libopus mixes mono up).
pub const RATE: u32 = 48_000;
pub const CHANNELS: usize = 2;
/// The longest Opus packet: 120 ms.
pub const MAX_FRAME: usize = 5760;

#[repr(C)]
struct OpusDecoder {
    _private: [u8; 0],
}

extern "C" {
    fn opus_decoder_create(fs: i32, channels: c_int, error: *mut c_int) -> *mut OpusDecoder;
    fn opus_decode(
        st: *mut OpusDecoder,
        data: *const u8,
        len: i32,
        pcm: *mut i16,
        frame_size: c_int,
        decode_fec: c_int,
    ) -> c_int;
    fn opus_decoder_destroy(st: *mut OpusDecoder);
}

/// A libopus error code.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Error(pub i32);

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "opus error {}", self.0)
    }
}

impl std::error::Error for Error {}

pub struct Decoder(NonNull<OpusDecoder>);

// The decoder is only used from one thread at a time (&mut self).
unsafe impl Send for Decoder {}

impl Decoder {
    pub fn new() -> Result<Self, Error> {
        let mut code = 0;
        // SAFETY: valid rate and channel count; libopus writes `code`.
        let raw = unsafe { opus_decoder_create(RATE as i32, CHANNELS as c_int, &mut code) };
        match NonNull::new(raw) {
            Some(dec) if code == 0 => Ok(Decoder(dec)),
            _ => Err(Error(code)),
        }
    }

    /// Decodes one packet into `pcm` (interleaved stereo) and returns the
    /// samples per channel written.
    pub fn decode(&mut self, packet: &[u8], pcm: &mut [i16]) -> Result<usize, Error> {
        if packet.is_empty() {
            return Err(Error(-1)); // OPUS_BAD_ARG; an empty packet means "lost"
        }
        let frames = (pcm.len() / CHANNELS) as c_int;
        // SAFETY: the pointers and lengths come from live slices, and libopus
        // writes at most `frames` samples per channel.
        let n = unsafe {
            opus_decode(
                self.0.as_ptr(),
                packet.as_ptr(),
                packet.len() as i32,
                pcm.as_mut_ptr(),
                frames,
                0,
            )
        };
        if n < 0 {
            return Err(Error(n));
        }
        Ok(n as usize)
    }
}

impl Drop for Decoder {
    fn drop(&mut self) {
        // SAFETY: created by opus_decoder_create, destroyed once.
        unsafe { opus_decoder_destroy(self.0.as_ptr()) }
    }
}
