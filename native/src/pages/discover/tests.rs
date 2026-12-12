//! `Discover.tsx` navigation, the release check and the two playback paths,
//! plus the cover and release grouping rules from `core/tests/discovery.test.ts`.

use super::*;
use crate::api::testing::{MockServer, Res as Reply};

fn song(id: &str, album: &str) -> TrackListItem {
    TrackListItem { id: id.into(), title: id.into(), album_id: Some(album.into()), ..Default::default() }
}

#[test]
fn one_or_four_distinct_covers() {
    let mut songs = vec![song("0", "a"), song("1", "a"), song("2", "a"), song("3", "b"), song("4", "c"), song("5", "d")];
    songs[0].has_cover = Some(false);
    assert!(view::mix_artwork(&[]).is_empty());
    assert_eq!(view::mix_artwork(&songs[..1]), [&songs[0]]);
    assert_eq!(view::mix_artwork(&songs[..5]), [&songs[1]]);
    assert_eq!(view::mix_artwork(&songs), [&songs[1], &songs[3], &songs[4], &songs[5]]);
    songs[0].cover_url = Some("cover".into());
    songs[3].cover_url = Some("cover".into());
    assert_eq!(view::mix_artwork(&songs), [&songs[0], &songs[1], &songs[4], &songs[5]]);
}

const HOME: &str = r#"{
    "mixes":[{"id":"daily-1","title":"Daily Mix 1","subtitle":"Mix",
        "tracks":[{"id":"x","title":"Unavailable","unavailable":true},{"id":"local:one","title":"First"}]}],
    "release_radar":{"id":"release-radar","title":"Release Radar","subtitle":"Radar",
        "tracks":[{"id":"local:two","title":"Second","source_album_id":"2"}]}
}"#;
const LIVE: &str = r#"{"tracks":[
    {"id":"tidal:1","title":"First","source_album_id":"2"},
    {"id":"tidal:2","title":"Missing","source_album_id":"3","unavailable":true},
    {"id":"tidal:3","title":"New","source_album_id":"3"},
    {"id":"tidal:4","title":"Also new","source_album_id":"3"},
    {"id":"local:two","title":"Second"}],
    "warnings":["Partial result.","Try later."]}"#;

fn fixture() -> (App, MockServer) {
    let server = MockServer::with_handler(|req| match req.path.as_str() {
        "/api/discovery" => Reply::json(HOME),
        "/api/recent?limit=6" => Reply::json(r#"[{"id":"skip","title":"Missing","unavailable":true},{"id":"tidal:9","title":"Song"}]"#),
        "/api/discovery/releases" => Reply::json(LIVE),
        "/api/discovery/radio?seed=tidal%3A9&page=0" => Reply::json(
            r#"{"id":"radio","title":"Song Radio","subtitle":"Artist",
            "tracks":[{"id":"tidal:9","title":"Song"},{"id":"x","title":"Absent","unavailable":true},
                {"id":"local:ten","title":"Next"}],"next_page":1}"#,
        ),
        _ => Reply::new(404),
    });
    (App::for_tests(Some(server.client())), server)
}

#[test]
fn discover_recent_picks_daily_card_and_midnight_refresh() {
    let (mut app, server) = fixture();
    app.navigate_to("/discover");
    app.settle_sync();
    assert_eq!(server.requests().len(), 2);
    let recent = app.pages.discover.recent.data.as_ref().unwrap();
    assert_eq!(recent.len(), 1);
    assert_eq!(recent[0].id, "tidal:9");
    play_card(&mut app, "daily-1");
    assert_eq!(app.player.current().unwrap().id, "local:one");
    app.navigate_to("/discover?mix=daily-1");
    assert_eq!(tracks(&app).len(), 2);
    app.settle_sync();
    let before = server.requests().len();
    assert!(!poll(&mut app, &mut rune::Tx::default()));
    app.pages.discover.day = 0;
    assert!(poll(&mut app, &mut rune::Tx::default()));
    assert!(tracks(&app).is_empty());
    app.settle_sync();
    assert_eq!(server.requests().len(), before + 1);
    assert_eq!(tracks(&app).len(), 2);
}

#[test]
fn only_explicit_check_adds_releases_and_does_not_replace_local_copies() {
    let (mut app, server) = fixture();
    app.navigate_to("/discover?mix=release-radar");
    app.settle_sync();
    assert_eq!(server.requests().len(), 1);
    assert_eq!(tracks(&app).len(), 1);
    check_releases(&mut app);
    check_releases(&mut app);
    assert!(app.pages.discover.releases.loading);
    app.settle_sync();
    assert_eq!(server.requests().len(), 2);
    assert_eq!(tracks(&app).iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["tidal:3", "local:two"]);
    let state = &app.pages.discover;
    let (info, warning) = state.release_feedback(state.detail(app.location()).unwrap());
    assert_eq!(info.as_deref(), Some("1 more release from TIDAL"));
    assert_eq!(warning.as_deref(), Some("Partial result. Try later."));
    play_detail(&mut app);
    assert_eq!(app.player.current().unwrap().id, "tidal:3");
    check_releases(&mut app);
    app.navigate_to("/discover?mix=daily-1");
    app.settle_sync();
    assert!(app.pages.discover.combined.is_none());
    assert!(app.pages.discover.releases.data.is_none());
    assert_eq!(tracks(&app)[1].id, "local:one");
}

#[test]
fn radio_route_takes_precedence_and_row_play_uses_the_selected_song() {
    let (mut app, server) = fixture();
    app.navigate_to("/discover?seed=tidal%3A9&mix=daily-1");
    app.settle_sync();
    assert_eq!(server.requests().len(), 1);
    assert_eq!(tracks(&app).len(), 3);
    play_detail(&mut app);
    assert_eq!(app.player.current().unwrap().id, "tidal:9");
    play_radio(&mut app, 1);
    assert_eq!(app.player.current().unwrap().id, "tidal:9");
    play_radio(&mut app, 2);
    assert_eq!(app.player.current().unwrap().id, "local:ten");
    app.pages.discover.day = 0;
    assert!(!poll(&mut app, &mut rune::Tx::default()));
    app.navigate_to("/discover?seed=other");
    assert!(tracks(&app).is_empty());
    app.settle_sync();
    assert!(app.pages.discover.station.error.is_some());
}
