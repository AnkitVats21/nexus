//! Log lines to stderr (journald keeps them on the Pi), filtered by level.

use std::sync::atomic::{AtomicU8, Ordering};

pub const DEBUG: u8 = 0;
pub const INFO: u8 = 1;
pub const WARN: u8 = 2;
pub const ERROR: u8 = 3;

static LEVEL: AtomicU8 = AtomicU8::new(INFO);

/// Sets the level by name: debug, info, warn or error.
pub fn set_level(name: &str) -> Result<(), String> {
    let level = match name.to_ascii_lowercase().as_str() {
        "debug" => DEBUG,
        "info" => INFO,
        "warn" => WARN,
        "error" => ERROR,
        _ => return Err(format!("unknown log level {name:?}")),
    };
    LEVEL.store(level, Ordering::Relaxed);
    Ok(())
}

pub fn enabled(level: u8) -> bool {
    level >= LEVEL.load(Ordering::Relaxed)
}

#[doc(hidden)]
#[macro_export]
macro_rules! __log_at {
    ($level:expr, $tag:literal, $($arg:tt)*) => {
        if $crate::log::enabled($level) {
            eprintln!(concat!($tag, " {}"), format_args!($($arg)*));
        }
    };
}

#[doc(hidden)]
#[macro_export]
macro_rules! __debug { ($($arg:tt)*) => { $crate::__log_at!($crate::log::DEBUG, "DEBUG", $($arg)*) } }
#[doc(hidden)]
#[macro_export]
macro_rules! __info { ($($arg:tt)*) => { $crate::__log_at!($crate::log::INFO, "INFO", $($arg)*) } }
#[doc(hidden)]
#[macro_export]
macro_rules! __warn { ($($arg:tt)*) => { $crate::__log_at!($crate::log::WARN, "WARN", $($arg)*) } }
#[doc(hidden)]
#[macro_export]
macro_rules! __error { ($($arg:tt)*) => { $crate::__log_at!($crate::log::ERROR, "ERROR", $($arg)*) } }

// Used as log::info!(...) and so on.
pub use {__debug as debug, __error as error, __info as info, __warn as warn};
