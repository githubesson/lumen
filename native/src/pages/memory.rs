//! Run each workload in its own process under a memory profiler. The mock
//! server is in-process, so peak RSS includes the fixture and HTTP buffers.
//! Example after building the test binary with cargo test --no-run:
//! /usr/bin/time -v <test-binary> --ignored memory_navigation

use super::library::{self, paging};
use super::*;
use crate::api::search::SearchType;
use crate::api::testing::{MockServer, Res};
use crate::api::{Client, TrackListItem};
use std::fmt::Write;
use std::sync::Arc;

fn rows(n: usize, offset: usize) -> String {
    let mut body = String::from("[");
    for i in 0..n {
        if i != 0 {
            body.push(',');
        }
        let i = i + offset;
        let album = i % 100;
        write!(body, r#"{{"id":"t{i}","track_id":"t{i}","position":{i},"title":"Track {i}","album_title":"Album {album}","album_id":"a{album}","artist":"Artist","duration_ms":180000,"added_at":""}}"#).unwrap();
    }
    body.push(']');
    body
}

fn fixture(count: usize) -> App {
    let tracks = rows(count, 0);
    let server = MockServer::with_handler(move |req| {
        if req.path.starts_with("/api/playlists/") && !req.path.ends_with("/tracks") {
            let id = req.path.rsplit('/').next().unwrap();
            return Res::json(&format!(r#"{{"id":"{id}","name":"Playlist"}}"#));
        }
        if req.path.starts_with("/api/tidal/") || req.path.starts_with("/api/playlists/") {
            return Res::json(&format!(r#"{{"id":"a","title":"Album","tracks":{tracks}}}"#));
        }
        if req.path.ends_with("/tracks") {
            return Res::json(&tracks);
        }
        Res::json(r#"{"id":"a","name":"Artist","title":"Album"}"#)
    });
    App::for_tests(Some(server.client()))
}

#[test]
#[ignore = "manual peak memory measurement"]
fn memory_artist() {
    let mut app = fixture(30_000);
    library::artist::enter_library(&mut app, "a");
    app.settle_sync();
    assert_eq!(library::detail_rows(&app).len(), 30_000);
    app.pages.library.detail.search.text = "track 12".into();
    library::refilter(&mut app);
    assert_eq!(library::detail_rows(&app).len(), 1111);
    app.pages.library.detail.search.text.clear();
    library::refilter(&mut app);
    assert_eq!(library::detail_rows(&app).len(), 30_000);
}

#[test]
#[ignore = "manual peak memory measurement"]
fn memory_navigation() {
    let mut app = fixture(1250);
    for i in 0..80 {
        let id = i.to_string();
        match i % 5 {
            0 => library::album::enter_library(&mut app, &id),
            1 => library::artist::enter_library(&mut app, &id),
            2 => library::album::enter_tidal(&mut app, &id, None),
            3 => library::artist::enter_tidal(&mut app, &id),
            _ => playlists::enter(&mut app, &Location::parse(&format!("/playlists/{id}"))),
        }
        app.settle_sync();
        if i % 5 == 4 {
            assert_eq!(app.pages.playlists.detail.as_ref().unwrap().shown_idx.len(), 1250);
        } else {
            assert_eq!(library::detail_rows(&app).len(), 1250);
        }
    }
}

#[test]
#[ignore = "manual peak memory measurement"]
fn memory_search() {
    let server = MockServer::with_handler(|req| {
        let url = url::Url::parse(&format!("http://localhost{}", req.path)).unwrap();
        let offset: usize = url.query_pairs().find(|(k, _)| k == "offset").unwrap().1.parse().unwrap();
        let tracks = rows(50, offset);
        Res::json(&format!(r#"{{"tracks":{tracks},"next_offsets":{{"local":{}}}}}"#, offset + 50))
    });
    let mut app = App::for_tests(Some(server.client()));
    library::search::load(&mut app, "track", SearchType::Track);
    app.settle_sync();
    for _ in 1..200 {
        paging::load_more(&mut app, |a| &mut a.pages.library.search);
        app.settle_sync();
    }
    assert_eq!(app.pages.library.search.len(), Some(10_000));
}

#[test]
#[ignore = "manual peak memory measurement"]
fn memory_refresh() {
    let mut app = App::for_tests(Some(Client::new("http://127.0.0.1:9", None)));
    let slot: paging::Slot<TrackListItem, Arc<Vec<TrackListItem>>> = |a| &mut a.pages.library.tracks;
    let fetch: paging::Fetch<TrackListItem> = Arc::new(|_, limit, offset, _| {
        let items = (offset..offset + limit).map(|i| TrackListItem {
            id: format!("track-{i}"),
            title: format!("Title {i}"),
            album_title: Some(format!("Album {}", i / 10)),
            artist: Some(format!("Artist {}", i % 100)),
            ..Default::default()
        }).collect();
        Ok(paging::PageResult { items, total: 40_000, next_offsets: None, warnings: Vec::new() })
    });
    slot(&mut app).page_size = 1000;
    paging::reload(&mut app, slot, "all".into(), fetch, true);
    app.settle_sync();
    for _ in 1..40 {
        paging::load_more(&mut app, slot);
        app.settle_sync();
    }
    assert!(paging::revalidate(&mut app, slot));
    app.settle_sync();
    let tracks = library::browse::tracks_source(&app);
    assert_eq!(tracks.len(), 40_000);
    assert_eq!(tracks[39_999].id, "track-39999");
}

#[test]
#[ignore = "manual peak memory measurement"]
fn memory_home() {
    let mut app = fixture(1250);
    app.pages.home.tracks_sent = 500;
    app.pages.home.recent_sent = 500;
    for i in 0..32 {
        let id = i.to_string();
        let needs = home::sources::Needs { pinned: vec![id.clone()], ..Default::default() };
        home::sources::apply(&mut app, &needs);
        app.settle_sync();
        let current = &app.pages.home.playlist_tracks[&id];
        assert_eq!(current.data.as_ref().unwrap().len(), 1250);
    }
}

#[test]
fn leaving_details_releases_evicted_rows() {
    let mut app = fixture(10);
    app.navigate_to("/library?artist=a");
    app.settle_sync();
    let artist = Arc::downgrade(app.pages.library.detail.tracks.as_ref().unwrap());
    app.pages.cache.remove("artist:a");
    assert!(artist.upgrade().is_some());

    app.navigate_to("/playlists/p");
    app.settle_sync();
    assert!(artist.upgrade().is_none());
    let detail = app.pages.playlists.detail.as_ref().unwrap();
    let playlist = std::rc::Rc::downgrade(detail.tracks.as_ref().unwrap());
    app.pages.cache.remove("playlist:p");
    assert!(playlist.upgrade().is_some());

    app.navigate_to("/playlists");
    assert!(playlist.upgrade().is_none());
}
