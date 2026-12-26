//! Cover art: fetched with the session on a worker, decoded, and kept by URL.
//! `CoverArt` in the web app shows the muted surface (and the entity's
//! initial once a fetch fails) until the image decodes; [`Images::get_lazy`]
//! gives the view what it needs to do the same.
//!
//! Covers are decoded and resized on the worker to the device pixels they're
//! drawn at (`object-fit: cover`, a Lanczos filter, as a browser's
//! high-quality downscale), so the GPU draws them 1:1: crisp, and a 48 px
//! thumbnail costs 9 KB instead of a full-size bitmap and its mips. Decoded
//! covers and encoded bytes are both bounded in bytes, least recently used
//! out first. Encoded bytes also go to a disk cache that honours the server's
//! `Cache-Control: max-age` (covers are `private, max-age=86400`), as
//! Chromium's HTTP cache does for the Electron app, so a relaunch shows Home's
//! covers at once.

use std::borrow::Cow;
use std::collections::{BTreeMap, HashMap, HashSet, VecDeque};
use std::sync::atomic::{AtomicBool, AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Condvar, Mutex, OnceLock};

mod disk;
mod viewport;

use rune::{Image, ImageCache};

use crate::api::Client;
use crate::net::LateWaker;

#[derive(Clone)]
enum Slot {
    Ready(Picture),
    Failed,
}

/// What a cover shows right now.
pub enum Cover {
    /// Fetching or decoding: the muted surface.
    Loading,
    Ready(Picture),
    /// No image: the placeholder with the entity's initial.
    Failed,
}

/// The pixels a cover is decoded to.
#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Fit {
    /// Its natural size, at most [`UNSIZED_MAX`] px a side.
    Natural,
    /// `w`×`h` device pixels, cropped to fill them (`object-fit: cover`),
    /// with the box's longer side in points (an SVG's raster size).
    Cover(u32, u32, f32),
    /// The top-left `w`×`h` pixels of the natural size, one pixel a point:
    /// what a CSS background at its own size shows in a `w`×`h` box.
    Corner(u32, u32),
}

/// A decoded cover, ready to draw.
#[derive(Clone)]
pub struct Picture(rune::Pixels);

impl Picture {
    pub fn pixels(&self) -> &rune::Pixels {
        &self.0
    }

    /// Its size in pixels.
    pub fn size(&self) -> Option<[u32; 2]> {
        let (w, h) = self.0.size();
        (w > 0 && h > 0).then_some([w, h])
    }
}

/// Budget in bytes of pixels. Large, high-DPI grids can fill this with
/// visible art alone, so the viewport limits the largest decode sizes.
const DECODED_BUDGET: usize = 32 << 20;
/// Keep about one recently browsed grid warm while the window rests. Covers
/// used by the current view stay even when they take more than this.
const IDLE_DECODED_BUDGET: usize = 8 << 20;
/// Encoded cover bytes kept in memory (to resize again for another size);
/// the disk cache keeps them all for their `max-age` anyway.
const ENCODED_BUDGET: usize = 8 << 20;
/// The disk cache's size; the oldest files go past it.
const DISK_BUDGET: u64 = 256 << 20;
/// Without a size, covers decode at most this many pixels a side.
const UNSIZED_MAX: u32 = 512;

/// A byte-bounded least-recently-used map.
struct Lru<V> {
    /// Each entry with its size and the tick it was last used at.
    map: HashMap<String, (V, usize, u64)>,
    /// Keys by the tick they were last used at, oldest first.
    order: BTreeMap<u64, String>,
    tick: u64,
    bytes: usize,
    budget: usize,
}

impl<V: Clone> Lru<V> {
    fn new(budget: usize) -> Lru<V> {
        Lru { map: HashMap::new(), order: BTreeMap::new(), tick: 0, bytes: 0, budget }
    }

    fn get(&mut self, key: &str) -> Option<V> {
        self.tick += 1;
        let (v, _, used) = self.map.get_mut(key)?;
        let k = self.order.remove(used).unwrap_or_else(|| key.to_string());
        *used = self.tick;
        self.order.insert(self.tick, k);
        Some(v.clone())
    }

    fn put(&mut self, key: String, value: V, bytes: usize) {
        self.put_keeping(key, value, bytes, &HashSet::new(), |_, _| false);
    }

    fn put_keeping(&mut self, key: String, value: V, bytes: usize, visible: &HashSet<String>, keep_preview: impl Fn(&Self, &str) -> bool) {
        self.remove(&key);
        self.tick += 1;
        self.bytes += bytes;
        self.order.insert(self.tick, key.clone());
        self.map.insert(key, (value, bytes, self.tick));
        while self.bytes > self.budget && self.order.len() > 1 {
            // Prefer a cold entry, including a late arrival from another page.
            // Even if estimates were low, never grow the cache to pin a view.
            let (&tick, _) = self.order.iter().find(|(_, k)| {
                !visible.contains(*k) && !keep_preview(self, k)
            }).or_else(|| self.order.iter().find(|(_, k)| !visible.contains(*k)))
                .or_else(|| self.order.first_key_value()).unwrap();
            let k = self.order.remove(&tick).unwrap();
            if let Some((_, b, _)) = self.map.remove(&k) {
                self.bytes -= b;
            }
        }
    }

    fn remove(&mut self, key: &str) -> Option<V> {
        let (v, b, used) = self.map.remove(key)?;
        self.bytes -= b;
        self.order.remove(&used);
        Some(v)
    }

    fn clear(&mut self) {
        self.map.clear();
        self.order.clear();
        self.bytes = 0;
    }
}

struct Decoded {
    slots: Lru<Slot>,
    /// Queue and worker identities must survive bitmap eviction.
    loading: HashSet<String>,
    visible: HashSet<String>,
    /// Last ready square per painted source URL. Only keys, never extra pixels.
    squares: HashMap<String, String>,
    /// Old key to requested key until the new size is ready.
    replacing: HashMap<String, String>,
}

impl Decoded {
    fn new() -> Self {
        Self {
            slots: Lru::new(DECODED_BUDGET), loading: HashSet::new(), visible: HashSet::new(),
            squares: HashMap::new(), replacing: HashMap::new(),
        }
    }

    fn preview(&self, url: &str, fit: Fit) -> Option<(&String, &Picture)> {
        // Never stretch a corner crop, an unsized header or a different aspect.
        if !matches!(fit, Fit::Cover(w, h, _) if w == h) { return None; }
        let key = self.squares.get(url)?;
        let (Slot::Ready(pic), ..) = self.slots.map.get(key)? else { return None };
        Some((key, pic))
    }

    fn publish(&mut self, key: String, slot: Slot, bytes: usize) {
        self.loading.remove(&key);
        // A failed fallback decode retained no pixels.
        let cost = if matches!(slot, Slot::Failed) { 64 } else { bytes };
        // Several workers can finish between frames. Only a ready replacement
        // can take over for the preview when making room for the next arrival.
        self.slots.put_keeping(key, slot, cost, &self.visible, |slots, old| {
            self.replacing.get(old).is_some_and(|next| !matches!(slots.map.get(next), Some((Slot::Ready(_), ..))))
        });
    }
}

impl Lru<Slot> {
    /// Evict old bitmaps in LRU order, keeping this view and negative lookups.
    fn trim_idle(&mut self, before_view: u64, visible: &HashSet<String>, replacing: &HashMap<String, String>) {
        if self.bytes <= IDLE_DECODED_BUDGET { return; }
        self.order.retain(|&tick, key| {
            if self.bytes <= IDLE_DECODED_BUDGET || tick > before_view || visible.contains(key)
                || replacing.contains_key(key) || !matches!(self.map[key].0, Slot::Ready(_)) {
                return true;
            }
            let (_, bytes, _) = self.map.remove(key).unwrap();
            self.bytes -= bytes;
            false
        });
    }
}

/// Workers take the job at the back first. Headers go there immediately.
/// Covers enter at the front once painted. A full queue drops excess
/// covers, which can ask again on the next arrival.
struct Stack<J: Task = Job> {
    jobs: Mutex<VecDeque<J>>,
    ready: Condvar,
    /// Workers start with the first job, and stop with the cache.
    started: std::sync::Once,
    closed: AtomicBool,
}

/// Cover jobs waiting at most (a few screens of rows).
const MAX_QUEUED: usize = 192;
/// Cover workers: fetches mostly wait on the network (and the server on
/// TIDAL's CDN for a cover it hasn't cached), so more run than Chromium's
/// six HTTP/1.1 connections a host; over HTTP/2 it asks for every cover in
/// view at once.
const WORKERS: usize = 8;

/// A job on the [`Stack`].
trait Task: Send + 'static {
    fn run(self);
    /// Dropped unrun after scrolling away or passing `MAX_QUEUED`.
    fn dropped(self);
}

impl<J: Task> Stack<J> {
    fn new() -> Arc<Stack<J>> {
        Arc::new(Stack { jobs: Mutex::new(VecDeque::new()), ready: Condvar::new(), started: std::sync::Once::new(), closed: AtomicBool::new(false) })
    }

    fn start(self: &Arc<Stack<J>>) {
        for n in 0..WORKERS {
            let s = self.clone();
            std::thread::Builder::new().name(format!("lumen-img-{n}")).spawn(move || s.work()).ok();
        }
    }

    fn work(&self) {
        loop {
            let job = {
                let mut jobs = self.jobs.lock().unwrap();
                loop {
                    if self.closed.load(Ordering::Acquire) {
                        return;
                    }
                    if let Some(job) = jobs.pop_back() {
                        break job;
                    }
                    jobs = self.ready.wait(jobs).unwrap();
                }
            };
            job.run();
        }
    }

    fn close(&self) {
        self.closed.store(true, Ordering::Release);
        self.jobs.lock().unwrap().clear();
        self.ready.notify_all();
    }

    /// Queues `job`: at the back when `urgent`, else at the front.
    fn push(self: &Arc<Stack<J>>, job: J, urgent: bool) {
        self.started.call_once(|| self.start());
        let dropped = {
            let mut jobs = self.jobs.lock().unwrap();
            if urgent { jobs.push_back(job) } else { jobs.push_front(job) }
            if jobs.len() > MAX_QUEUED { jobs.pop_front() } else { None }
        };
        self.ready.notify_one();
        if let Some(old) = dropped {
            old.dropped();
        }
    }
}

type InFlight = Arc<(Mutex<Option<Option<Arc<[u8]>>>>, Condvar)>;

struct Shared {
    /// Keyed by size and path, not server: [`Images::set_client`] clears it.
    decoded: Mutex<Decoded>,
    encoded: Mutex<Lru<Arc<[u8]>>>,
    /// Coalesces concurrent fetches for the same `(generation, base|url)` across workers.
    in_flight: Mutex<HashMap<(u64, String), InFlight>>,
    /// A cover finished since the app last looked ([`Images::take_arrived`]).
    arrived: AtomicBool,
    /// Moves with each server ([`Images::set_client`]): a job for an
    /// earlier one keeps its cover to itself, or a path both servers have
    /// would show the old server's cover.
    generation: AtomicU64,
}

impl Shared {
    /// One poll picks up every cover that finished since the last one.
    fn notify(&self, waker: &LateWaker) {
        if !self.arrived.swap(true, Ordering::Release) {
            waker.wake();
        }
    }

    /// Singleflight lookup/fetch of encoded bytes for `(generation, mem_key)`:
    /// if another worker in the same session generation is already reading disk
    /// or hitting the network for the same URL, wait for its result instead of
    /// issuing a duplicate request.
    fn fetch_encoded(
        self: &Arc<Self>,
        mem_key: &str,
        generation: u64,
        load: impl FnOnce() -> Option<Arc<[u8]>>,
    ) -> Option<Arc<[u8]>> {
        {
            let mut enc = self.encoded.lock().unwrap();
            if self.generation.load(Ordering::Acquire) == generation
                && let Some(b) = enc.get(mem_key)
            {
                return Some(b);
            }
        }
        let flight_key = (generation, mem_key.to_string());
        let slot = {
            let mut inflight = self.in_flight.lock().unwrap();
            if let Some(existing) = inflight.get(&flight_key).cloned() {
                drop(inflight);
                let mut guard = existing.0.lock().unwrap();
                while guard.is_none() {
                    guard = existing.1.wait(guard).unwrap();
                }
                return guard.clone().flatten();
            }
            let fresh = Arc::new((Mutex::new(None), Condvar::new()));
            inflight.insert(flight_key.clone(), fresh.clone());
            fresh
        };
        struct Guard {
            shared: Arc<Shared>,
            key: (u64, String),
            slot: InFlight,
            result: Option<Option<Arc<[u8]>>>,
        }
        impl Drop for Guard {
            fn drop(&mut self) {
                self.shared.in_flight.lock().unwrap().remove(&self.key);
                let mut done = self.slot.0.lock().unwrap();
                *done = Some(self.result.take().unwrap_or(None));
                self.slot.1.notify_all();
            }
        }
        let mut guard = Guard { shared: self.clone(), key: flight_key, slot, result: None };
        // Re-check in case a previous leader populated `encoded` just before we inserted.
        {
            let mut enc = self.encoded.lock().unwrap();
            if self.generation.load(Ordering::Acquire) == generation
                && let Some(b) = enc.get(mem_key)
            {
                guard.result = Some(Some(b.clone()));
                return Some(b);
            }
        }
        let res = load();
        guard.result = Some(res.clone());
        res
    }
}

#[derive(Default)]
struct ImageSession {
    client: Option<Client>,
    account: Option<Arc<str>>,
}

pub struct Images {
    /// Lazily initialized only if an SVG or fallback format needs Rune's own decoder.
    cache: Arc<OnceLock<ImageCache>>,
    shared: Arc<Shared>,
    jobs: Arc<Stack>,
    session: Mutex<ImageSession>,
    viewport: viewport::Viewport,
    waker: LateWaker,
    sync: AtomicBool,
    /// The window's device pixels per point, as the last view ran.
    scale: AtomicU32,
    /// The decoded cache's last tick before the current view requested art.
    before_view: AtomicU64,
    disk: Option<Arc<disk::Cache>>,
}

impl Images {
    pub fn new(waker: LateWaker) -> Images {
        let disk = (rune::tooling::headless_run().is_none() && std::env::var_os("LUMEN_NO_DISK_CACHE").is_none())
            .then(|| disk::Cache::new(crate::config::data_dir().join("Cache").join("covers"), DISK_BUDGET));
        Images {
            cache: Arc::new(OnceLock::new()),
            shared: Arc::new(Shared {
                decoded: Mutex::new(Decoded::new()),
                encoded: Mutex::new(Lru::new(ENCODED_BUDGET)),
                in_flight: Mutex::new(HashMap::new()),
                arrived: AtomicBool::new(false),
                generation: AtomicU64::new(0),
            }),
            jobs: Stack::new(),
            session: Mutex::default(),
            viewport: Default::default(),
            waker,
            sync: Default::default(),
            scale: AtomicU32::new(1.0f32.to_bits()),
            before_view: AtomicU64::new(0),
            disk,
        }
    }

    /// Whether a cover finished (loaded or failed) since the last call: the
    /// view runs again to show it. The waker only runs `poll`, which commits
    /// nothing unless something says it changed, so a cover that arrived with
    /// nothing else going on stayed on its placeholder.
    pub fn take_arrived(&self) -> bool {
        self.shared.arrived.swap(false, Ordering::AcqRel)
    }


    /// The server covers are fetched from (its session included).
    pub fn set_client(&self, client: Option<Client>) {
        let mut session = self.session.lock().unwrap();
        *session = ImageSession { client, account: None };
        self.invalidate();
    }

    /// The same private URL can resolve to different art for two users.
    /// Keep a signed-in user's disk hits across launches, never across users.
    pub fn set_account(&self, account: Option<&str>) {
        let mut session = self.session.lock().unwrap();
        if session.account.as_deref() != account {
            session.account = account.map(Arc::from);
            self.invalidate();
        }
    }

    fn invalidate(&self) {
        // Before the clear: a job checks it under the same lock it writes in.
        self.shared.generation.fetch_add(1, Ordering::AcqRel);
        self.jobs.jobs.lock().unwrap().clear();
        *self.shared.decoded.lock().unwrap() = Decoded::new();
        self.viewport.clear();
        self.shared.encoded.lock().unwrap().clear();
    }

    /// Fetch and decode inline, for deterministic headless scenes.
    pub fn set_sync(&self, sync: bool) {
        self.sync.store(sync, Ordering::Relaxed);
    }

    /// Mark the start of the root view, including its virtual rows.
    pub fn begin_view(&self, scale: f32) {
        self.before_view.store(self.shared.decoded.lock().unwrap().slots.tick, Ordering::Relaxed);
        if scale.is_finite() && scale > 0.0 {
            self.scale.store(scale.to_bits(), Ordering::Relaxed);
        }
    }

    /// Rune's idle/hidden callback. Leave encoded bytes and the active
    /// budget alone so returning to a page can reuse downloads.
    pub fn rest(&self) {
        let mut decoded = self.shared.decoded.lock().unwrap();
        let Decoded { slots, visible, replacing, .. } = &mut *decoded;
        slots.trim_idle(self.before_view.load(Ordering::Relaxed), visible, replacing);
    }

    fn scale(&self) -> f32 {
        f32::from_bits(self.scale.load(Ordering::Relaxed))
    }

    /// The cover at `url` at its natural size (at most 512 px a side).
    pub fn get(&self, url: &str) -> Cover {
        self.request(url, Fit::Natural, true)
    }

    /// Retain the source aspect ratio for the 200 pt list header.
    pub fn header(&self, url: &str) -> Cover {
        let pixels = (self.scale() * 200.0).ceil() as u32;
        self.get(&crate::api::media::thumbnail_url(url, pixels))
    }

    /// Only read the cache while building the view. Rune can build several
    /// screens of virtual rows before it knows which boxes will be painted.
    fn get_lazy(&self, url: &str, fit: Fit) -> Cover {
        if self.sync.load(Ordering::Relaxed) {
            return self.request(url, fit, false);
        }
        let fit = self.viewport.fit(fit, self.scale());
        let key = Self::key(url, fit);
        let mut decoded = self.shared.decoded.lock().unwrap();
        let slot = if decoded.visible.contains(&key) {
            decoded.slots.get(&key)
        } else {
            // Merely mounting an overscan tile must not refresh its age.
            decoded.slots.map.get(&key).map(|(slot, ..)| slot.clone())
        };
        if let Some(Slot::Ready(pic)) = slot { return Cover::Ready(pic); }
        if let Some((_, pic)) = decoded.preview(url, fit) { return Cover::Ready(pic.clone()); }
        drop(decoded);
        if slot.is_some() || self.session.lock().unwrap().client.is_none() {
            Cover::Failed
        } else {
            Cover::Loading
        }
    }

    /// A cover drawn `w`×`h` points: decoded at those device pixels, cropped
    /// to fill them as `object-fit: cover` does.
    pub fn sized(&self, w: f32, h: f32) -> Fit {
        let s = self.scale();
        Fit::Cover((w * s).round().max(1.0) as u32, (h * s).round().max(1.0) as u32, w.max(h))
    }

    fn url(url: &str, fit: Fit) -> Cow<'_, str> {
        match fit {
            Fit::Cover(w, h, _) => crate::api::media::thumbnail_url(url, w.max(h)),
            // A corner depends on the original image's scale and crop.
            Fit::Natural | Fit::Corner(..) => Cow::Borrowed(url),
        }
    }

    fn key(url: &str, fit: Fit) -> String {
        match fit {
            Fit::Natural => url.to_string(),
            Fit::Cover(w, h, _) => {
                let url = crate::api::media::thumbnail_key(url, w.max(h));
                format!("{w}x{h}@{url}")
            }
            Fit::Corner(w, h) => format!("tl{w}x{h}@{url}"),
        }
    }

    fn request(&self, url: &str, fit: Fit, urgent: bool) -> Cover {
        let key = Self::key(url, fit);
        let session = self.session.lock().unwrap();
        let mut decoded = self.shared.decoded.lock().unwrap();
        if let Some(slot) = decoded.slots.get(&key) {
            return match slot {
                Slot::Ready(picture) => Cover::Ready(picture),
                Slot::Failed => Cover::Failed,
            };
        }
        let Some(client) = &session.client else { return Cover::Failed };
        if !decoded.loading.insert(key.clone()) { return Cover::Loading; }
        drop(decoded);
        let job = Job {
            client: client.for_session(),
            account: session.account.clone(),
            generation: self.shared.generation.load(Ordering::Acquire),
            url: Self::url(url, fit).into_owned(),
            key,
            fit,
            scale: self.scale(),
            cache: self.cache.clone(),
            shared: self.shared.clone(),
            waker: self.waker.clone(),
            disk: self.disk.clone(),
        };
        drop(session);
        if self.sync.load(Ordering::Relaxed) {
            job.run();
            return self.request(url, fit, urgent);
        }
        self.jobs.push(job, urgent);
        Cover::Loading
    }
}

impl Drop for Images {
    fn drop(&mut self) {
        self.jobs.close();
    }
}

struct Job {
    client: Client,
    account: Option<Arc<str>>,
    /// [`Shared::generation`] when it was asked for.
    generation: u64,
    url: String,
    key: String,
    fit: Fit,
    scale: f32,
    cache: Arc<OnceLock<ImageCache>>,
    shared: Arc<Shared>,
    waker: LateWaker,
    disk: Option<Arc<disk::Cache>>,
}

impl Task for Job {
    fn run(self) {
        Job::run(self);
    }

    /// Release only this session's waiting slot, outside the queue lock.
    fn dropped(self) {
        let mut decoded = self.shared.decoded.lock().unwrap();
        if self.current() {
            decoded.loading.remove(&self.key);
        }
    }
}

impl Job {
    fn run(self) {
        if !self.current() { return; }
        let encoded = self.encoded();
        if !self.current() { return; }
        let (slot, bytes) = match encoded {
            Some(bytes) => self.decode(&bytes),
            None => (Slot::Failed, 64),
        };
        let mut decoded = self.shared.decoded.lock().unwrap();
        if !self.current() {
            return;
        }
        decoded.publish(self.key.clone(), slot, bytes);
        drop(decoded);
        self.shared.notify(&self.waker);
    }

    /// Still for the server the cache holds covers of. Ask with `decoded`
    /// locked: [`Images::set_client`] moves on before it clears that.
    fn current(&self) -> bool {
        self.shared.generation.load(Ordering::Acquire) == self.generation
    }

    /// The cover's encoded bytes: memory, then disk while fresh, then the
    /// server (a stale disk copy stands in if the server can't answer).
    /// Concurrent requests for the same URL coalesce on [`Shared::in_flight`].
    fn encoded(&self) -> Option<Arc<[u8]>> {
        let mem_key = format!("{:?}|{}|{}", self.account, self.client.base(), self.url);
        self.shared.fetch_encoded(&mem_key, self.generation, || {
            let file = self.disk.as_ref().map(|d| d.path(&mem_key));
            let stale = file.as_deref().and_then(disk::read);
            if let Some((bytes, expires)) = &stale
                && *expires > now_secs()
            {
                let mut enc = self.shared.encoded.lock().unwrap();
                if self.current() {
                    enc.put(mem_key.clone(), bytes.clone(), bytes.len());
                }
                return Some(bytes.clone());
            }
            match self.client.bytes_reply(&self.url) {
                Ok(reply) if !reply.body.is_empty() => {
                    let max_age = max_age(reply.cache_control.as_deref());
                    let b: Arc<[u8]> = Arc::from(reply.body);
                    {
                        let mut enc = self.shared.encoded.lock().unwrap();
                        if self.current() {
                            enc.put(mem_key.clone(), b.clone(), b.len());
                        }
                    }
                    if self.current() && let (Some(cache), Some(f)) = (&self.disk, &file) {
                        if let Some(age) = max_age {
                            cache.write(f, &b, now_secs().saturating_add(age));
                        } else if stale.is_some() {
                            let _ = std::fs::remove_file(f);
                        }
                    }
                    Some(b)
                }
                // Keep an offline fallback for transient failures only.
                Err(e) if e.status == 0 || e.status >= 500 => stale.map(|(bytes, _)| bytes),
                _ => None,
            }
        })
    }

    fn rune_cache(&self) -> &ImageCache {
        self.cache.get_or_init(|| ImageCache::new(self.waker.as_waker()))
    }

    fn decode(&self, bytes: &[u8]) -> (Slot, usize) {
        let svg = bytes[..bytes.len().min(512)].windows(4).any(|s| s == b"<svg");
        if svg {
            // A corner stays whole: Rune keeps an SVG's pixels to itself
            // (the mock server's covers; real ones are JPEG or PNG).
            let pt = match self.fit {
                Fit::Cover(_, _, pt) => pt,
                Fit::Natural | Fit::Corner(..) => UNSIZED_MAX as f32 / self.scale,
            };
            let px = (pt * self.scale) as usize;
            // Rune rasterizes it, with mips: a third more than its pixels.
            return (Self::ready(self.rune_cache().svg(bytes.to_vec(), pt, self.scale)), px * px * 16 / 3);
        }
        let Ok(img) = image::load_from_memory(bytes) else {
            // A format the decoder here lacks: hand it to Rune's.
            return (Self::ready(self.rune_cache().load(bytes.to_vec())), 256 * 256 * 16 / 3);
        };
        if img.width() == 0 || img.height() == 0 {
            return (Slot::Failed, 64);
        }
        let (out, w, h) = fit_dynamic(img, self.fit);
        // Decoded at the device pixels it's drawn at, so it draws 1:1 and
        // needs no mips: the pixels as they are (`Pixels::set`), one buffer.
        // `ImageCache::rgba` premultiplied a copy and built a mip chain, a
        // third again as much, for every cover held.
        let n = (w * h * 4) as usize;
        let pixels = rune::Pixels::new();
        pixels.set(w, h, out);
        (Slot::Ready(Picture(pixels)), n)
    }

    /// An `ImageCache` image once its worker has it: its pixels keep it alive.
    fn ready(image: Image) -> Slot {
        match image.wait() {
            Ok(_) => Slot::Ready(Picture(image.pixels().clone())),
            Err(_) => Slot::Failed,
        }
    }
}

fn rgb_to_rgba(rgb: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity((rgb.len() / 3) * 4);
    for px in rgb.as_chunks::<3>().0 {
        out.extend_from_slice(&[px[0], px[1], px[2], 255]);
    }
    out
}

fn cover_crop(iw: u32, ih: u32, w: u32, h: u32) -> (u32, u32, u32, u32) {
    let k = (w as f32 / iw as f32).max(h as f32 / ih as f32);
    let (cw, ch) = (((w as f32 / k).round() as u32).clamp(1, iw), ((h as f32 / k).round() as u32).clamp(1, ih));
    let (x, y) = ((iw - cw) / 2, (ih - ch) / 2);
    (x, y, cw, ch)
}

fn natural_size(iw: u32, ih: u32) -> (u32, u32) {
    if iw.max(ih) <= UNSIZED_MAX {
        return (iw, ih);
    }
    let k = UNSIZED_MAX as f32 / iw.max(ih) as f32;
    (((iw as f32 * k).round() as u32).max(1), ((ih as f32 * k).round() as u32).max(1))
}

/// Resize/crop a decoded image in its native RGB8 or RGBA8 layout with
/// `image::imageops::resize` (Lanczos3), expanding RGB8 → RGBA8 only on the
/// final target pixels (bit-identical to expanding first, with less memory
/// and work for opaque JPEG/PNG covers).
fn fit_dynamic(img: image::DynamicImage, fit: Fit) -> (Vec<u8>, u32, u32) {
    match img {
        image::DynamicImage::ImageRgb8(rgb) => fit_rgb(rgb, fit),
        image::DynamicImage::ImageRgba8(rgba) => {
            let (out, w, h) = fit_pixels(rgba, fit);
            (out.into_raw(), w, h)
        }
        other => {
            let (out, w, h) = fit_pixels(other.into_rgba8(), fit);
            (out.into_raw(), w, h)
        }
    }
}

fn fit_rgb(rgb: image::RgbImage, fit: Fit) -> (Vec<u8>, u32, u32) {
    let (iw, ih) = rgb.dimensions();
    match fit {
        Fit::Cover(w, h, _) if (w, h) == (iw, ih) => (rgb_to_rgba(rgb.as_raw()), w, h),
        Fit::Cover(w, h, _) => {
            let (x, y, cw, ch) = cover_crop(iw, ih, w, h);
            let view = image::imageops::crop_imm(&rgb, x, y, cw, ch);
            let small = if (cw, ch) == (w, h) {
                view.to_image()
            } else {
                image::imageops::resize(&*view, w, h, image::imageops::FilterType::Lanczos3)
            };
            (rgb_to_rgba(small.as_raw()), w, h)
        }
        Fit::Natural => {
            let (nw, nh) = natural_size(iw, ih);
            let out = if (nw, nh) == (iw, ih) {
                rgb_to_rgba(rgb.as_raw())
            } else {
                let small = image::imageops::resize(&rgb, nw, nh, image::imageops::FilterType::Lanczos3);
                rgb_to_rgba(small.as_raw())
            };
            (out, nw, nh)
        }
        Fit::Corner(cw, ch) => {
            let (nw, nh) = natural_size(iw, ih);
            let (w, h) = (nw.min(cw), nh.min(ch));
            let cropped = if (nw, nh) == (iw, ih) {
                image::imageops::crop_imm(&rgb, 0, 0, w, h).to_image()
            } else {
                let nat = image::imageops::resize(&rgb, nw, nh, image::imageops::FilterType::Lanczos3);
                image::imageops::crop_imm(&nat, 0, 0, w, h).to_image()
            };
            (rgb_to_rgba(cropped.as_raw()), w, h)
        }
    }
}

/// A decoded cover's pixels for `fit`, with their size.
fn fit_pixels(rgba: image::RgbaImage, fit: Fit) -> (image::RgbaImage, u32, u32) {
    match fit {
        Fit::Cover(w, h, _) if (w, h) == rgba.dimensions() => (rgba, w, h),
        Fit::Cover(w, h, _) => (cover_fill(&rgba, w, h), w, h),
        Fit::Natural => natural(rgba),
        Fit::Corner(cw, ch) => {
            let (img, w, h) = natural(rgba);
            let (w, h) = (w.min(cw), h.min(ch));
            (image::imageops::crop_imm(&img, 0, 0, w, h).to_image(), w, h)
        }
    }
}

/// The natural size, scaled down to at most [`UNSIZED_MAX`] px a side.
fn natural(rgba: image::RgbaImage) -> (image::RgbaImage, u32, u32) {
    let (iw, ih) = rgba.dimensions();
    let (w, h) = natural_size(iw, ih);
    if (w, h) == (iw, ih) {
        return (rgba, iw, ih);
    }
    (image::imageops::resize(&rgba, w, h, image::imageops::FilterType::Lanczos3), w, h)
}

/// `object-fit: cover`: scale `src` to cover `w`×`h`, crop the centred
/// overflow, with a Lanczos filter.
fn cover_fill(src: &image::RgbaImage, w: u32, h: u32) -> image::RgbaImage {
    let (iw, ih) = src.dimensions();
    let (x, y, cw, ch) = cover_crop(iw, ih, w, h);
    let view = image::imageops::crop_imm(src, x, y, cw, ch);
    if (cw, ch) == (w, h) {
        return view.to_image();
    }
    // Resized from the crop in place, not a copy of it (the same pixels).
    image::imageops::resize(&*view, w, h, image::imageops::FilterType::Lanczos3)
}

fn now_secs() -> u64 {
    (crate::core::dates::now_ms() / 1000).max(0) as u64
}

/// `max-age` from `Cache-Control`; None when the reply mustn't be stored.
fn max_age(cc: Option<&str>) -> Option<u64> {
    let cc = cc?.to_ascii_lowercase();
    if cc.contains("no-store") || cc.contains("no-cache") {
        return None;
    }
    cc.split(',').find_map(|d| d.trim().strip_prefix("max-age=")?.trim().parse::<u64>().ok()).filter(|&a| a > 0)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_batch_of_finished_covers_wakes_the_window_once_per_poll() {
        use crate::api::testing::{MockServer, Res};
        use std::sync::atomic::AtomicUsize;
        let server = MockServer::with_handler(|_| Res::new(404));
        let wakes = Arc::new(AtomicUsize::new(0));
        let counter = wakes.clone();
        let waker = LateWaker::default();
        waker.set(Arc::new(move || { counter.fetch_add(1, Ordering::Relaxed); }));
        let mut images = Images::new(waker);
        images.disk = None;
        images.set_client(Some(server.client()));
        images.set_sync(true);
        for path in ["/one", "/two"] {
            assert!(matches!(images.get(path), Cover::Failed));
        }
        assert_eq!(wakes.load(Ordering::Relaxed), 1);
        assert!(images.take_arrived());
        assert!(!images.take_arrived());
        assert!(matches!(images.get("/three"), Cover::Failed));
        assert_eq!(wakes.load(Ordering::Relaxed), 2);
        assert!(images.take_arrived());
    }

    #[test]
    fn an_exact_size_thumbnail_reuses_its_rgba_buffer() {
        let rgba = image::RgbaImage::new(64, 64);
        let ptr = rgba.as_ptr();
        let (pixels, w, h) = fit_dynamic(rgba.into(), Fit::Cover(64, 64, 32.0));
        assert_eq!((w, h), (64, 64));
        assert_eq!(pixels.as_ptr(), ptr);
    }

    #[test]
    fn playlist_and_library_share_one_thumbnail_even_across_device_scales() {
        use crate::api::testing::{MockServer, Res};
        let mut png = std::io::Cursor::new(Vec::new());
        image::DynamicImage::new_rgb8(64, 64).write_to(&mut png, image::ImageFormat::Png).unwrap();
        let server = MockServer::with_handler(move |_| Res::new(200).bytes(png.get_ref().clone()));
        let mut images = Images::new(LateWaker::default());
        images.disk = None;
        images.set_client(Some(server.client()));
        images.set_sync(true);
        let url = "/api/albums/a/cover";
        for scale in [1.0, 2.0, 3.0] {
            images.begin_view(scale);
            let fit = images.sized(32., 32.);
            for path in [url, "/api/albums/a/cover?size=64"] {
                let Cover::Ready(pic) = images.get_lazy(path, fit) else { panic!("missing image") };
                assert_eq!(pic.size(), Some([(32. * scale) as u32; 2]));
            }
        }
        assert_eq!(images.shared.decoded.lock().unwrap().slots.map.len(), 3);
        assert_eq!(Images::url(url, Fit::Natural), url);
        assert_eq!(Images::url(url, Fit::Corner(24, 24)), url);
        let paths: Vec<_> = server.requests().into_iter().map(|r| r.path).collect();
        assert_eq!(paths, ["/api/albums/a/cover?size=64", "/api/albums/a/cover?size=128"]);
    }

    #[test]
    fn private_covers_are_scoped_to_the_account_in_memory_and_on_disk() {
        use crate::api::testing::{MockServer, Res, temp_path};
        let mut png = std::io::Cursor::new(Vec::new());
        image::DynamicImage::new_rgb8(16, 16).write_to(&mut png, image::ImageFormat::Png).unwrap();
        let server = MockServer::start(vec![
            Res::new(200).header("Cache-Control", "private, max-age=600").bytes(png.into_inner()),
            Res::new(403),
        ]);
        let dir = temp_path("account-covers");
        let mut images = Images::new(LateWaker::default());
        images.disk = Some(disk::Cache::new(dir.clone(), DISK_BUDGET));
        images.set_client(Some(server.client()));
        images.set_sync(true);
        let url = "/api/albums/private/cover";
        images.set_account(Some("one"));
        assert!(matches!(images.get(url), Cover::Ready(_)));
        images.set_account(Some("two"));
        assert!(matches!(images.get(url), Cover::Failed));
        images.set_account(None);
        assert!(matches!(images.get(url), Cover::Failed));
        images.set_account(Some("one"));
        assert!(matches!(images.get(url), Cover::Ready(_)));
        assert_eq!(server.requests().len(), 3);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn switching_servers_discards_queued_jobs_before_fetch() {
        use crate::api::testing::MockServer;
        let server = MockServer::start(vec![]);
        let images = Images::new(LateWaker::default());
        images.jobs.started.call_once(|| {}); // hold workers
        images.set_client(Some(server.client()));
        images.get("/a");
        images.get("/b");
        let started = images.jobs.jobs.lock().unwrap().pop_back().unwrap();
        images.set_client(None);
        started.run();
        assert!(images.jobs.jobs.lock().unwrap().is_empty());
        assert!(server.requests().is_empty());
        assert!(images.shared.decoded.lock().unwrap().slots.map.is_empty());
    }

    #[test]
    fn max_age_reads_cache_control() {
        assert_eq!(max_age(Some("private, max-age=86400")), Some(86400));
        assert_eq!(max_age(Some("private, no-store")), None);
        assert_eq!(max_age(Some("public")), None);
        assert_eq!(max_age(None), None);
    }

    #[test]
    fn the_lru_keeps_its_byte_budget() {
        let mut l: Lru<u8> = Lru::new(100);
        l.put("a".into(), 1, 60);
        l.put("b".into(), 2, 30);
        assert_eq!(l.get("a"), Some(1)); // a is now the most recent
        l.put("c".into(), 3, 30);
        assert!(l.map.contains_key("a") && l.map.contains_key("c") && !l.map.contains_key("b"));
        assert!(l.bytes <= 100);
    }

    #[test]
    fn the_lru_forgets_and_replaces_entries() {
        let mut l: Lru<u8> = Lru::new(100);
        l.put("a".into(), 1, 40);
        l.put("a".into(), 2, 50);
        assert_eq!((l.get("a"), l.bytes, l.order.len()), (Some(2), 50, 1));
        assert_eq!(l.remove("a"), Some(2));
        assert_eq!((l.bytes, l.order.len(), l.map.len()), (0, 0, 0));
        assert_eq!(l.get("a"), None);
    }

    #[test]
    fn resting_keeps_the_current_view_pending_work_and_encoded_art() {
        let images = Images::new(LateWaker::default());
        let ready = || Slot::Ready(Picture(rune::Pixels::new()));
        let cost = IDLE_DECODED_BUDGET + 1;
        {
            let mut decoded = images.shared.decoded.lock().unwrap();
            decoded.loading.insert("pending".into());
            let lru = &mut decoded.slots;
            lru.put("failed".into(), Slot::Failed, 64);
            lru.put("visible".into(), ready(), cost);
            lru.put("old".into(), ready(), cost);
        }
        images.shared.encoded.lock().unwrap().put("old".into(), Arc::from([1u8]), 1);
        images.begin_view(1.0);
        assert!(matches!(images.get("visible"), Cover::Ready(_)));
        images.rest();
        let decoded = images.shared.decoded.lock().unwrap();
        let lru = &decoded.slots;
        assert!(matches!(lru.map["visible"].0, Slot::Ready(_)));
        assert!(decoded.loading.contains("pending"));
        assert!(matches!(lru.map["failed"].0, Slot::Failed));
        assert!(!lru.map.contains_key("old"));
        assert_eq!((lru.bytes, lru.order.len(), lru.budget), (cost + 64, 2, DECODED_BUDGET));
        assert_eq!(images.shared.encoded.lock().unwrap().bytes, 1);
        assert!(!images.take_arrived());
    }

    #[test]
    fn resting_evicts_the_coldest_covers_and_leaves_a_warm_cache() {
        let mut lru = Lru::new(DECODED_BUDGET);
        for key in ["a", "b", "c"] {
            lru.put(key.into(), Slot::Ready(Picture(rune::Pixels::new())), IDLE_DECODED_BUDGET / 2);
        }
        lru.get("a");
        lru.trim_idle(lru.tick, &HashSet::new(), &HashMap::new());
        assert_eq!(lru.bytes, IDLE_DECODED_BUDGET);
        assert!(!lru.map.contains_key("b"));
        assert!(lru.get("c").is_some() && lru.get("a").is_some());
        assert_eq!(lru.order.len(), lru.map.len());
    }

    struct Probe(u32, Arc<Mutex<Vec<(u32, bool)>>>);

    impl Task for Probe {
        fn run(self) {
            self.1.lock().unwrap().push((self.0, true));
        }
        fn dropped(self) {
            self.1.lock().unwrap().push((self.0, false));
        }
    }

    #[test]
    fn the_stack_runs_the_newest_first_and_drops_the_oldest() {
        let stack: Arc<Stack<Probe>> = Stack::new();
        let log = Arc::new(Mutex::new(Vec::new()));
        // Held so nothing starts: the queue fills as a fast scroll would fill it.
        stack.started.call_once(|| {});
        for n in 0..MAX_QUEUED as u32 + 3 {
            stack.push(Probe(n, log.clone()), true);
        }
        assert_eq!(*log.lock().unwrap(), vec![(0, false), (1, false), (2, false)]);
        log.lock().unwrap().clear();
        let s = stack.clone();
        let worker = std::thread::spawn(move || s.work());
        while stack.jobs.lock().unwrap().len() > 0 {
            std::thread::yield_now();
        }
        stack.close();
        worker.join().unwrap();
        let ran: Vec<u32> = log.lock().unwrap().iter().map(|&(n, _)| n).collect();
        assert_eq!(ran.first(), Some(&(MAX_QUEUED as u32 + 2)));
        assert!(ran.windows(2).all(|w| w[0] > w[1]));
    }

    #[test]
    fn cover_fill_resizes_the_crop_in_place() {
        let src = image::RgbaImage::from_fn(300, 200, |x, y| image::Rgba([(x * 7 % 256) as u8, (y * 13 % 256) as u8, ((x + y) % 256) as u8, 255]));
        let copied = image::imageops::crop_imm(&src, 50, 0, 200, 200).to_image();
        let expected = image::imageops::resize(&copied, 64, 64, image::imageops::FilterType::Lanczos3);
        assert!(cover_fill(&src, 64, 64) == expected, "the same pixels as from a copy");
    }

    #[test]
    fn rgb_and_rgba_resize_produce_identical_pixels() {
        let rgb = image::RgbImage::from_fn(300, 200, |x, y| image::Rgb([(x * 7 % 256) as u8, (y * 13 % 256) as u8, ((x + y) % 256) as u8]));
        let rgba = image::DynamicImage::ImageRgb8(rgb.clone()).into_rgba8();
        for fit in [Fit::Cover(64, 64, 64.0), Fit::Cover(200, 200, 200.0), Fit::Natural, Fit::Corner(32, 32)] {
            let a = fit_dynamic(image::DynamicImage::ImageRgb8(rgb.clone()), fit);
            let b = fit_dynamic(image::DynamicImage::ImageRgba8(rgba.clone()), fit);
            assert_eq!(a, b, "RGB8 and RGBA8 paths diverged for {fit:?}");
        }
        let big_rgb = image::RgbImage::from_fn(800, 600, |x, y| image::Rgb([(x % 256) as u8, (y % 256) as u8, 42]));
        let big_rgba = image::DynamicImage::ImageRgb8(big_rgb.clone()).into_rgba8();
        for fit in [Fit::Natural, Fit::Corner(32, 32), Fit::Cover(96, 96, 96.0)] {
            let a = fit_dynamic(image::DynamicImage::ImageRgb8(big_rgb.clone()), fit);
            let b = fit_dynamic(image::DynamicImage::ImageRgba8(big_rgba.clone()), fit);
            assert_eq!(a, b, "large RGB8 and RGBA8 paths diverged for {fit:?}");
        }
    }

    #[test]
    fn singleflight_coalesces_concurrent_fetches() {
        let shared = Arc::new(Shared {
            decoded: Mutex::new(Decoded::new()),
            encoded: Mutex::new(Lru::new(ENCODED_BUDGET)),
            in_flight: Mutex::new(HashMap::new()),
            arrived: AtomicBool::new(false),
            generation: AtomicU64::new(0),
        });
        let calls = Arc::new(AtomicU32::new(0));
        let barrier = Arc::new(std::sync::Barrier::new(4));
        let mut handles = Vec::new();
        for _ in 0..4 {
            let s = shared.clone();
            let c = calls.clone();
            let b = barrier.clone();
            handles.push(std::thread::spawn(move || {
                b.wait();
                s.fetch_encoded("http://x|/cover/1", 0, || {
                    c.fetch_add(1, Ordering::SeqCst);
                    std::thread::sleep(std::time::Duration::from_millis(30));
                    let data: Arc<[u8]> = Arc::from(b"cover-bytes".as_slice());
                    s.encoded.lock().unwrap().put("http://x|/cover/1".into(), data.clone(), data.len());
                    Some(data)
                })
            }));
        }
        let results: Vec<_> = handles.into_iter().map(|h| h.join().unwrap()).collect();
        assert_eq!(calls.load(Ordering::SeqCst), 1, "concurrent workers should coalesce into one fetch");
        for r in results {
            assert_eq!(r.as_deref(), Some(b"cover-bytes".as_slice()));
        }
    }

    #[test]
    fn singleflight_isolates_across_session_generation_change() {
        let shared = Arc::new(Shared {
            decoded: Mutex::new(Decoded::new()),
            encoded: Mutex::new(Lru::new(ENCODED_BUDGET)),
            in_flight: Mutex::new(HashMap::new()),
            arrived: AtomicBool::new(false),
            generation: AtomicU64::new(0),
        });
        let entered = Arc::new(std::sync::Barrier::new(2));
        let release = Arc::new(std::sync::Barrier::new(2));
        let s0 = shared.clone();
        let e0 = entered.clone();
        let r0 = release.clone();
        let old_job = std::thread::spawn(move || {
            s0.fetch_encoded("http://x|/cover/same", 0, || {
                e0.wait();
                r0.wait();
                None
            })
        });
        // Wait until the gen-0 fetch is in flight, then advance the session generation.
        entered.wait();
        shared.generation.store(1, Ordering::Release);
        let new_bytes = shared.fetch_encoded("http://x|/cover/same", 1, || Some(Arc::from(b"new-session".as_slice())));
        release.wait();
        assert_eq!(old_job.join().unwrap(), None);
        assert_eq!(new_bytes.as_deref(), Some(b"new-session".as_slice()));
    }

    #[test]
    fn a_corner_is_the_natural_sizes_top_left() {
        let src = image::RgbaImage::from_fn(1024, 600, |x, y| image::Rgba([(x % 256) as u8, (y % 256) as u8, 7, 255]));
        let (natural_px, ..) = fit_pixels(src.clone(), Fit::Natural);
        let (out, w, h) = fit_pixels(src, Fit::Corner(32, 32));
        assert_eq!((w, h, out.dimensions()), (32, 32, (32, 32)));
        assert!(out == image::imageops::crop_imm(&natural_px, 0, 0, 32, 32).to_image(), "the same pixels the whole cover drew there");
        // A cover smaller than the box keeps its own size.
        let (out, w, h) = fit_pixels(image::RgbaImage::new(20, 40), Fit::Corner(32, 32));
        assert_eq!((w, h, out.dimensions()), (20, 32, (20, 32)));
    }

    #[test]
    fn cover_fill_crops_to_the_box() {
        let src = image::RgbaImage::from_pixel(200, 100, image::Rgba([1, 2, 3, 255]));
        let out = cover_fill(&src, 48, 48);
        assert_eq!(out.dimensions(), (48, 48));
    }
}

#[cfg(test)]
mod bench;
