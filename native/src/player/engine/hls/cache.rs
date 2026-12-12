//! A seek replaces the decoder while the previous reader may still be
//! prefetching. Share both completed chunks and in-flight requests, scoped
//! to this one opened playlist and its decryption keys.

use std::collections::{HashMap, VecDeque};
use std::sync::{Arc, Mutex, OnceLock};

pub(super) type Chunk = Arc<Vec<u8>>;
type Index = Option<usize>; // None is the init section
type Flight = Arc<OnceLock<Result<Chunk, String>>>;

const BYTES: usize = 2 << 20;
const ENTRIES: usize = 8;

#[derive(Default)]
pub(super) struct Cache(Mutex<State>);

#[derive(Default)]
struct State {
    pending: HashMap<Index, Flight>,
    ready: VecDeque<(Index, Chunk)>,
    bytes: usize,
}

impl State {
    fn get(&mut self, index: Index) -> Option<Chunk> {
        let i = self.ready.iter().position(|(key, _)| *key == index)?;
        let (_, chunk) = self.ready.remove(i)?;
        self.ready.push_back((index, chunk.clone()));
        Some(chunk)
    }

    fn keep(&mut self, index: Index, chunk: Chunk) {
        if chunk.capacity() > BYTES { return; }
        self.bytes += chunk.capacity();
        self.ready.push_back((index, chunk));
        while self.ready.len() > ENTRIES || self.bytes > BYTES {
            // Every seek needs init. Evict the least recent audio first.
            let i = usize::from(self.ready[0].0.is_none());
            self.bytes -= self.ready.remove(i).unwrap().1.capacity();
        }
    }
}

impl Cache {
    pub fn ready(&self, index: Index) -> Option<Chunk> {
        self.0.lock().unwrap().get(index)
    }

    pub fn fetch(&self, index: Index, download: impl FnOnce() -> Result<Vec<u8>, String>) -> Result<Chunk, String> {
        let flight = {
            let mut s = self.0.lock().unwrap();
            if let Some(chunk) = s.get(index) { return Ok(chunk); }
            s.pending.entry(index).or_default().clone()
        };
        // Never hold the playlist lock over HTTP. Init and audio can start
        // together, and a distant seek can pass a slow earlier request.
        let mut leader = false;
        let result = flight.get_or_init(|| {
            leader = true;
            download().map(Arc::new)
        });
        if leader {
            let mut s = self.0.lock().unwrap();
            s.pending.remove(&index);
            if let Ok(chunk) = result { s.keep(index, chunk.clone()); }
        }
        result.clone()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn bounds_both_entries_and_allocated_bytes_and_keeps_init() {
        let c = Cache::default();
        c.fetch(None, || Ok(vec![0; 20])).unwrap();
        for i in 0..20 { c.fetch(Some(i), || Ok(vec![1; 100])).unwrap(); }
        assert_eq!(c.0.lock().unwrap().ready.len(), ENTRIES);
        assert!(c.ready(Some(0)).is_none());
        let latest = c.fetch(Some(21), || Ok(vec![1; BYTES / 2])).unwrap();
        c.fetch(Some(22), || Ok(vec![1; BYTES / 2])).unwrap();
        assert!(c.ready(None).is_some());
        assert!(c.ready(Some(21)).is_none());
        assert_eq!(latest.len(), BYTES / 2, "eviction must leave readers alone");
        c.fetch(Some(23), || Ok(Vec::with_capacity(BYTES + 1))).unwrap();
        assert!(c.ready(Some(23)).is_none());
        assert!(c.0.lock().unwrap().bytes <= BYTES);
    }

    #[test]
    fn concurrent_readers_share_storage_and_failures_can_retry() {
        let c = Cache::default();
        assert!(c.fetch(Some(0), || Err("expired".into())).is_err());
        let starts = std::sync::Barrier::new(8);
        let requests = std::sync::atomic::AtomicUsize::new(0);
        std::thread::scope(|s| {
            let readers: Vec<_> = (0..8).map(|_| s.spawn(|| {
                starts.wait();
                c.fetch(Some(0), || {
                    requests.fetch_add(1, std::sync::atomic::Ordering::Relaxed);
                    Ok(vec![1; 1000])
                }).unwrap()
            })).collect();
            let chunks: Vec<_> = readers.into_iter().map(|r| r.join().unwrap()).collect();
            assert!(chunks.iter().all(|chunk| Arc::ptr_eq(chunk, &chunks[0])));
        });
        assert_eq!(requests.into_inner(), 1);
    }
}
