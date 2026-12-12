use super::*;
use crate::api::TrackSource;
use crate::player::core::track;
use crate::ui::{track_row, track_select};

#[test]
fn filtered_tables_borrow_rows_and_rebuild_on_backspace_or_replacement() {
    let mut app = App::for_tests(None);
    let mut a = track("alpha");
    a.artist = Some("Björk".into());
    a.album_title = Some("Debut".into());
    a.aka = Some("Alias".into());
    a.source = Some(TrackSource::Tidal);
    let mut b = track("beta");
    b.artist = Some("BJÖRK".into());
    b.source = Some(TrackSource::Local);
    let original = Arc::new(vec![a, b, track("other")]);
    app.pages.library.detail.tracks = Some(original.clone());
    landed(&mut app);
    assert!(Arc::ptr_eq(&detail_queue(&app), &original));
    for (q, expected) in [
        (" BJÖRK ", &[0, 1][..]), ("björk De", &[0]), ("björk missing", &[]), ("björk", &[0, 1]),
        ("debut alias tidal", &[0]), ("local", &[1]), ("beta björk", &[1]), ("", &[0, 1, 2]),
    ] {
        app.pages.library.detail.search.text = q.into();
        refilter(&mut app);
        let rows = detail_rows(&app);
        assert_eq!(rows.len(), expected.len(), "query {q}");
        for (t, &index) in rows.iter().zip(expected) { assert!(std::ptr::eq(t, &original[index])); }
    }
    app.pages.library.detail.search.text = "alias".into();
    refilter(&mut app);
    let rev = detail_rows(&app).revision;
    app.pages.library.detail.tracks = Some(Arc::new(vec![track("other")]));
    landed(&mut app);
    assert!(detail_rows(&app).is_empty());
    assert_ne!(detail_rows(&app).revision, rev);
    assert_eq!(detail_queue(&app)[0].id, "other");
}

#[test]
fn playing_a_match_keeps_the_whole_playable_list_and_first_duplicate() {
    let mut app = App::for_tests(None);
    let mut gone = track("missing");
    gone.unavailable = Some(true);
    let mut duplicate = track("a");
    duplicate.title = "Matched".into();
    app.pages.library.detail.tracks = Some(Arc::new(vec![track("first"), gone.clone(), track("a"), track("b"), duplicate]));
    app.pages.library.detail.search.text = "matched".into();
    landed(&mut app);
    let queue = detail_queue(&app);
    let shown = detail_rows(&app)[0].clone();
    assert_eq!(detail_rows(&app).len(), 1);
    let source = track_row::PlaySource::Shared(detail_queue);
    track_row::play_row(&mut app, &shown, source);
    assert_eq!(app.player.queue.iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["first", "a", "b", "a"]);
    assert_eq!(app.player.index, Some(1));
    assert!(std::ptr::eq(&app.player.queue[1], &queue[1]));
    track_row::play_row(&mut app, &gone, source);
    assert_eq!(app.player.index, Some(1));
    track_row::play_row(&mut app, &track("no-longer-listed"), source);
    assert_eq!(app.player.queue.len(), 1);
    assert_eq!(app.player.current().unwrap().id, "no-longer-listed");
}

#[test]
fn select_all_tracks_the_visible_subset_even_after_a_same_length_replacement() {
    let mut app = App::for_tests(None);
    app.pages.library.detail.tracks = Some(Arc::new(["a", "b", "c"].map(track).to_vec()));
    landed(&mut app);
    track_select::select_all(&mut app, "tracks", detail_rows);
    track_select::toggle_row(&mut app, "tracks", detail_rows, "c", 2, false);
    assert_eq!(app.widgets.lists.selection("tracks").ids.len(), 2);
    app.pages.library.detail.tracks = Some(Arc::new(["x", "b", "y"].map(track).to_vec()));
    landed(&mut app);
    track_select::toggle_row(&mut app, "tracks", detail_rows, "y", 2, false);
    let s = app.widgets.lists.selection("tracks");
    assert_eq!(s.ids.len(), 2);
    assert!(s.ids.contains("b") && s.ids.contains("y"));
    app.pages.library.detail.search.text = "track y".into();
    refilter(&mut app);
    let s = app.widgets.lists.selection("tracks");
    assert_eq!(s.all_some(detail_rows(&app)), (true, true));
    assert_eq!(s.selected(detail_rows(&app))[0].id, "y");
}
