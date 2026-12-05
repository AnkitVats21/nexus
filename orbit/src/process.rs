//! Running the small tools Orbit drives (amixer, bluetoothctl), each with a
//! time limit.

use std::io::{self, Read};
use std::process::{Command, Stdio};
use std::thread;
use std::time::{Duration, Instant};

/// Whether `program` is on the PATH.
pub fn found(program: &str) -> bool {
    std::env::var_os("PATH").is_some_and(|path| {
        std::env::split_paths(&path).any(|dir| dir.join(program).is_file())
    })
}

/// Runs `program` and returns its output (stdout and stderr together, as a
/// person would see them). Killed after `limit`; a failure carries the
/// output.
pub fn run(program: &str, args: &[&str], limit: Duration) -> io::Result<String> {
    let mut child = Command::new(program)
        .args(args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()?;
    // Read both pipes on threads, so a chatty tool can't fill one and stall.
    let mut stdout = child.stdout.take().expect("piped");
    let mut stderr = child.stderr.take().expect("piped");
    let out = thread::spawn(move || {
        let mut s = String::new();
        let _ = stdout.read_to_string(&mut s);
        s
    });
    let err = thread::spawn(move || {
        let mut s = String::new();
        let _ = stderr.read_to_string(&mut s);
        s
    });
    let deadline = Instant::now() + limit;
    let status = loop {
        if let Some(status) = child.try_wait()? {
            break Some(status);
        }
        if Instant::now() >= deadline {
            let _ = child.kill();
            let _ = child.wait();
            break None;
        }
        thread::sleep(Duration::from_millis(20));
    };
    let mut text = out.join().unwrap_or_default();
    text.push_str(&err.join().unwrap_or_default());
    match status {
        Some(status) if status.success() => Ok(text),
        Some(status) => Err(io::Error::other(format!(
            "{program} {}: {status}: {}",
            args.first().unwrap_or(&""),
            text.trim()
        ))),
        None => Err(io::Error::new(
            io::ErrorKind::TimedOut,
            format!("{program} {}: no answer in {} s", args.first().unwrap_or(&""), limit.as_secs()),
        )),
    }
}
