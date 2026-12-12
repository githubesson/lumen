//! Run with cargo test --release large_library -- --ignored --nocapture
//! for local comparisons. No network, audio device, or wall-time assertions.

use super::*;
use crate::ui::track_select;
use std::hint::black_box;
use std::time::Instant;

fn median(name: &str, mut work: impl FnMut()) {
    measure(name, || (), |()| work());
}

fn measure<T>(name: &str, mut setup: impl FnMut() -> T, mut work: impl FnMut(T)) {
    work(setup());
    let mut samples = [std::time::Duration::ZERO; 9];
    for sample in &mut samples {
        let input = setup();
        let start = Instant::now();
        work(input);
        *sample = start.elapsed();
    }
    samples.sort();
    eprintln!("{name:32} {:?}", samples[samples.len() / 2]);
}

#[test]
#[ignore = "manual timing on a synthetic 10,000-track library"]
fn large_library() {
    let rows: Vec<_> = (0..10_000)
        .map(|i| {
            let mut row = logic::entry(i, &format!("track-{i:05}"));
            row.title = format!("Track {} · Édition", (i * 7919) % 10_000);
            row.artist = Some(format!("Artist {}", i % 200));
            row.album_title = Some(format!("Album {}", i / 10));
            row.duration_ms = 180_000;
            row
        })
        .collect();
    let mut app = App::for_tests(None);
    measure(
        "load playlist and first play",
        || rows.clone(),
        |entries| {
            let mut detail = Detail::new("bench", 1, None, None);
            detail.set_tracks(Some(entries.into()));
            app.pages.playlists.detail = Some(detail);
            tracks::play(&mut app, black_box("track-05000"));
        },
    );
    let mut detail = Detail::new("bench", 1, None, None);
    detail.set_tracks(Some(rows.into()));
    median("title sort", || {
        black_box(logic::sort_for_display(detail.tracks.as_deref().unwrap(), SortKey::Title, true));
    });
    detail.set_sort(SortKey::Title, true);
    median("reverse title sort", || {
        detail.set_sort(SortKey::Title, !detail.sort_asc);
        black_box(&detail.shown_idx);
    });
    detail.set_sort(SortKey::Custom, true);
    median("filter 4 keystrokes and clear", || {
        for q in ["1", "12", "123", "1234", ""] {
            black_box(detail.derive(q.into()));
            black_box(&detail.shown_idx);
        }
    });
    app.pages.playlists.detail = Some(detail);
    let list = queue_source(&app).to_vec();
    median("play all from slice", || {
        black_box(app.player.start_list(&list, false));
    });
    median("remote queue window", || {
        black_box(crate::player::remote::build_remote_queue(&list[5000], &list));
    });
    median("play from cached playlist", || {
        tracks::play(&mut app, black_box("track-05000"));
    });
    median("shuffle on and off", || {
        app.player.set_shuffle(true);
        black_box(app.player.current());
        app.player.set_shuffle(false);
    });
    track_select::select_all(&mut app, TRACKS_LIST, shown_source);
    median("toggle after select all", || {
        track_select::toggle_row(&mut app, TRACKS_LIST, shown_source, "track-05000", 5000, false);
    });
    let mut tx = rune::Tx::default();
    app.ui.lyrics_open = true;
    crate::shell::player::lyrics::sync(&mut app);
    let lines = (0..500)
        .map(|i| crate::core::lyrics::SyncedLine { time: i as f64, text: format!("{i} 123 456 789"), section: false })
        .collect();
    app.ui.player.lyrics.parsed = crate::core::lyrics::LyricsContent::Synced(lines);
    app.player.position = 150.25;
    median("10,000 unchanged player UI polls", || {
        for _ in 0..10_000 {
            black_box(crate::shell::player::poll(&mut app, 0.0, &mut tx));
        }
    });
    median("10,000 changing player UI polls", || {
        for tick in 0..10_000 {
            app.player.position = (tick % 720) as f64 * 0.25;
            black_box(crate::shell::player::poll(&mut app, 0.0, &mut tx));
            tx = rune::Tx::default();
        }
    });
}

#[test]
#[ignore = "release workload"]
fn perf_playlist_edits() {
    // Remove 16 tracks in quick succession while the first write is out.
    // Time the immediate UI updates separately from the reconciled snapshot.
    use crate::api::testing::{MockServer, Res};
    let row = |i| {
        let mut row = logic::entry(i, &format!("t{i}"));
        row.title = format!("Title {i}");
        row.artist = Some(format!("Artist {}", i % 200));
        row.album_title = Some(format!("Record {}", i / 12));
        row
    };
    let rows: Vec<_> = (0..10_000).map(row).collect();
    let mut final_rows: Vec<_> = (0..10_000).filter(|i| !(5000..5016).contains(i)).map(row).collect();
    for (i, row) in final_rows.iter_mut().enumerate() { row.position = i as u32; }
    let body = serde_json::to_string(&PlaylistTracks { tracks: final_rows, ..Default::default() }).unwrap();
    let server = MockServer::with_handler(move |r| match r.method.as_str() {
        "DELETE" => Res::new(204),
        _ => Res::json(&body),
    });
    let mut app = App::for_tests(Some(server.client()));
    app.history.replace(crate::route::Location::parse("/playlists/p"));
    let mut d = Detail::new("p", 1, None, None);
    d.loaded = Some(serde_json::from_str(r#"{"id":"p","name":"Playlist"}"#).unwrap());
    d.full_load_done = true;
    d.set_tracks(Some(rows.into()));
    app.pages.playlists.detail = Some(d);
    write_cache(&mut app);
    let start = Instant::now();
    for _ in 0..16 { super::super::edits::remove(&mut app, 5000); }
    eprintln!("work_ns={}", start.elapsed().as_nanos());
    assert_eq!(detail(&app).unwrap().tracks.as_ref().unwrap()[5000].track_id, "t5016");
    app.settle_sync();
    let d = detail(&app).unwrap();
    assert_eq!(d.shown_idx.len(), 9984);
    assert_eq!(d.tracks.as_ref().unwrap()[5000].track_id, "t5016");
    assert_eq!(server.requests().len(), 17);
}

#[test]
#[ignore = "release workload"]
fn perf_playlist_selection() {
    // Open a playlist and select a range without playing anything. Changing
    // the filter must keep using the positions in the currently shown rows.
    let rows: Vec<_> = (0..10_000).map(|i| {
        let mut row = logic::entry(i, &format!("track-{i:05}"));
        row.title = format!("Track {i} · Édition");
        row.artist = Some(format!("Artist {}", i % 200));
        row.album_title = Some(format!("Record {}", i / 12));
        row
    }).collect();
    let mut app = App::for_tests(None);
    let mut d = Detail::new("bench", 1, None, None);
    d.set_tracks(Some(rows.into()));
    app.pages.playlists.detail = Some(d);
    let start = Instant::now();
    track_select::toggle_row(&mut app, TRACKS_LIST, shown_source, "track-05000", 5000, false);
    track_select::toggle_row(&mut app, TRACKS_LIST, shown_source, "track-05012", 5012, true);
    let range = start.elapsed();
    assert_eq!(app.widgets.lists.selection(TRACKS_LIST).ids.len(), 13);
    let start = Instant::now();
    for q in ["t", "tr", "tra", "trac", "track", "track 1"] {
        detail_mut(&mut app).unwrap().derive(q.into());
        let selected = app.widgets.lists.selection(TRACKS_LIST);
        assert!(selected.all_some(shown_source(&app)).1 || q == "track 1");
    }
    assert_eq!(shown_source(&app).len(), 1111);
    eprintln!("range_ns={} filter_ns={}", range.as_nanos(), start.elapsed().as_nanos());
}
