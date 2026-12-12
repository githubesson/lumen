//! Song Radio continuation from `core/src/player/use-player-core.ts`.
//! A station belongs to the local queue. Navigating away keeps it playing,
//! while a new selection (including a remote command) invalidates its replies.
use std::collections::HashSet;
use std::sync::Arc;

use crate::api::{TrackListItem, discovery};
use crate::app::App;
use crate::player::{PlayOptions, Player, core::can_start_track};

#[derive(Clone, Debug, PartialEq, Eq, serde::Serialize, serde::Deserialize)]
pub(crate) struct Continuation {
    seed: String,
    next_page: u32,
    #[serde(skip_serializing_if = "Option::is_none")]
    station: Option<String>,
}

impl Continuation {
    pub(in crate::player) fn from_command(value: &serde_json::Value) -> Result<Self, String> {
        serde_json::from_value::<Self>(value.clone())
            .ok()
            .filter(|r| !r.seed.trim().is_empty() && r.seed.len() <= 500 && (1..=i32::MAX as u32).contains(&r.next_page))
            .filter(|r| r.station.as_deref().is_none_or(|id| id.len() == 36 && uuid::Uuid::parse_str(id).is_ok()))
            .ok_or_else(|| "invalid radio continuation".into())
    }

    pub(super) fn start(self, start: u64) -> Station {
        Station { seed: self.seed, station: self.station, start, next: self.next_page, pending: false, failed_at: None }
    }
}

pub(super) struct Station {
    seed: String,
    station: Option<String>,
    /// Queue revision at the start, even if shuffle later changes the order.
    start: u64,
    next: u32,
    pending: bool,
    failed_at: Option<u64>,
}

impl Player {
    pub fn play_radio(&mut self, track: &TrackListItem, tracks: Arc<Vec<TrackListItem>>, seed: &str, next_page: Option<u32>, station: Option<&str>) -> bool {
        let radio = next_page.filter(|n| *n > 0).map(|next_page| Continuation { seed: seed.to_owned(), next_page, station: station.map(str::to_owned) });
        self.play(track, tracks, PlayOptions { shuffle: Some(false), radio })
    }
}

pub(in crate::player) fn poll(app: &mut App) {
    let local = &mut app.player.local;
    let Some(station) = &mut local.station else { return };
    if station.pending
        || !local.is_playing
        || local.queue.len().saturating_sub(local.index) > 5
        || station.failed_at == Some(local.current_rev)
    {
        return;
    }
    let Some(client) = app.client.clone() else { return };
    let (seed, page, start, current) = (station.seed.clone(), station.next, station.start, local.current_rev);
    let cursor = station.station.clone();
    station.pending = true;
    app.net.run(
        move || discovery::get_song_radio(&client, &seed, page, cursor.as_deref()),
        move |app, result| {
            let local = &mut app.player.local;
            let Some(station) = local.station.as_mut().filter(|s| s.start == start && s.next == page) else { return };
            station.pending = false;
            let Ok(mix) = result else {
                // If browsing evicted this order, the next poll can fetch
                // the same page from the live catalog without its old ID.
                if station.station.is_some() && result.is_err_and(|e| e.has_status(404)) {
                    station.station = None;
                    station.failed_at = None;
                    return;
                }
                // Preserve buffered music and retry after the next selection.
                station.failed_at = Some(current);
                return;
            };
            let mut seen: HashSet<_> = local.queue.iter().map(|t| t.id.as_str()).collect();
            let extra: Vec<_> = mix.tracks.iter().filter(|t| can_start_track(t) && seen.insert(&t.id)).cloned().collect();
            if let Some(next) = mix.next_page.filter(|n| *n > page) {
                station.next = next;
                station.failed_at = None;
            } else {
                local.station = None;
            }
            // The queue may already contain the entire page. Keep advancing
            // the station without publishing a spurious queue change.
            if extra.is_empty() {
                return;
            }
            local.queue.extend(extra);
            local.queue_rev += 1;
            local.commit();
            app.player.refresh();
        },
    );
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res};
    use crate::net::Net;
    use crate::player::core::track;

    fn start(app: &mut App, ids: &[&str]) {
        let tracks: Vec<_> = ids.iter().map(|id| track(id)).collect();
        assert!(app.player.play_radio(&tracks[0], Arc::new(tracks.clone()), ids[0], Some(1), None));
    }

    fn page() -> Res {
        Res::json(
            r#"{"id":"radio","title":"A","subtitle":"","next_page":2,"tracks":[
            {"id":"a","title":"Again"},{"id":"x","title":"Missing","unavailable":true},
            {"id":"g","title":"New"},{"id":"g","title":"Twice"},{"id":"h","title":"More"}
        ]}"#,
        )
    }

    #[test]
    fn remote_start_continues_the_original_seed_from_a_different_row() {
        use crate::player::{activity, remote};
        use serde_json::json;

        let server = MockServer::start(vec![page()]);
        let mut app = App::for_tests(Some(server.client()));
        let local = &mut app.player.local;
        local.set_shuffle(true);
        let tracks = [track("a"), track("b")];
        let id = "8e92dcd7-f5d9-4ad6-a793-82706bc2470a";
        let radio = Continuation { seed: "tidal:9".into(), next_page: 2, station: Some(id.into()) };
        let args = remote::play_track_args(&tracks[1], &tracks, &PlayOptions { shuffle: Some(false), radio: Some(radio) });
        assert_eq!(args["radio"], json!({ "seed": "tidal:9", "next_page": 2, "station": id }));
        let mut cmd = json!({ "action": "play_track", "args": args });
        assert_eq!(activity::execute(&cmd, local, None).0, "applied");
        assert!(!local.shuffle());
        assert_eq!(local.current().unwrap().id, "b");
        cmd["args"]["radio"]["next_page"] = json!(0);
        assert_eq!(activity::execute(&cmd, local, None).0, "rejected");
        poll(&mut app);
        Net::drain(&mut app);
        assert_eq!(server.requests()[0].path, format!("/api/discovery/radio?seed=tidal%3A9&page=2&station={id}"));
        assert_eq!(app.player.queue.len(), 4);
    }

    #[test]
    fn prefetch_at_five_keeps_both_orders_and_skips_repeats() {
        let server = MockServer::start(vec![page()]);
        let mut app = App::for_tests(Some(server.client()));
        start(&mut app, &["a", "b", "c", "d", "e", "f"]);
        poll(&mut app);
        assert!(server.requests().is_empty());
        app.player.next();
        poll(&mut app);
        poll(&mut app);
        assert_eq!(server.requests().len(), 1);
        assert_eq!(server.requests()[0].path, "/api/discovery/radio?seed=a&page=1");
        app.player.set_shuffle(true);
        let before = app.player.queue.clone();
        Net::drain(&mut app);
        assert_eq!(app.player.queue.len(), 8);
        assert!(before.iter().eq(app.player.queue.iter().take(6)));
        assert_eq!(app.player.queue[6].id, "g");
        app.player.set_shuffle(false);
        assert!(app.player.queue.iter().map(|t| t.id.as_str()).eq(["a", "b", "c", "d", "e", "f", "g", "h"]));
        assert_eq!(app.player.current().unwrap().id, "b");
        app.player.jump_to(7);
        poll(&mut app);
        Net::drain(&mut app);
        assert!(
            app.player.local.station.is_none(),
            "stop when the cursor no longer advances"
        );
    }

    #[test]
    fn skips_duplicates_and_unavailable_pages_until_new_music_arrives() {
        let server = MockServer::start(vec![
            page(),
            Res::json(
                r#"{"id":"radio","title":"A","subtitle":"","tracks":[{"id":"i","title":"New"}]}"#,
            ),
        ]);
        let mut app = App::for_tests(Some(server.client()));
        start(&mut app, &["a", "g", "h"]);
        poll(&mut app);
        Net::drain(&mut app);
        assert_eq!(app.player.queue.len(), 3);
        assert_eq!(app.player.local.station.as_ref().unwrap().next, 2);
        poll(&mut app);
        Net::drain(&mut app);
        assert_eq!(
            server.requests()[1].path,
            "/api/discovery/radio?seed=a&page=2"
        );
        assert!(
            app.player
                .queue
                .iter()
                .map(|t| t.id.as_str())
                .eq(["a", "g", "h", "i"])
        );
        assert!(app.player.local.station.is_none());
    }

    #[test]
    fn late_page_cannot_attach_to_a_new_session_with_the_same_seed() {
        let server = MockServer::start(vec![page()]);
        let mut app = App::for_tests(Some(server.client()));
        start(&mut app, &["a", "b"]);
        poll(&mut app);
        start(&mut app, &["a", "c"]);
        Net::drain(&mut app);
        assert_eq!(app.player.queue.len(), 2);
        assert_eq!(app.player.local.station.as_ref().unwrap().next, 1);
        poll(&mut app);
        app.player.play_list(vec![track("other")], 0);
        Net::drain(&mut app);
        assert_eq!(app.player.queue.len(), 1);
        assert!(app.player.local.station.is_none());
    }

    #[test]
    fn evicted_station_continues_from_the_same_page_without_its_id() {
        let server = MockServer::start(vec![Res::new(404), page(), page()]);
        let mut app = App::for_tests(Some(server.client()));
        start(&mut app, &["a", "b"]);
        let id = "8e92dcd7-f5d9-4ad6-a793-82706bc2470a";
        app.player.local.station.as_mut().unwrap().station = Some(id.into());
        for _ in 0..3 {
            poll(&mut app);
            Net::drain(&mut app);
        }
        let requests = server.requests();
        assert_eq!(requests[0].path, format!("/api/discovery/radio?seed=a&page=1&station={id}"));
        assert_eq!(requests[1].path, "/api/discovery/radio?seed=a&page=1");
        assert_eq!(requests[2].path, "/api/discovery/radio?seed=a&page=2");
        assert_eq!(app.player.queue.len(), 4);
    }

    #[test]
    fn retries_failed_page_only_after_another_track_starts() {
        let server = MockServer::start(vec![Res::new(503), page()]);
        let mut app = App::for_tests(Some(server.client()));
        start(&mut app, &["a", "b"]);
        app.player.pause();
        poll(&mut app);
        assert!(server.requests().is_empty());
        app.player.resume();
        poll(&mut app);
        Net::drain(&mut app);
        poll(&mut app);
        assert_eq!(server.requests().len(), 1);
        app.player.next();
        poll(&mut app);
        Net::drain(&mut app);
        assert_eq!(server.requests().len(), 2);
        assert_eq!(app.player.queue.len(), 4);
    }
}
