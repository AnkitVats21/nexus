//! Songs kept on this machine, by track id: `<dir>/<id>.webm`, as YouTube
//! sends them. A song in the cache plays from the file, with no lookup and
//! no internet; the first time it plays from its URL, it is saved in the
//! background. The least recently played go first once the folder passes
//! its size.
//!
//! The same files and rules as the hub's cache (pkg/hub/cache.go) and the
//! board's, so a folder the hub filled can be used as it is.

use crate::log;
use crate::webm::Reader;
use std::collections::HashSet;
use std::fs::{self, File};
use std::io::{self, Read};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, SystemTime};

/// Smaller is a broken download.
const MIN_BYTES: u64 = 32 << 10;
/// Longer songs (mixes, podcasts) would fill the cache.
const MAX_DURATION: Duration = Duration::from_secs(20 * 60);
const DOWNLOAD_TIMEOUT: Duration = Duration::from_secs(10 * 60);

pub struct Cache {
    dir: PathBuf,
    max_bytes: u64,
    http: ureq::Agent,
    pending: Mutex<HashSet<String>>,
}

/// YouTube ids are 11 characters; nothing that could make a path.
pub fn valid_id(id: &str) -> bool {
    (1..=32).contains(&id.len()) && id.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
}

impl Cache {
    pub fn open(dir: PathBuf, max_bytes: u64) -> io::Result<Arc<Cache>> {
        fs::create_dir_all(&dir)?;
        // Leftovers of downloads cut short.
        for entry in fs::read_dir(&dir)?.flatten() {
            if entry.path().extension().is_some_and(|e| e == "tmp") {
                let _ = fs::remove_file(entry.path());
            }
        }
        let http = ureq::AgentBuilder::new()
            .timeout_connect(Duration::from_secs(10))
            .timeout_read(Duration::from_secs(30))
            .build();
        Ok(Arc::new(Cache {
            dir,
            max_bytes,
            http,
            pending: Mutex::default(),
        }))
    }

    fn path(&self, id: &str) -> PathBuf {
        self.dir.join(format!("{id}.webm"))
    }

    /// The song's file, if it is kept; marks it played.
    pub fn get(&self, id: &str) -> Option<PathBuf> {
        if !valid_id(id) {
            return None;
        }
        let path = self.path(id);
        let file = File::options().write(true).open(&path).ok()?;
        if file.metadata().ok()?.len() < MIN_BYTES {
            return None;
        }
        let _ = file.set_modified(SystemTime::now());
        Some(path)
    }

    /// Drops a song that turned out broken.
    pub fn remove(&self, id: &str) {
        if valid_id(id) && fs::remove_file(self.path(id)).is_ok() {
            log::warn!("removed {id} from the cache: it would not play");
        }
    }

    /// Saves the song (`duration` long) from its stream URL in the
    /// background, unless it is kept or on its way, or its length is
    /// unknown or over the limit.
    pub fn fetch(self: &Arc<Self>, id: &str, url: &str, duration: Duration) {
        if !valid_id(id) || url.is_empty() || self.get(id).is_some() {
            return;
        }
        if duration.is_zero() || duration > MAX_DURATION {
            log::info!("not caching {id}: length {} s unknown or over the limit", duration.as_secs());
            return;
        }
        if !self.pending.lock().unwrap().insert(id.to_owned()) {
            return;
        }
        let (cache, id, url) = (self.clone(), id.to_owned(), url.to_owned());
        thread::Builder::new()
            .name("cache".into())
            .spawn(move || {
                match cache.download(&id, &url) {
                    Ok(bytes) => {
                        log::info!("cached {id} ({} KB)", bytes >> 10);
                        cache.evict();
                    }
                    Err(err) => log::warn!("caching {id} failed: {err}"),
                }
                cache.pending.lock().unwrap().remove(&id);
            })
            .expect("spawn a cache download");
    }

    fn download(&self, id: &str, url: &str) -> io::Result<u64> {
        // YouTube's CDN throttles to about real time without a Range header.
        let response = self
            .http
            .get(url)
            .set("Range", "bytes=0-")
            .timeout(DOWNLOAD_TIMEOUT)
            .call()
            .map_err(|err| match err {
                ureq::Error::Status(code, _) => io::Error::other(format!("HTTP {code}")),
                // The error text may carry the URL (signed): not passed on.
                ureq::Error::Transport(t) => io::Error::other(t.kind().to_string()),
            })?;
        let expected: Option<u64> = response.header("Content-Length").and_then(|n| n.parse().ok());
        let tmp = self.dir.join(format!("{id}.webm.tmp"));
        let result = (|| {
            let mut file = File::create(&tmp)?;
            let bytes = io::copy(&mut response.into_reader(), &mut file)?;
            file.sync_all()?;
            if bytes < MIN_BYTES {
                return Err(io::Error::other(format!("only {bytes} bytes")));
            }
            if expected.is_some_and(|n| n != bytes) {
                return Err(io::Error::other(format!("cut short at {bytes} of {} bytes", expected.unwrap())));
            }
            check(&tmp)?;
            fs::rename(&tmp, self.path(id))?;
            Ok(bytes)
        })();
        if result.is_err() {
            let _ = fs::remove_file(&tmp);
        }
        result
    }

    /// Removes the least recently played songs until the folder fits.
    fn evict(&self) {
        let Ok(entries) = fs::read_dir(&self.dir) else { return };
        let mut songs: Vec<(SystemTime, u64, PathBuf)> = entries
            .flatten()
            .filter(|e| e.path().extension().is_some_and(|x| x == "webm"))
            .filter_map(|e| {
                let meta = e.metadata().ok()?;
                Some((meta.modified().ok()?, meta.len(), e.path()))
            })
            .collect();
        let mut total: u64 = songs.iter().map(|s| s.1).sum();
        songs.sort();
        for (_, size, path) in songs {
            if total <= self.max_bytes {
                break;
            }
            if fs::remove_file(&path).is_ok() {
                total -= size;
                log::info!("evicted {} ({} KB)", path.display(), size >> 10);
            }
        }
    }
}

/// A saved file must at least start as a WebM/Opus song.
fn check(path: &Path) -> io::Result<()> {
    let file = File::open(path)?;
    Reader::open(file.take(4 << 20))
        .map(drop)
        .map_err(|err| io::Error::other(format!("not playable: {err}")))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn temp_dir(name: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("orbit-cache-{name}-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        dir
    }

    #[test]
    fn ids_cannot_make_paths() {
        assert!(valid_id("jHNNMj5bNQw"));
        assert!(valid_id("-8C_2BBVWk8"));
        assert!(!valid_id("../etc/passwd"));
        assert!(!valid_id("a/b"));
        assert!(!valid_id(""));
    }

    #[test]
    fn keeps_songs_and_evicts_the_oldest() {
        let dir = temp_dir("evict");
        let cache = Cache::open(dir.clone(), 100 << 10).unwrap();
        fs::write(dir.join("left.webm.tmp"), b"x").unwrap();
        drop(cache);
        let cache = Cache::open(dir.clone(), 100 << 10).unwrap();
        assert!(!dir.join("left.webm.tmp").exists(), "leftovers are cleared");

        let song = vec![0u8; 40 << 10];
        for id in ["old", "mid", "new"] {
            fs::write(cache.path(id), &song).unwrap();
            thread::sleep(Duration::from_millis(20));
        }
        fs::write(cache.path("tiny"), b"x").unwrap();
        assert!(cache.get("tiny").is_none(), "too small to be a song");
        assert!(cache.get("old").is_some()); // played: now the newest
        cache.evict();
        assert!(cache.get("mid").is_none(), "the least recently played went");
        assert!(cache.get("old").is_some() && cache.get("new").is_some());
        fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn checks_saved_files() {
        let dir = temp_dir("check");
        fs::create_dir_all(&dir).unwrap();
        let good = Path::new(env!("CARGO_MANIFEST_DIR")).join("testdata/tone.webm");
        assert!(check(&good).is_ok());
        let bad = dir.join("bad.webm");
        fs::write(&bad, vec![7u8; 64 << 10]).unwrap();
        assert!(check(&bad).is_err());
        fs::remove_dir_all(dir).unwrap();
    }
}
