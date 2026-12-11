use super::logic::entry;
use super::*;

/// Rows titled by their ids, at positions 0..n.
fn rows(ids: &[&str]) -> Vec<PlaylistTrackEntry> {
    ids.iter().enumerate().map(|(n, id)| entry(n as u32, id)).collect()
}

/// Every index the table holds points at a row, and its queue items are
/// those rows.
fn assert_in_step(d: &Detail) {
    let rows = d.tracks.as_deref().unwrap_or(&[]);
    assert_eq!((d.order.len(), d.queue().len()), (rows.len(), rows.len()));
    assert!(d.order.iter().chain(&d.shown_idx).all(|&i| i < rows.len()));
    let shown: Vec<&str> = d.shown_idx.iter().map(|&i| rows[i].track_id.as_str()).collect();
    let items: Vec<&str> = d.shown_items().iter().map(|t| t.id.as_str()).collect();
    assert_eq!(shown, items);
}

#[test]
fn removing_a_row_redoes_the_tables_indices_before_the_next_view() {
    let mut d = Detail::new("p", 1, None, None);
    d.set_tracks(Some(rows(&["a1", "b2", "a3", "b4", "a5"]).into()));
    d.derive("a".into());
    assert_eq!(d.shown_idx, [0, 2, 4]);
    // The view right after the handler: no `sync` has run, and index 4
    // would now be past the rows.
    d.set_tracks(Some(logic::remove_entry(d.tracks.as_deref().unwrap(), 4).into()));
    assert_in_step(&d);
    assert_eq!(d.shown_idx, [0, 2]);
    // Still filtered by the search the table showed.
    assert_eq!(d.shown_query, "a");
}

#[test]
fn a_new_sort_shows_in_the_next_view() {
    let mut d = Detail::new("p", 1, None, None);
    d.set_tracks(Some(rows(&["c", "a", "b"]).into()));
    d.set_sort(SortKey::Title, true);
    assert_eq!(d.shown_idx, [1, 2, 0]);
    d.set_sort(SortKey::Title, false);
    assert_eq!(d.shown_idx, [0, 2, 1]);
    d.set_tracks(Some(logic::remove_entry(d.tracks.as_deref().unwrap(), 0).into()));
    assert_in_step(&d);
    assert_eq!(d.shown_idx, [1, 0]);
    // The Select fires on re-picking its current value: under a search,
    // that must not filter again or re-version the virtual rows.
    d.derive("a".into());
    let (rev, shown) = (d.shown_rev, d.shown_idx.clone());
    d.set_sort(SortKey::Title, false);
    assert_eq!((d.shown_rev, &d.shown_idx), (rev, &shown));
}

#[test]
fn the_table_only_converts_requested_rows_and_keeps_playback_stable_across_edits() {
    let mut app = App::for_tests(None);
    let mut d = Detail::new("p", 1, None, None);
    d.set_tracks(Some(rows(&["c", "a", "b"]).into()));
    assert!(d.queue_items.get().is_none());
    assert!(d.search_keys.is_empty());
    assert!(d.ids.get().is_none());
    app.pages.playlists.detail = Some(d);
    app.pages.playlists.fields.search.text = "  A ".into();
    assert!(sync(&mut app));
    assert!(!sync(&mut app));
    assert_eq!(shown_source(&app)[0].id, "a");
    assert!(detail(&app).unwrap().queue_items.get().is_none());
    tracks::play(&mut app, "a");
    let playing = queue_source(&app);
    assert_eq!(app.player.queue.len(), 3);
    assert!(std::ptr::eq(&playing[1], app.player.current().unwrap()));
    app.pages.playlists.fields.search.text.clear();
    assert!(sync(&mut app));
    assert!(std::ptr::eq(shown_source(&app), playing.as_slice()));
    detail_mut(&mut app).unwrap().set_sort(SortKey::Title, true);
    assert_eq!(queue_source(&app)[0].id, "a");
    assert_eq!(app.player.queue[0].id, "c");
    app.pages.playlists.fields.search.text = "c".into();
    assert!(sync(&mut app));
    assert_eq!(shown_source(&app)[0].id, "c");
    assert!(detail(&app).unwrap().ids().contains("a"));
    detail_mut(&mut app).unwrap().set_tracks(Some(rows(&["x", "y", "z"]).into()));
    assert!(!detail(&app).unwrap().ids().contains("a"));
    assert!(detail(&app).unwrap().ids().contains("y"));
    assert!(shown_source(&app).is_empty());
    assert_eq!(app.player.current().unwrap().id, "a");
    assert_eq!(queue_source(&app)[0].id, "x");
}

#[test]
fn cached_rows_are_shared_until_a_new_edit_replaces_them() {
    let mut app = App::for_tests(None);
    let mut d = Detail::new("p", 1, None, None);
    d.loaded = Some(serde_json::from_str(r#"{"id":"p","name":"Playlist"}"#).unwrap());
    d.set_tracks(Some(rows(&["a", "b"]).into()));
    app.pages.playlists.detail = Some(d);
    write_cache(&mut app);
    let Some(Resource::Playlist(cached)) = app.pages.cache.get("playlist:p") else { panic!() };
    assert!(Arc::ptr_eq(&cached.tracks, detail(&app).unwrap().tracks.as_ref().unwrap()));
    detail_mut(&mut app).unwrap().set_tracks(Some(rows(&["a"]).into()));
    write_cache(&mut app);
    assert_eq!(cached.tracks.len(), 2);
    let Some(Resource::Playlist(fresh)) = app.pages.cache.get("playlist:p") else { panic!() };
    assert_eq!(fresh.tracks.len(), 1);
}
