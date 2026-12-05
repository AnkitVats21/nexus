//! Where decoded audio goes: 16-bit little-endian stereo at 48 kHz.

use crate::opus;
use std::io::{self, Read, Write};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

/// Stops an output at once, from another thread (pause, stop, a new song).
pub type Abort = Arc<dyn Fn() + Send + Sync>;

pub trait Output: Send {
    fn write(&mut self, pcm: &[u8]) -> io::Result<()>;
    /// Plays what was written, then closes.
    fn finish(self: Box<Self>) -> io::Result<()>;
    fn abort_handle(&self) -> Abort;
}

/// Opens an output when there is audio to play.
pub type Open = Arc<dyn Fn() -> io::Result<Box<dyn Output>> + Send + Sync>;

/// ALSA's `aplay` on `device` ("default", or "bluealsa" for the Bluetooth
/// speaker bluez-alsa last connected). A process rather than an ALSA
/// binding: nothing to link, and the Pi already has it.
pub fn aplay(device: String) -> Open {
    Arc::new(move || {
        let mut child = Command::new("aplay")
            .args(["-q", "-D", &device, "-t", "raw", "-f", "S16_LE"])
            .args(["-r", &opus::RATE.to_string(), "-c", &opus::CHANNELS.to_string()])
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::piped())
            .spawn()?;
        let stdin = child.stdin.take().expect("piped stdin");
        Ok(Box::new(Aplay {
            child: Arc::new(Mutex::new(child)),
            stdin: Some(stdin),
        }) as Box<dyn Output>)
    })
}

struct Aplay {
    child: Arc<Mutex<Child>>,
    stdin: Option<ChildStdin>,
}

impl Aplay {
    /// Waits for aplay to exit and describes how it ended, if badly. Polls,
    /// so the lock is free for an abort meanwhile.
    fn reap(&self) -> io::Result<()> {
        let status = loop {
            if let Some(status) = self.child.lock().unwrap().try_wait()? {
                break status;
            }
            thread::sleep(Duration::from_millis(20));
        };
        if status.success() {
            return Ok(());
        }
        let mut stderr = String::new();
        if let Some(mut pipe) = self.child.lock().unwrap().stderr.take() {
            let _ = pipe.read_to_string(&mut stderr);
        }
        Err(io::Error::other(format!("aplay {status}: {}", stderr.trim())))
    }
}

impl Output for Aplay {
    fn write(&mut self, pcm: &[u8]) -> io::Result<()> {
        let stdin = self.stdin.as_mut().ok_or(io::ErrorKind::BrokenPipe)?;
        stdin.write_all(pcm).map_err(|err| {
            let _ = self.child.lock().unwrap().kill();
            self.reap().err().unwrap_or(err)
        })
    }

    fn finish(mut self: Box<Self>) -> io::Result<()> {
        drop(self.stdin.take()); // end of input: aplay plays the rest and exits
        self.reap()
    }

    fn abort_handle(&self) -> Abort {
        let child = self.child.clone();
        Arc::new(move || {
            let _ = child.lock().unwrap().kill();
        })
    }
}

impl Drop for Aplay {
    fn drop(&mut self) {
        let mut child = self.child.lock().unwrap();
        if !matches!(child.try_wait(), Ok(Some(_))) {
            let _ = child.kill();
            let _ = child.wait();
        }
    }
}
