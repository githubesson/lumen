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
