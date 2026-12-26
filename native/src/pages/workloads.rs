//! Release workloads for tools/bench.py. Each test runs in its own process.
//! The HTTP fixtures count response bodies separately from request overhead.
use std::fmt::Write;
use std::hint::black_box;
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::Instant;

use super::{favorites, library, playlists};
use crate::api::testing::{MockServer, Res};
use crate::api::{Me, Role, TrackListItem};
use crate::app::App;
use crate::route::Location;
use crate::ui::track_row;

fn track(i: usize) -> TrackListItem {
    TrackListItem {
        id: format!("track-{i:05}"),
        title: format!("Track {i} · Édition"),
        album_id: Some(format!("album-{}", i / 12)),
        album_title: Some(format!("Record {}", i / 12)),
        artist: Some(format!("Artist {}", i % 200)),
        duration_ms: 180_000,
        ..Default::default()
    }
}

fn report(start: Instant, bytes: usize) {
    eprintln!("work_ns={} response_bytes={bytes}", start.elapsed().as_nanos());
}

#[test]
#[ignore = "release workload"]
fn perf_playlist_revisit() {
    // The Go handler hashes the complete snapshot for its ETag. Simulate an
    // unchanged version, but keep the metadata fetch on every visit.
    let mut body = String::from(r#"{"tracks":["#);
    for i in 0..10_000 {
        if i != 0 { body.push(','); }
        write!(body, r#"{{"position":{i},"track_id":"track-{i}","title":"Track {i} · Édition","artist":"Artist {}","album_id":"album-{}","album_title":"Record {}","duration_ms":180000,"added_at":"2026-03-30T06:00:00Z"}}"#, i % 200, i / 12, i / 12).unwrap();
    }
    body.push_str("]}");
    let bytes = Arc::new(AtomicUsize::new(0));
    let sent = bytes.clone();
    let server = MockServer::with_handler(move |req| {
        let reply = match req.path.as_str() {
            "/api/playlists/p" => Res::json(r#"{"id":"p","name":"Playlist"}"#),
            "/api/playlists/p/tracks" => {
                let tag = "\"v1\"";
                if req.header("If-None-Match").as_deref() == Some(tag) {
                    Res::new(304).header("ETag", tag)
                } else {
                    Res::json(&body).header("ETag", tag)
                }
            }
            _ => Res::new(404),
        };
        sent.fetch_add(reply.body.len(), Ordering::Relaxed);
        reply
    });
    let mut app = App::for_tests(Some(server.client()));
    let loc = Location::parse("/playlists/p");
    let mut visit = || {
        playlists::enter(&mut app, &loc);
        app.settle_sync();
        let d = app.pages.playlists.detail.as_ref().unwrap();
        assert_eq!(d.error, None);
        assert_eq!(d.shown_idx.len(), 10_000);
        assert_eq!(d.total_ms, 1_800_000_000);
    };
    visit();
    bytes.store(0, Ordering::Relaxed);
    let start = Instant::now();
    for _ in 0..10 { visit(); }
    report(start, bytes.load(Ordering::Relaxed));
}

fn favorites_server() -> (MockServer, Arc<AtomicUsize>) {
    let all = serde_json::to_string(&(0..10_000).map(track).collect::<Vec<_>>()).unwrap();
    let bytes = Arc::new(AtomicUsize::new(0));
    let sent = bytes.clone();
    let server = MockServer::with_handler(move |r| {
        if r.path == "/api/favorites?limit=all" {
            let tag = "\"v1\"";
            if r.header("If-None-Match").as_deref() == Some(tag) {
                return Res::new(304).header("ETag", tag);
            }
            sent.fetch_add(all.len(), Ordering::Relaxed);
            return Res::json(&all).header("ETag", tag);
        }
        if r.method == "DELETE" { return Res::new(204); }
        Res::json("[]")
    });
    (server, bytes)
}

#[test]
#[ignore = "release workload"]
fn perf_favorites_refresh() {
    let (server, bytes) = favorites_server();
    let mut app = App::for_tests(Some(server.client()));
    favorites::refresh(&mut app);
    app.settle_sync();
    bytes.store(0, Ordering::Relaxed);
    let start = Instant::now();
    for _ in 0..3 {
        favorites::refresh(&mut app);
        app.settle_sync();
        assert_eq!(app.pages.favorites.tracks.len(), 10_000);
        assert_eq!(app.pages.favorite_ids.len(), 10_000);
    }
    report(start, bytes.load(Ordering::Relaxed));
    assert_eq!(server.requests().len(), 4);
    assert_eq!(bytes.load(Ordering::Relaxed), 0);
}

#[test]
#[ignore = "release workload"]
fn perf_favorites() {
    // Sign-in opens Home and reads the complete favorites list.
    // Unheart a run of tracks in the middle, waiting for each confirmation.
    let (server, bytes) = favorites_server();
    let mut app = App::for_tests(Some(server.client()));
    let start = Instant::now();
    app.signed_in(Me { id: "u".into(), username: "user".into(), role: Role::User, must_reset_password: false });
    app.settle_sync();
    assert_eq!(app.pages.favorite_ids.len(), 10_000);
    eprintln!("login_ns={}", start.elapsed().as_nanos());
    let start = Instant::now();
    for i in 5000..5032 {
        favorites::toggle(&mut app, &format!("track-{i:05}"));
        app.settle_sync();
    }
    report(start, bytes.load(Ordering::Relaxed));
    assert_eq!(app.pages.favorites.tracks.len(), 9968);
    assert_eq!(app.pages.favorites.tracks[5000].id, "track-05032");
}

#[test]
#[ignore = "release workload"]
fn perf_artist_filter() {
    let mut app = App::for_tests(None);
    app.pages.library.detail.tracks = Some((0..10_000).map(track).collect::<Vec<_>>().into());
    let start = Instant::now();
    for _ in 0..10 {
        for (q, n) in [("t", 10_000), ("track", 10_000), ("track 1", 1111), ("track 12", 111), ("track 123", 11), ("track 12", 111), ("", 10_000)] {
            app.pages.library.detail.search.text = q.into();
            library::refilter(&mut app);
            let rows = library::detail_rows(&app);
            assert_eq!(rows.len(), n);
            black_box(rows.last());
        }
    }
    report(start, 0);
}

#[test]
#[ignore = "release workload"]
fn perf_play_rows() {
    let mut app = App::for_tests(None);
    let rows: Vec<_> = (0..10_000).map(track).collect();
    app.pages.library.detail.tracks = Some(rows.into());
    let start = Instant::now();
    for i in 0..100 {
        let index = (i * 7919) % 10_000;
        let row = library::detail_tracks(&app)[index].clone();
        track_row::play_row(&mut app, &row, track_row::PlaySource::Shared(library::detail_queue));
        assert_eq!(app.player.queue.len(), 10_000);
        assert_eq!(app.player.current().unwrap().id, row.id);
        black_box(&app.player.queue[index]);
    }
    report(start, 0);
}

#[test]
#[ignore = "release workload"]
fn perf_favorite_add() {
    // The Favorites page is already open. Heart one track from elsewhere.
    let rows: Vec<_> = (0..=10_000).map(track).collect();
    let first = serde_json::to_string(&rows[..1]).unwrap();
    let pages: Vec<_> = rows.chunks(500).map(|p| serde_json::to_string(p).unwrap()).collect();
    let bytes = Arc::new(AtomicUsize::new(0));
    let sent = bytes.clone();
    let server = MockServer::with_handler(move |r| {
        if r.method == "POST" { return Res::new(204); }
        let body = if r.path == "/api/favorites?limit=1&offset=0" {
            &first
        } else {
            let offset = r.path.strip_prefix("/api/favorites?limit=500&offset=").unwrap();
            &pages[offset.parse::<usize>().unwrap() / 500]
        };
        sent.fetch_add(body.len(), Ordering::Relaxed);
        Res::json(body)
    });
    let mut app = App::for_tests(Some(server.client()));
    app.pages.favorite_ids = rows[1..].iter().map(|t| t.id.clone()).collect();
    app.pages.favorites.tracks = rows.into_iter().skip(1).collect::<Vec<_>>().into();
    app.pages.favorites.loaded = true;
    let start = Instant::now();
    favorites::toggle(&mut app, "track-00000");
    app.settle_sync();
    report(start, bytes.load(Ordering::Relaxed));
    assert_eq!(app.pages.favorites.tracks.len(), 10_001);
    assert_eq!(app.pages.favorites.tracks[0].id, "track-00000");
}

#[test]
#[ignore = "release workload"]
fn perf_library_play_all() {
    library_play_all(false);
}

#[test]
#[ignore = "release workload"]
fn perf_library_ready() {
    library_play_all(true);
}

fn library_play_all(ready: bool) {
    let tracks: Vec<_> = (0..10_000).map(|i| serde_json::to_string(&track(i)).unwrap()).collect();
    let sent = Arc::new(AtomicUsize::new(0));
    let bytes = sent.clone();
    let server = MockServer::with_handler(move |r| {
        let url = url::Url::parse(&format!("http://localhost{}", r.path)).unwrap();
        let param = |name| url.query_pairs().find(|(k, _)| k == name).unwrap().1.parse::<usize>().unwrap();
        let offset = param("offset");
        let end = (offset + param("limit").min(500)).min(tracks.len());
        let body = format!("[{}]", tracks[offset..end].join(","));
        bytes.fetch_add(body.len(), Ordering::Relaxed);
        Res::json(&body).header("X-Total-Count", "10000")
    });
    let mut app = App::for_tests(Some(server.client()));
    if ready {
        let label = app.pages.library.sort.param().to_string();
        let page = &mut app.pages.library.tracks;
        page.items = Some((0..10_000).map(track).collect::<Vec<_>>().into());
        page.total = Some(10_000);
        page.loaded_key = Some(label.clone());
        page.key = label;
        page.loaded_at = Some(Instant::now());
    }
    let start = Instant::now();
    crate::overlays::collection_play::library(&mut app, false);
    app.settle_sync();
    report(start, sent.load(Ordering::Relaxed));
    eprintln!("requests={}", server.requests().len());
    assert_eq!(app.player.queue.len(), 10_000);
    assert_eq!(app.player.queue[9999].id, "track-09999");
    assert_eq!(app.player.current().unwrap().id, "track-00000");
}

/// Net and Player use these same pools at the welcome screen. Count the
/// worker threads before either has a request to dispatch.
#[test]
#[ignore = "release workload"]
fn perf_idle_pools() {
    #[cfg(target_os = "linux")]
    let threads = || std::fs::read_dir("/proc/self/task").unwrap().count();
    #[cfg(target_os = "linux")]
    let initial = threads();
    let start = Instant::now();
    let app = App::for_tests(None);
    let elapsed = start.elapsed();
    #[cfg(target_os = "linux")]
    eprintln!("pool_threads={}", threads().saturating_sub(initial));
    eprintln!("work_ns={}", elapsed.as_nanos());
    black_box(app);
}

/// Same page code against the project's Go handlers and PostgreSQL. Only
/// tools/bench-server.sh creates this isolated, loopback-only fixture.
#[test]
#[ignore = "requires a disposable server from tools/bench-server.sh"]
fn live_library() {
    use crate::api::testing::traffic;
    let port: u16 = std::env::var("LUMEN_BENCH_PORT").expect("use tools/bench-server.sh").parse().unwrap();
    let dir = std::path::PathBuf::from(std::env::var_os("LUMEN_BENCH_DIR").unwrap());
    let client = crate::api::Client::new(&format!("http://127.0.0.1:{port}"), Some(dir.join("session.json")));
    if client.cookie_header().is_none() {
        let password = std::fs::read_to_string(dir.join("password")).unwrap();
        crate::api::auth::login(&client, "bench", password.trim()).unwrap();
    }
    let me = crate::api::auth::me(&client).unwrap();
    assert_eq!(me.username, "bench");
    let mut app = App::for_tests(Some(client));
    app.session = crate::app::Session::SignedIn(me);
    let elapsed = |label: &str, start: Instant| {
        let elapsed = start.elapsed().as_nanos();
        let (requests, bytes, unchanged) = traffic::take();
        eprintln!("{label}_ns={elapsed} {label}_requests={requests} {label}_bytes={bytes} {label}_unchanged={unchanged}");
    };
    traffic::take();
    let start = Instant::now();
    favorites::refresh(&mut app);
    app.settle_sync();
    elapsed("favorites", start);
    assert_eq!(app.pages.favorites.tracks.len(), 10_000);
    let loc = Location::parse("/playlists/00000000-0000-4000-8000-000000000001");
    let visit = |app: &mut App| {
        playlists::enter(app, &loc);
        app.settle_sync();
        let d = app.pages.playlists.detail.as_ref().unwrap();
        assert_eq!(d.error, None);
        assert_eq!(d.shown_idx.len(), 10_000);
    };
    let start = Instant::now();
    visit(&mut app);
    elapsed("cold", start);
    let start = Instant::now();
    for _ in 0..3 { visit(&mut app); }
    elapsed("revisit", start);
    let start = Instant::now();
    crate::overlays::collection_play::library(&mut app, false);
    app.settle_sync();
    elapsed("library", start);
    assert_eq!(app.player.queue.len(), 10_000);
}

/// Large compilation artist and a long singles catalogue with explicit,
/// clean and duplicate copies. First-seen order and the opened copy matter.
#[test]
#[ignore = "release workload"]
fn perf_discography() {
    use crate::core::artist_releases::{
        ArtistRelease, ReleaseKind, fold_release_versions, library_artist_releases, release_versions_of,
    };
    let tracks: Vec<_> = (0..12_000).map(|i| TrackListItem {
        album_id: Some(format!("id-{}", i % 3000)),
        album_title: Some(format!("Album {}", i % 3000)),
        ..track(i)
    }).collect();
    let start = Instant::now();
    let local = library_artist_releases(black_box(&tracks));
    eprintln!("group_ns={}", start.elapsed().as_nanos());
    assert_eq!(local.len(), 3000);
    for (i, r) in local.iter().enumerate() {
        assert_eq!(r.track_count, 4);
        assert_eq!(r.id, format!("id-{i}"));
    }

    let mut releases = Vec::new();
    for i in 0..3000 {
        let mut r = ArtistRelease {
            source_id: Some(format!("clean-{i}")),
            title: format!("Single {i}"),
            kind: Some(ReleaseKind::Single),
            track_count: 1,
            explicit: Some(false),
            ..Default::default()
        };
        releases.push(r.clone());
        if i % 10 == 0 {
            r.source_id = Some(format!("explicit-{i}"));
            r.explicit = Some(true);
            releases.push(r.clone());
            r.source_id = Some(format!("copy-{i}"));
            releases.push(r);
        }
    }
    let start = Instant::now();
    let folded = fold_release_versions(black_box(&releases));
    eprintln!("fold_ns={}", start.elapsed().as_nanos());
    assert_eq!(folded.len(), 3000);
    assert_eq!(folded.iter().filter(|r| r.explicit == Some(true)).count(), 300);
    let start = Instant::now();
    let versions = release_versions_of(black_box(&releases), "copy-2990").unwrap();
    eprintln!("variants_ns={}", start.elapsed().as_nanos());
    assert_eq!(versions.len(), 2);
    assert_eq!(versions[0].source_id.as_deref(), Some("copy-2990"));
    assert_eq!(versions[1].source_id.as_deref(), Some("clean-2990"));
}
