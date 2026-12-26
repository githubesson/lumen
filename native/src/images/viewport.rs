//! Collect the covers Rune actually paints, including clipped edges, before
//! deciding what to fetch. A virtual row may scroll into view without a commit.
use std::cell::{Cell, RefCell};
use std::rc::Rc;

use super::*;
use crate::app::App;

const ART_BUDGET: u64 = DECODED_BUDGET as u64 - (2 << 20);

fn estimated_bytes(fit: Fit, edge: u32) -> u64 {
    let n = match fit {
        Fit::Cover(w, h, _) => w.max(h).min(edge),
        Fit::Corner(w, h) => w.max(h),
        Fit::Natural => UNSIZED_MAX,
    };
    u64::from(n).pow(2) * 16 / 3
}

struct Art {
    url: String,
    fit: Fit,
    generation: u64,
}

#[derive(Default)]
pub(super) struct Viewport {
    painted: RefCell<Vec<Rc<Art>>>,
    previous: RefCell<Vec<Rc<Art>>>,
    edge: Cell<Option<u32>>,
}

impl Viewport {
    pub(super) fn clear(&self) {
        self.painted.borrow_mut().clear();
        self.previous.borrow_mut().clear();
        self.edge.set(None);
    }

    /// Keep small thumbnails sharp. On very large displays, cap only the
    /// longest edges, preserving aspect ratio and the crop. Both lookup
    /// and submission use these device dimensions in the cache key.
    pub(super) fn fit(&self, fit: Fit, scale: f32) -> Fit {
        let (Some(edge), Fit::Cover(w, h, _)) = (self.edge.get(), fit) else { return fit };
        if w.max(h) <= edge { return fit; }
        let k = edge as f32 / w.max(h) as f32;
        let size = |n| (n as f32 * k).round().max(1.0) as u32;
        Fit::Cover(size(w), size(h), edge as f32 / scale)
    }

    /// Budget for square SVGs including mipmaps, and leave 2 MiB for a
    /// natural-size header. Use coarse steps so an extra partial row doesn't
    /// change every cache key by a few pixels. Count duplicates conservatively.
    fn edge_for(&self, painted: &[Rc<Art>]) -> Option<u32> {
        let current = self.edge.get().unwrap_or(u32::MAX);
        let fits = |edge: u32| {
            let bytes: u64 = painted.iter().map(|art| estimated_bytes(art.fit, edge)).sum();
            // Tighten immediately. Require 20% spare room before growing
            // again as a clipped row scrolls in and out.
            bytes <= if edge > current { ART_BUDGET * 4 / 5 } else { ART_BUDGET }
        };
        if fits(u32::MAX) { return None; }
        [1024, 768, 512, 448, 384, 320, 256, 192, 160, 128, 96, 64, 32, 16, 8, 4, 2, 1]
            .into_iter().find(|&edge| fits(edge))
    }
}

impl Images {
    /// Look up the current bitmap and track its box together. Even ready tiles
    /// participate so another scroller using the same key can leave safely.
    pub fn lazy(&self, base: rune::El, url: &str, fit: Fit) -> (rune::El, Cover) {
        let state = self.get_lazy(url, fit);
        if self.sync.load(Ordering::Relaxed) { return (base, state); }
        let art = Rc::new(Art {
            url: url.to_owned(),
            fit,
            generation: self.shared.generation.load(Ordering::Acquire),
        });
        let tile = base.on_paint(move |app: &App, seen| {
            if seen && app.images.shared.generation.load(Ordering::Acquire) == art.generation {
                app.images.viewport.painted.borrow_mut().push(art.clone());
            }
        });
        (tile, state)
    }

    /// Called by the root after its descendants, including virtual rows.
    pub fn end_frame(&self) {
        let mut painted = self.viewport.painted.borrow_mut();
        let mut previous = self.viewport.previous.borrow_mut();
        if painted.len() == previous.len() && painted.iter().zip(previous.iter()).all(|(a, b)| Rc::ptr_eq(a, b)) {
            painted.clear();
            return;
        }
        std::mem::swap(&mut *painted, &mut *previous);
        painted.clear();

        let edge = self.viewport.edge_for(&previous);
        if self.viewport.edge.replace(edge) != edge {
            // The new size might already be cached, with no worker to wake us.
            self.shared.notify(&self.waker);
        }
        let scale = self.scale();
        let mut visible = HashSet::with_capacity(previous.len());
        let mut squares = HashMap::with_capacity(previous.len());
        let mut replacing = HashMap::new();
        let mut needed = Vec::new();
        let mut upgrades = Vec::new();
        let mut transition_bytes = 0;
        {
            let decoded = self.shared.decoded.lock().unwrap();
            for art in previous.iter() {
                let fit = self.viewport.fit(art.fit, scale);
                let key = Self::key(&art.url, fit);
                let cached = decoded.slots.map.get(&key);
                if let Some((Slot::Ready(_), bytes, _)) = cached {
                    if matches!(fit, Fit::Cover(w, h, _) if w == h) {
                        squares.insert(art.url.clone(), key.clone());
                    }
                    if visible.insert(key) { transition_bytes += *bytes as u64; }
                    continue;
                }
                if !visible.insert(key.clone()) { continue; }
                // A failed size suppresses retries. Keep both its negative
                // entry and any usable preview in the transition budget.
                let request = cached.is_none() && !decoded.loading.contains(&key);
                if let Some((_, bytes, _)) = cached { transition_bytes += *bytes as u64; }
                if let Some((old, _)) = decoded.preview(&art.url, fit) {
                    // Keep the original URL (including versions and signatures)
                    // through every frame of a drag, even if a job is cancelled.
                    squares.insert(art.url.clone(), old.clone());
                    replacing.insert(old.clone(), key);
                    transition_bytes += decoded.slots.map[old].1 as u64;
                    if request { upgrades.push((&art.url, fit)); }
                } else if cached.is_none() {
                    transition_bytes += estimated_bytes(fit, u32::MAX);
                    if request { needed.push((&art.url, fit)); }
                }
            }
        }

        // Only waiting lazy jobs can be cancelled. A worker can already be
        // using the same download at another size. Never drop under the lock.
        let mut stale = Vec::new();
        let room = {
            let mut jobs = self.jobs.jobs.lock().unwrap();
            for i in (0..jobs.len()).rev() {
                if jobs[i].fit != Fit::Natural && !visible.contains(&jobs[i].key) {
                    stale.push(jobs.remove(i).unwrap());
                }
            }
            MAX_QUEUED - jobs.len()
        };
        {
            let mut decoded = self.shared.decoded.lock().unwrap();
            decoded.squares = squares;
            decoded.replacing = replacing;
            decoded.visible = visible;
        }
        for job in stale { job.dropped(); }
        // A wall of thumbnails can exceed the queue. Fill the next batch
        // on the next arrival. Fill empty tiles first unless doing so could
        // evict previews. Then shrink the existing bitmaps to make room.
        if transition_bytes > ART_BUDGET {
            std::mem::swap(&mut needed, &mut upgrades);
        }
        for (url, fit) in needed.into_iter().chain(upgrades).take(room) {
            self.request(url, fit, false);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res};
    use rune::{Env, Runtime, el};

    fn artwork() -> Res {
        let mut png = std::io::Cursor::new(Vec::new());
        image::DynamicImage::new_rgb8(16, 16).write_to(&mut png, image::ImageFormat::Png).unwrap();
        Res::new(200).bytes(png.into_inner())
    }

    fn fixture() -> App {
        fixture_on(&MockServer::start(vec![artwork()]))
    }

    fn fixture_on(server: &MockServer) -> App {
        let mut app = App::for_tests(Some(server.client()));
        app.images.disk = None;
        app.images.jobs.started.call_once(|| {}); // drive the real jobs in batches
        app.images.set_client(app.client.clone());
        app
    }

    fn queued(app: &App) -> Vec<String> {
        app.images.jobs.jobs.lock().unwrap().iter().map(|j| j.key.clone()).collect()
    }

    fn settle(rt: &mut Runtime<App>) -> usize {
        settle_checking(rt, |_| {})
    }

    fn settle_checking(rt: &mut Runtime<App>, check: impl FnMut(&Runtime<App>)) -> usize {
        let count = drain(rt, check);
        let decoded = rt.state.images.shared.decoded.lock().unwrap();
        for key in &decoded.visible {
            assert!(matches!(decoded.slots.map.get(key), Some((Slot::Ready(_), ..))), "{key}");
        }
        count
    }

    fn drain(rt: &mut Runtime<App>, mut check: impl FnMut(&Runtime<App>)) -> usize {
        let mut keys = HashSet::new();
        loop {
            let im = &rt.state.images;
            for _ in 0..8 {
                let Some(job) = im.jobs.jobs.lock().unwrap().pop_back() else { break };
                assert!(keys.insert(job.key.clone()), "decoded twice at rest: {}", job.key);
                job.run();
            }
            rt.frame(1.0 / 60.0);
            check(rt);
            let im = &rt.state.images;
            if queued(&rt.state).is_empty() && !im.shared.arrived.load(Ordering::Acquire) {
                break;
            }
        }
        let im = &rt.state.images;
        im.rest();
        rt.invalidate();
        rt.frame(1.0 / 60.0);
        check(rt);
        assert!(queued(&rt.state).is_empty());
        let decoded = rt.state.images.shared.decoded.lock().unwrap();
        assert!(decoded.loading.is_empty());
        assert!(!decoded.visible.is_empty());
        assert!(decoded.slots.bytes <= DECODED_BUDGET);
        keys.len()
    }

    #[test]
    fn late_work_cannot_displace_a_visible_picture_or_a_loading_key() {
        let mut decoded = Decoded::new();
        decoded.slots.budget = 100;
        decoded.visible.insert("shown".into());
        decoded.loading.insert("pending".into());
        let pic = || Slot::Ready(Picture(rune::Pixels::new()));
        decoded.publish("shown".into(), pic(), 60);
        decoded.publish("late".into(), pic(), 60);
        assert!(decoded.slots.map.contains_key("shown"));
        assert!(!decoded.slots.map.contains_key("late"));
        assert!(decoded.loading.contains("pending"));
        decoded.visible.clear();
        decoded.publish("pending".into(), pic(), 60);
        assert!(!decoded.slots.map.contains_key("shown"));
        assert!(decoded.loading.is_empty());
    }

    #[test]
    fn previews_share_the_budget_and_yield_to_their_own_replacements() {
        let mut decoded = Decoded::new();
        decoded.slots.budget = 100;
        let pic = || Slot::Ready(Picture(rune::Pixels::new()));
        for (old, next) in [("a1", "a2"), ("b1", "b2")] {
            decoded.publish(old.into(), pic(), 50);
            decoded.visible.insert(next.into());
            decoded.replacing.insert(old.into(), next.into());
        }
        decoded.publish("late".into(), pic(), 50);
        assert!(!decoded.slots.map.contains_key("late"));
        decoded.publish("b2".into(), pic(), 50);
        assert!(decoded.slots.map.contains_key("a1"));
        assert!(!decoded.slots.map.contains_key("b1"));
        decoded.publish("a2".into(), pic(), 50);
        assert!(decoded.slots.map.contains_key("a2"));
        assert!(decoded.slots.map.contains_key("b2"));
        assert_eq!(decoded.slots.bytes, 100);
    }

    #[test]
    fn failed_replacement_does_not_release_its_preview_under_pressure() {
        let mut decoded = Decoded::new();
        decoded.slots.budget = 164;
        let pic = || Slot::Ready(Picture(rune::Pixels::new()));
        decoded.publish("preview".into(), pic(), 50);
        decoded.publish("cold".into(), pic(), 50);
        decoded.visible.insert("target".into());
        decoded.replacing.insert("preview".into(), "target".into());
        decoded.publish("target".into(), Slot::Failed, 0);
        decoded.publish("late".into(), pic(), 50);
        assert!(decoded.slots.map.contains_key("preview"));
        assert!(!decoded.slots.map.contains_key("cold"));
        assert_eq!(decoded.slots.bytes, 164);
        decoded.publish("target".into(), pic(), 100);
        assert!(!decoded.slots.map.contains_key("preview"));
        assert_eq!(decoded.slots.bytes, 150);
    }

    #[test]
    fn more_visible_thumbnails_than_queue_slots_load_in_batches() {
        let mut rt = Runtime::new(fixture(), |app, cx| {
            let im = &app.images;
            im.begin_view(cx.env().scale);
            let theme = app.theme();
            el().size(320., 320.)
                .children((0..225).map(|i| {
                    let url = format!("/thumb/{i}");
                    crate::ui::cover_art(&theme, im, Some(&url), "", 20., 20., 0.)
                        .absolute((i % 15) as f32 * 20., (i / 15) as f32 * 20.)
                }))
                .on_paint(|app: &App, _| app.images.end_frame())
        }, (320., 320.), Env::new(true, 1.));
        rt.poll = crate::app::spec().poll;
        rt.reduced_motion = true;
        rt.frame(0.);
        assert_eq!(queued(&rt.state).len(), MAX_QUEUED);
        assert_eq!(settle(&mut rt), 225);
    }

    #[test]
    fn clipped_edges_reused_nodes_and_shared_keys() {
        let mut rt = Runtime::new(fixture(), |app, cx| {
            let im = &app.images;
            im.begin_view(cx.env().scale);
            let tile = |url, y| {
                crate::ui::cover_art(&app.theme(), im, Some(url), "", 100., 100., 0.).absolute(0., y)
            };
            let url = if app.pending_invites == 0 { "/a" } else { "/b" };
            // The root always fills the window. A smaller inner viewport
            // leaves both edges partly visible while /past is still in the window.
            let viewport = el().size(100., 100.).clip_soft(0.).absolute(30., 100.)
                .child(tile(url, 95.).key("bottom"))
                .child(tile(url, -92.).key("top"))
                .child(tile("/past", 110.).key("past"));
            el().child(viewport).on_paint(|app: &App, _| app.images.end_frame())
        }, (300., 300.), Env::new(true, 1.25));
        rt.poll = crate::app::spec().poll;
        rt.reduced_motion = true;
        rt.frame(0.);
        let elements = rt.elements();
        let height = |key| elements.iter().find(|e| e.key.as_deref() == Some(key)).unwrap().visible[3];
        assert!((1.0..10.0).contains(&height("bottom")));
        assert!((1.0..10.0).contains(&height("top")));
        assert_eq!(height("past"), 0.);
        assert_eq!(queued(&rt.state), ["125x125@/a"]);
        rt.state.pending_invites = 1;
        rt.invalidate();
        rt.frame(0.);
        assert_eq!(queued(&rt.state), ["125x125@/b"]);
        let started = rt.state.images.jobs.jobs.lock().unwrap().pop_back().unwrap();
        rt.invalidate();
        rt.frame(0.);
        assert!(queued(&rt.state).is_empty(), "a worker already owns this key");
        rt.state.images.set_account(Some("new"));
        rt.invalidate();
        rt.frame(0.);
        started.run();
        assert_eq!(queued(&rt.state), ["125x125@/b"]);
        assert_eq!(settle(&mut rt), 1);
        rt.set_viewport((300., 300.), 2.);
        rt.frame(0.);
        assert_eq!(queued(&rt.state), ["200x200@/b"]);
        let im = &rt.state.images;
        let fit = im.sized(100., 100.);
        assert!(matches!(im.get_lazy("/b", fit), Cover::Ready(pic) if pic.size() == Some([125, 125])));
        assert!(matches!(im.get_lazy("/b?v=2", fit), Cover::Loading));
        assert!(matches!(im.get_lazy("/b", Fit::Corner(32, 32)), Cover::Loading));
        assert!(matches!(im.get_lazy("/b", im.sized(40., 20.)), Cover::Loading));
        assert_eq!(settle(&mut rt), 1);
        let im = &rt.state.images;
        assert!(matches!(im.get_lazy("/b", fit), Cover::Ready(pic) if pic.size() == Some([200, 200])));
        im.set_account(Some("different"));
        assert!(matches!(im.get_lazy("/b", im.sized(90., 90.)), Cover::Loading));
    }

    fn playlists(count: usize, viewport: (f32, f32)) -> Runtime<App> {
        playlists_in(fixture(), count, viewport)
    }

    fn playlists_in(mut app: App, count: usize, viewport: (f32, f32)) -> Runtime<App> {
        use crate::api::{Me, Playlist};
        use crate::app::Session;
        use crate::route::{History, Location};
        app.session = Session::SignedIn(Me {
            id: "fixture".into(), username: "fixture".into(), role: Default::default(), must_reset_password: false,
        });
        app.history = History::new(Location::parse("/playlists"));
        app.playlists.set((0..count).map(|i| {
            serde_json::from_value::<Playlist>(serde_json::json!({
                "id":i.to_string(), "name":format!("List {i}"), "custom_cover":"v1"
            })).unwrap()
        }).collect());
        let mut rt = Runtime::new(app, crate::app::view, viewport, Env::new(true, 2.));
        rt.poll = crate::app::spec().poll;
        rt.reduced_motion = true;
        rt.set_wheel_glide(false);
        for _ in 0..6 { rt.frame(1. / 60.); }
        rt
    }

    // Inspect the actual bitmap children while workers are held, independently
    // of which cache keys the scheduler currently considers visible.
    fn grid(rt: &Runtime<App>) -> (HashSet<String>, HashSet<String>) {
        let nodes = rt.elements();
        let mut visible = HashSet::new();
        let mut loaded = HashSet::new();
        for (i, card) in nodes.iter().enumerate() {
            let Some(id) = card.key.as_deref().and_then(|k| k.strip_prefix("playlist-card-")) else { continue };
            let tile = &nodes[i + 1];
            if card.exiting || tile.visible[2] <= 0. || tile.visible[3] <= 0. { continue; }
            visible.insert(id.to_string());
            if nodes.get(i + 2).is_some_and(|pic| pic.parent == Some(i + 1) && pic.text.is_none()) {
                loaded.insert(id.to_string());
            }
        }
        (visible, loaded)
    }

    fn finish_grid(rt: &mut Runtime<App>) {
        let (visible, mut loaded) = grid(rt);
        settle_checking(rt, |rt| {
            let (now, pictures) = grid(rt);
            assert_eq!(now, visible);
            assert!(loaded.is_subset(&pictures), "lost a displayed bitmap during replacement");
            loaded = pictures;
            assert!(rt.state.images.shared.decoded.lock().unwrap().slots.bytes <= DECODED_BUDGET);
        });
        assert_eq!(loaded, visible);
    }

    #[test]
    fn resizing_keeps_loaded_cards_through_a_drag_and_worker_batches() {
        let mut rt = playlists(36, (1280., 820.));
        finish_grid(&mut rt);
        let (_, initial) = grid(&rt);
        assert_eq!(initial.len(), 15);
        for width in [1281., 1380., 1500., 1660., 1920.] {
            rt.set_viewport((width, if width < 1300. { 820. } else { 1080. }), 2.);
            for _ in 0..6 {
                rt.frame(1. / 60.);
                let (visible, loaded) = grid(&rt);
                assert!(initial.intersection(&visible).all(|id| loaded.contains(id)));
            }
            if width == 1281. { assert!(queued(&rt.state).is_empty()); }
        }
        let (visible, loaded) = grid(&rt);
        assert_eq!((visible.len(), loaded.len()), (32, 15));
        assert!(!queued(&rt.state).is_empty());
        finish_grid(&mut rt);
    }

    #[test]
    fn failed_resize_keeps_loaded_grid_through_idle_and_recovery() {
        let offline = Arc::new(AtomicBool::new(false));
        let failure = offline.clone();
        let image = artwork();
        let server = MockServer::with_handler(move |_| {
            if failure.load(Ordering::Acquire) { Res::new(503) } else { image.clone() }
        });
        let mut rt = playlists_in(fixture_on(&server), 200, (1000., 820.));
        finish_grid(&mut rt);
        let (_, initial) = grid(&rt);
        assert_eq!(initial.len(), 9);
        assert!(server.requests().iter().any(|r| r.path.ends_with("size=512")));

        offline.store(true, Ordering::Release);
        rt.set_viewport((1920., 1080.), 2.);
        for _ in 0..6 { rt.frame(1. / 60.); }
        let (visible, loaded) = grid(&rt);
        assert_eq!(visible.len(), 32);
        assert_eq!(loaded, initial);
        assert!(drain(&mut rt, |rt| assert_eq!(grid(rt).1, initial)) > 0);
        assert!(server.requests().iter().any(|r| r.path.ends_with("size=384")));
        let requests = server.requests().len();
        // Force a trim even when all nine retained squares fit the idle budget.
        {
            let mut decoded = rt.state.images.shared.decoded.lock().unwrap();
            decoded.publish("cold".into(), Slot::Ready(Picture(rune::Pixels::new())), IDLE_DECODED_BUDGET);
        }
        for _ in 0..16 {
            rt.invalidate();
            rt.frame(1. / 60.);
            rt.state.images.rest();
            assert_eq!(grid(&rt).1, initial);
            assert!(queued(&rt.state).is_empty());
        }
        assert_eq!(server.requests().len(), requests);
        assert!(!rt.state.images.shared.decoded.lock().unwrap().slots.map.contains_key("cold"));

        // A new scale can succeed even while the old size is negatively cached.
        offline.store(false, Ordering::Release);
        rt.set_viewport((1920., 1080.), 1.5);
        for _ in 0..6 { rt.frame(1. / 60.); }
        assert_eq!(grid(&rt).1, initial);
        finish_grid(&mut rt);
        assert_eq!(grid(&rt).1, visible);
        assert!(server.requests().len() > requests);

        // The negative entries still suppress requests at 2×. This time
        // every visible card has a usable preview from the successful scale.
        rt.set_viewport((1920., 1080.), 2.);
        for _ in 0..6 { rt.frame(1. / 60.); }
        assert_eq!(grid(&rt).1, visible);
        assert!(queued(&rt.state).is_empty());
        let im = &rt.state.images;
        let url = |v| crate::api::media::playlist_cover_path("0", v, Some(384));
        let square = im.sized(100., 100.);
        assert!(matches!(im.get_lazy(&url("v1"), square), Cover::Ready(_)));
        assert!(matches!(im.get_lazy(&url("v2"), square), Cover::Loading));
        assert!(matches!(im.get_lazy(&url("v1"), Fit::Corner(32, 32)), Cover::Loading));
        assert!(matches!(im.get_lazy(&url("v1"), im.sized(100., 50.)), Cover::Loading));
        im.set_account(Some("another"));
        assert!(matches!(im.get_lazy(&url("v1"), square), Cover::Loading));
    }

    #[test]
    fn scrolling_back_keeps_overlap_and_a_tighter_cap_keeps_previews() {
        let mut rt = playlists(10_000, (2560., 1360.));
        rt.wheel(1600., 600., -600.);
        for _ in 0..6 { rt.frame(1. / 60.); }
        finish_grid(&mut rt);
        let (_, previous) = grid(&rt);
        assert_eq!(previous.len(), 72);
        let cap = rt.state.images.viewport.edge.get().unwrap();
        rt.wheel(1600., 600., 600.);
        for _ in 0..6 { rt.frame(1. / 60.); }
        let (visible, loaded) = grid(&rt);
        assert_eq!((visible.len(), loaded.len()), (60, 36));
        assert_eq!(loaded, previous.intersection(&visible).cloned().collect());
        assert_eq!(rt.state.images.viewport.edge.get(), Some(cap));
        assert_eq!(queued(&rt.state).len(), 24);
        finish_grid(&mut rt);

        // The new view needs more than a full queue. Holding the old
        // squares while filling every empty tile could overflow the cache.
        rt.set_viewport((5120., 2880.), 1.);
        for _ in 0..6 { rt.frame(1. / 60.); }
        assert!(rt.state.images.viewport.edge.get().unwrap() < cap);
        rt.state.images.rest();
        rt.invalidate();
        rt.frame(1. / 60.);
        let (expanded, carried) = grid(&rt);
        assert!(expanded.len() > MAX_QUEUED);
        assert_eq!(carried, visible);
        finish_grid(&mut rt);
    }

    #[test]
    fn playlist_grid_and_sidebar_drain_after_scrolling_and_resizing() {
        let mut rt = playlists(10_000, (1280., 820.));
        let first = queued(&rt.state);
        assert!(first.iter().any(|k| k.starts_with("40x40@")));
        assert!(first.iter().any(|k| k.contains("/playlists/0/") && !k.starts_with("40x40@")));
        for _ in 0..12 {
            rt.wheel(800., 400., -600.);
            rt.frame(1. / 60.);
        }
        for _ in 0..6 { rt.frame(1. / 60.); }
        let scrolled = queued(&rt.state);
        assert!(scrolled.iter().all(|k| k.starts_with("40x40@") || !first.contains(k)));
        assert!(scrolled.iter().any(|k| first.contains(k)));
        assert_eq!(settle(&mut rt), scrolled.len());
        for _ in 0..12 {
            rt.wheel(800., 400., 600.);
            rt.frame(1. / 60.);
        }
        for _ in 0..6 { rt.frame(1. / 60.); }
        assert!(settle(&mut rt) > 0);
        // A 6K display: even visible covers at their full device size exceed the LRU.
        rt.set_viewport((3072., 1728.), 2.);
        for _ in 0..6 { rt.frame(1. / 60.); }
        assert!(rt.state.images.viewport.edge.get().is_some());
        assert!(settle(&mut rt) > 0);
        rt.set_viewport((1280., 820.), 1.);
        for _ in 0..6 { rt.frame(1. / 60.); }
        assert_eq!(rt.state.images.viewport.edge.get(), None);
        assert!(settle(&mut rt) > 0);
    }
}
