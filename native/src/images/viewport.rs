//! Collect the covers Rune actually paints, including clipped edges, before
//! deciding what to fetch. A virtual row may scroll into view without a commit.
use std::cell::{Cell, RefCell};
use std::rc::Rc;

use super::*;
use crate::app::App;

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
    fn edge_for(painted: &[Rc<Art>]) -> Option<u32> {
        let fits = |edge: u32| {
            let pixels: u64 = painted.iter().map(|art| {
                let n = match art.fit {
                    Fit::Cover(w, h, _) => w.max(h).min(edge),
                    Fit::Corner(w, h) => w.max(h),
                    Fit::Natural => UNSIZED_MAX,
                };
                u64::from(n).pow(2)
            }).sum();
            pixels <= (DECODED_BUDGET as u64 - (2 << 20)) * 3 / 16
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

        let edge = Viewport::edge_for(&previous);
        if self.viewport.edge.replace(edge) != edge {
            // The new size might already be cached, with no worker to wake us.
            self.shared.notify(&self.waker);
        }
        let scale = self.scale();
        let mut visible = HashSet::with_capacity(previous.len());
        let mut needed = Vec::new();
        {
            let decoded = self.shared.decoded.lock().unwrap();
            for art in previous.iter() {
                let fit = self.viewport.fit(art.fit, scale);
                let key = Self::key(&art.url, fit);
                let missing = !decoded.slots.map.contains_key(&key) && !decoded.loading.contains(&key);
                if visible.insert(key) && missing {
                    needed.push((&art.url, fit));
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
        self.shared.decoded.lock().unwrap().visible = visible;
        for job in stale { job.dropped(); }
        // A wall of thumbnails can exceed the queue. Fill the next batch
        // when an arrival commits a new view instead of dropping live work.
        for (url, fit) in needed.into_iter().take(room) {
            self.request(url, fit, false);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res};
    use rune::{Env, Runtime, el};

    fn fixture() -> App {
        let mut png = std::io::Cursor::new(Vec::new());
        image::DynamicImage::new_rgb8(16, 16).write_to(&mut png, image::ImageFormat::Png).unwrap();
        let server = MockServer::start(vec![Res::new(200).bytes(png.into_inner())]);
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
        let mut keys = HashSet::new();
        loop {
            let im = &rt.state.images;
            for _ in 0..8 {
                let Some(job) = im.jobs.jobs.lock().unwrap().pop_back() else { break };
                assert!(keys.insert(job.key.clone()), "decoded twice at rest: {}", job.key);
                job.run();
            }
            rt.frame(1.0 / 60.0);
            let im = &rt.state.images;
            if queued(&rt.state).is_empty() && !im.shared.arrived.load(Ordering::Acquire) {
                break;
            }
        }
        let im = &rt.state.images;
        im.rest();
        rt.invalidate();
        rt.frame(1.0 / 60.0);
        assert!(queued(&rt.state).is_empty());
        let decoded = rt.state.images.shared.decoded.lock().unwrap();
        assert!(decoded.loading.is_empty());
        assert!(!decoded.visible.is_empty());
        for key in &decoded.visible {
            assert!(matches!(decoded.slots.map.get(key), Some((Slot::Ready(_), ..))), "{key}");
        }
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
        assert_eq!(settle(&mut rt), 1);
    }

    #[test]
    fn playlist_grid_and_sidebar_drain_after_scrolling_and_resizing() {
        use crate::api::{Me, Playlist};
        use crate::app::Session;
        use crate::route::{History, Location};
        let mut app = fixture();
        app.session = Session::SignedIn(Me {
            id: "fixture".into(), username: "fixture".into(), role: Default::default(), must_reset_password: false,
        });
        app.history = History::new(Location::parse("/playlists"));
        app.playlists.set((0..10_000).map(|i| {
            serde_json::from_value::<Playlist>(serde_json::json!({
                "id":i.to_string(), "name":format!("List {i}"), "custom_cover":"v1"
            })).unwrap()
        }).collect());
        let mut rt = Runtime::new(app, crate::app::view, (1280., 820.), Env::new(true, 2.));
        rt.poll = crate::app::spec().poll;
        rt.reduced_motion = true;
        rt.set_wheel_glide(false);
        for _ in 0..6 { rt.frame(1. / 60.); }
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
