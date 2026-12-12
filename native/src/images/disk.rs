//! Cover files are named by account, server and URL. Only a worker writing new data
//! needs to scan the directory, on its first write and when it may be full.

use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::time::UNIX_EPOCH;

pub(super) struct Cache {
    dir: PathBuf,
    budget: u64,
    used: AtomicU64,
    scanning: AtomicBool,
}

// Charge at least a typical filesystem block per image. Thousands of tiny
// JPEGs otherwise use much more space than the sum of their file lengths.
fn cost(len: u64) -> u64 {
    len.next_multiple_of(4096)
}

impl Cache {
    pub fn new(dir: PathBuf, budget: u64) -> Arc<Self> {
        Arc::new(Self { dir, budget, used: AtomicU64::new(budget), scanning: AtomicBool::new(false) })
    }

    pub fn path(&self, key: &str) -> PathBuf {
        let d = ring::digest::digest(&ring::digest::SHA256, key.as_bytes());
        let hash = u128::from_be_bytes(d.as_ref()[..16].try_into().unwrap());
        self.dir.join(format!("{hash:032x}"))
    }

    pub fn write(&self, path: &Path, body: &[u8], expires: u64) {
        let len = cost(body.len() as u64 + 8);
        if len > self.budget { return; }
        let mut data = Vec::with_capacity(body.len() + 8);
        data.extend_from_slice(&expires.to_le_bytes());
        data.extend_from_slice(body);
        if crate::config::write_atomic(path, &data).is_err() { return; }

        // Replacements and concurrent writes can only overestimate usage.
        // Leave headroom after eviction to amortize slow directory scans.
        if self.used.fetch_add(len, Ordering::Relaxed) + len > self.budget && !self.scanning.swap(true, Ordering::Acquire) {
            self.used.store(0, Ordering::Relaxed);
            self.used.fetch_add(self.prune().unwrap_or(self.budget), Ordering::Relaxed);
            self.scanning.store(false, Ordering::Release);
        }
    }

    fn prune(&self) -> Option<u64> {
        let entries = std::fs::read_dir(&self.dir).ok()?;
        let mut files: Vec<_> = entries.flatten().filter_map(|e| {
            let name = e.file_name();
            // Ignore atomic writes still in progress and unrelated files.
            if name.len() != 32 || !name.as_encoded_bytes().iter().all(u8::is_ascii_hexdigit) { return None; }
            let m = e.metadata().ok()?;
            m.is_file().then(|| (m.modified().unwrap_or(UNIX_EPOCH), cost(m.len()), e.path()))
        }).collect();
        let mut total: u64 = files.iter().map(|f| f.1).sum();
        if total > self.budget {
            files.sort_unstable_by_key(|f| f.0);
            for (_, len, path) in files {
                if total <= self.budget - self.budget / 8 { break; }
                if std::fs::remove_file(path).is_ok() { total -= len; }
            }
        }
        Some(total)
    }
}

/// A cached file: 8 bytes of expiry (Unix seconds, little-endian), then the body.
pub(super) fn read(path: &Path) -> Option<(Arc<[u8]>, u64)> {
    let data = std::fs::read(path).ok()?;
    if data.len() <= 8 { return None; }
    let expires = u64::from_le_bytes(data[..8].try_into().ok()?);
    Some((Arc::from(&data[8..]), expires))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::temp_path;

    #[test]
    fn small_thumbnails_stay_bounded_during_a_long_session() {
        let dir = temp_path("disk-limit");
        let cache = Cache::new(dir.clone(), 8 * 4096);
        std::fs::create_dir_all(&dir).unwrap();
        let tmp = dir.join("other.tmp");
        std::fs::write(&tmp, [0; 4096]).unwrap();
        for n in 0..24 {
            let file = cache.path(&format!("server|/album/{n}"));
            cache.write(&file, &[4; 24], 123);
            assert!(cache.used.load(Ordering::Relaxed) <= cache.budget);
        }
        assert!(tmp.exists());
        assert!(std::fs::read_dir(&dir).unwrap().count() <= 9);
        let big = cache.path("big");
        cache.write(&big, &vec![0; cache.budget as usize], 123);
        assert!(!big.exists());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn reads_old_files_and_rejects_empty_or_incomplete_writes() {
        let dir = temp_path("disk-format");
        let cache = Cache::new(dir.clone(), 1 << 20);
        let file = cache.path("server|/cover");
        cache.write(&file, b"jpeg", 123);
        let (body, expiry) = read(&file).unwrap();
        assert_eq!((&*body, expiry), (b"jpeg".as_slice(), 123));
        assert_eq!(std::fs::read(&file).unwrap(), [123u64.to_le_bytes().as_slice(), b"jpeg"].concat());
        std::fs::write(&file, [0; 8]).unwrap();
        assert!(read(&file).is_none());
        std::fs::remove_dir_all(dir).unwrap();
    }
}
