use super::logic::entry;
use super::*;

/// Rows titled by their ids, at positions 0..n.
fn rows(ids: &[&str]) -> Vec<PlaylistTrackEntry> {
    ids.iter().enumerate().map(|(n, id)| entry(n as u32, id)).collect()
}

/// Every index the table holds points at a row, and its queue items are
/// those rows.
fn assert_in_step(d: &Detail) {
    let rows = d.rows();
    assert_eq!((d.order.indices.len(), d.queue().len()), (rows.len(), rows.len()));
    assert!(d.order.indices.iter().chain(&d.shown_idx).all(|&i| i < rows.len()));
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
    d.set_tracks(Some(logic::remove_entry(d.rows().to_vec(), 4).into()));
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
    d.set_tracks(Some(logic::remove_entry(d.rows().to_vec(), 0).into()));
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
    assert!(d.order.items.get().is_none());
    assert!(d.search_keys.is_empty());
    assert!(d.ids.get().is_none());
    app.pages.playlists.detail = Some(d);
    app.pages.playlists.fields.search.text = "  A ".into();
    assert!(sync(&mut app));
    assert!(!sync(&mut app));
    assert_eq!(shown_source(&app)[0].id, "a");
    assert!(detail(&app).unwrap().order.items.get().is_none());
    tracks::play(&mut app, "a");
    let playing = queue_source(&app);
    assert_eq!(app.player.queue.len(), 3);
    assert!(std::ptr::eq(&playing[1], app.player.current().unwrap()));
    app.pages.playlists.fields.search.text.clear();
    assert!(sync(&mut app));
    assert!(std::ptr::eq(&shown_source(&app)[0], &playing[0]));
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
    assert!(Rc::ptr_eq(&cached.tracks, detail(&app).unwrap().tracks.as_ref().unwrap()));
    detail_mut(&mut app).unwrap().set_tracks(Some(rows(&["a"]).into()));
    write_cache(&mut app);
    assert_eq!(cached.tracks.len(), 2);
    let Some(Resource::Playlist(fresh)) = app.pages.cache.get("playlist:p") else { panic!() };
    assert_eq!(fresh.tracks.len(), 1);
}

#[test]
fn revisits_validate_the_complete_snapshot_and_never_erase_a_cached_cover() {
    use crate::api::testing::{MockServer, Res};
    use std::sync::atomic::{AtomicUsize, Ordering};
    let read = AtomicUsize::new(0);
    let server = MockServer::with_handler(move |r| {
        if r.path == "/api/playlists/p" {
            return Res::json(r#"{"id":"p","name":"Playlist","tidal_auto_download":true}"#);
        }
        assert_eq!(r.path, "/api/playlists/p/tracks");
        match read.fetch_add(1, Ordering::Relaxed) {
            0 => Res::json(r#"{"tracks":[{"position":0,"track_id":"a","album_id":"album","title":"A","added_at":""}],"tidal_queued":1,"tidal_quality_check":{"total":3,"pending":1,"upgraded":1,"failed":0}}"#)
                .header("ETag", "\"v1\""),
            1 | 2 => Res::new(304), // A proxy can omit the response ETag.
            3 => Res::json(r#"{"tracks":[{"position":0,"track_id":"b","title":"B","added_at":""}]}"#),
            _ => Res::new(404),
        }
    });
    let mut app = App::for_tests(Some(server.client()));
    app.playlists.set(serde_json::from_str(r#"[{"id":"p","name":"Playlist"}]"#).unwrap());
    enter(&mut app, "p");
    app.settle_sync();
    let first = detail(&app).unwrap().tracks.clone().unwrap();
    enter(&mut app, "p");
    assert!(detail(&app).unwrap().download.is_none());
    app.settle_sync();
    let d = detail(&app).unwrap();
    assert!(Rc::ptr_eq(&first, d.tracks.as_ref().unwrap()));
    assert_eq!(d.quality_check().unwrap().pending, 1);
    assert_eq!(d.download.as_ref().unwrap().queued, Some(1));
    assert_eq!(listed(&app, d).unwrap().cover.as_ref().unwrap().track_id, "a");
    let queue = queue_source(&app);
    load(&mut app, None);
    app.settle_sync();
    assert!(Arc::ptr_eq(&queue, &queue_source(&app)));
    enter(&mut app, "p");
    app.settle_sync();
    assert_eq!(shown_source(&app)[0].id, "b");
    assert!(detail(&app).unwrap().quality_check().is_none());
    enter(&mut app, "p");
    app.settle_sync();
    assert!(detail(&app).unwrap().gone);
    assert!(app.pages.cache.peek("playlist:p").is_none());
    let tags: Vec<_> = server.requests().iter()
        .filter(|r| r.path.ends_with("/tracks")).map(|r| r.header("If-None-Match")).collect();
    let tag = Some("\"v1\"".to_string());
    assert_eq!(tags, [None, tag.clone(), tag.clone(), tag, None]);
}

#[test]
fn a_reply_from_a_forgotten_session_cannot_fill_the_new_accounts_cache() {
    use crate::api::testing::{MockServer, Res};
    let server = MockServer::with_handler(|r| {
        if r.path.ends_with("/tracks") {
            Res::json(r#"{"tracks":[{"position":0,"track_id":"a","title":"A","added_at":""}]}"#).header("ETag", "\"old\"")
        } else {
            Res::json(r#"{"id":"p","name":"Playlist"}"#)
        }
    });
    let mut app = App::for_tests(Some(server.client()));
    enter(&mut app, "p");
    let old = detail(&app).unwrap().mount;
    // Both visits are the first load after a reset. Land the old result
    // after the new visit has started and before its own reply arrives.
    app.signed_out();
    app.client = None;
    enter(&mut app, "p");
    let d = detail_mut(&mut app).unwrap();
    d.load_gen = 1;
    assert_ne!(d.mount, old);
    app.settle_sync();
    assert!(detail(&app).unwrap().tracks.is_none());
    assert!(app.pages.cache.peek("playlist:p").is_none());
}

#[test]
fn edits_release_intermediate_snapshots_and_invalidate_old_reads() {
    use crate::api::testing::{MockServer, Res};
    let server = MockServer::with_handler(|r| match r.method.as_str() {
        "DELETE" => Res::new(204),
        _ if r.path.ends_with("/tracks") => Res::json(r#"{"tracks":[]}"#).header("ETag", "\"v2\""),
        _ => Res::json(r#"{"id":"p","name":"Playlist"}"#),
    });
    let mut app = App::for_tests(Some(server.client()));
    app.history.replace(crate::route::Location::parse("/playlists/p"));
    let mut d = Detail::new("p", 1, None, None);
    d.loaded = Some(serde_json::from_str(r#"{"id":"p","name":"Playlist"}"#).unwrap());
    d.full_load_done = true;
    d.download = Some(Download::default());
    d.set_tracks(Some(rows(&["a", "b", "c"]).into()));
    d.etag = Some("\"v1\"".into());
    app.pages.playlists.detail = Some(d);
    load(&mut app, None); // Its completion will race the edits.
    super::super::edits::remove(&mut app, 0);
    let intermediate = Rc::downgrade(detail(&app).unwrap().tracks.as_ref().unwrap());
    super::super::edits::remove(&mut app, 0);
    assert!(intermediate.upgrade().is_none());
    assert_eq!(shown_source(&app)[0].id, "c");
    assert!(detail(&app).unwrap().etag.is_none());
    let Some(Resource::Playlist(cached)) = app.pages.cache.peek("playlist:p") else { panic!() };
    assert!(cached.validation.is_none());
    app.settle_sync();
    assert!(shown_source(&app).is_empty());
    assert_eq!(detail(&app).unwrap().etag.as_deref(), Some("\"v2\""));
    let reads: Vec<_> = server.requests().into_iter().filter(|r| r.path.ends_with("/tracks")).collect();
    assert_eq!(reads.len(), 2);
    assert_eq!(reads[1].header("If-None-Match"), None);
}

#[test]
fn leaving_a_playlist_keeps_playback_and_finishes_pending_edits() {
    use crate::api::testing::{MockServer, Res};
    let server = MockServer::with_handler(|r| match r.method.as_str() {
        "DELETE" => Res::new(204),
        _ => Res::new(404),
    });
    let mut app = App::for_tests(Some(server.client()));
    app.history.replace(crate::route::Location::parse("/playlists/p"));
    let mut d = Detail::new("p", 1, None, None);
    d.set_tracks(Some(rows(&["a", "b", "c"]).into()));
    app.pages.playlists.detail = Some(d);
    tracks::play(&mut app, "a");
    super::super::edits::remove(&mut app, 0);
    super::super::edits::remove(&mut app, 0);
    assert_eq!(pending(&app, 1), 2);

    app.navigate_to("/playlists/new");
    app.settle_sync();
    assert!(detail(&app).is_none());
    assert_eq!(app.player.current().unwrap().id, "a");
    assert_eq!(app.player.queue.len(), 3);
    assert_eq!(pending(&app, 1), 0);
    assert_eq!(server.requests().iter().filter(|r| r.method == "DELETE").count(), 2);
}

#[test]
fn selection_borrows_sorted_and_filtered_entries_without_duplicating_track_metadata() {
    use crate::ui::track_select::{select_all, toggle_row};
    let mut app = App::for_tests(None);
    let mut d = Detail::new("p", 1, None, None);
    d.set_tracks(Some(rows(&["album 3", "album 1", "other", "album 2"]).into()));
    d.set_sort(SortKey::Title, true);
    app.pages.playlists.detail = Some(d);
    toggle_row(&mut app, TRACKS_LIST, shown_source, "album 1", 0, false);
    toggle_row(&mut app, TRACKS_LIST, shown_source, "album 3", 2, true);
    let selection = app.widgets.lists.selection(TRACKS_LIST);
    assert_eq!(selection.ids.len(), 3);
    assert!(!selection.ids.contains("other"));
    assert_eq!(selection.all_some(shown_source(&app)), (false, true));
    detail_mut(&mut app).unwrap().derive("album".into());
    assert_eq!(app.widgets.lists.selection(TRACKS_LIST).all_some(shown_source(&app)), (true, true));
    select_all(&mut app, TRACKS_LIST, shown_source);
    assert!(app.widgets.lists.selection(TRACKS_LIST).ids.is_empty());
    let d = detail(&app).unwrap();
    assert!(d.order.items.get().is_none() && d.filtered_items.get().is_none());
}

fn playlist_table(ids: &[&str]) -> rune::Runtime<App> {
    let mut app = App::for_tests(None);
    let mut d = Detail::new("p", 1, None, None);
    d.loaded = Some(serde_json::from_str(r#"{"id":"p","name":"Playlist"}"#).unwrap());
    d.set_tracks(Some(rows(ids).into()));
    app.pages.playlists.detail = Some(d);
    let table = |app: &App, cx: &mut Cx<App>| {
        let t = app.theme();
        crate::ui::kit::scroll_area_with(&t, "content", view(app, &t, cx), true).h_full()
    };
    rune::Runtime::new(app, table, (1000.0, 900.0), rune::Env::default())
}

fn right_click(rt: &mut rune::Runtime<App>, key: &str) {
    rt.invalidate();
    rt.frame(0.02);
    rt.settle_all();
    rt.frame(0.25);
    let (x, y) = rt.find(key).unwrap();
    rt.secondary_down(x, y);
    rt.secondary_up(x, y);
    rt.frame(0.02);
    assert!(rt.state.overlays.track_menu.is_open());
}

fn menu_keys(app: &mut App, keys: [Key; 2]) {
    for key in keys {
        assert!(crate::keys::on_key(app, &key.into(), &mut rune::Tx::default()));
    }
    assert!(!app.overlays.track_menu.is_open());
}

#[test]
fn playlist_menu_only_builds_the_queue_on_play_and_shares_it_across_unchanged_reads() {
    let mut rt = playlist_table(&["a", "b", "c"]);
    right_click(&mut rt, "pl-row-1-b");
    // With no playlist destinations, Song info is the last action.
    menu_keys(&mut rt.state, [Key::End, Key::Enter]);
    assert_eq!(rt.state.overlays.track_info.track_id.as_deref(), Some("b"));
    assert!(detail(&rt.state).unwrap().order.items.get().is_none());
    crate::overlays::track_info::close(&mut rt.state);

    crate::ui::track_select::toggle_row(&mut rt.state, TRACKS_LIST, shown_source, "b", 1, false);
    right_click(&mut rt, "pl-row-1-b");
    assert!(detail(&rt.state).unwrap().order.items.get().is_none());
    menu_keys(&mut rt.state, [Key::Home, Key::Enter]);
    let first = queue_source(&rt.state);
    assert!(std::ptr::eq(rt.state.player.current().unwrap(), &first[1]));
    detail_mut(&mut rt.state).unwrap().apply_snapshot(PlaylistTracksIfChanged { etag: Some("same".into()), data: None });
    right_click(&mut rt, "pl-row-2-c");
    menu_keys(&mut rt.state, [Key::Home, Key::Enter]);
    assert!(std::ptr::eq(rt.state.player.current().unwrap(), &first[2]));
    assert!(Arc::ptr_eq(&first, &queue_source(&rt.state)));
}

#[test]
fn playlist_menu_plays_the_full_click_order_after_reversal_and_replacement() {
    let mut rt = playlist_table(&["c", "b", "a", "b"]);
    let d = detail_mut(&mut rt.state).unwrap();
    d.set_sort(SortKey::Title, true);
    d.derive("b".into());
    let original = Rc::downgrade(d.tracks.as_ref().unwrap());
    right_click(&mut rt, "pl-row-3-b");
    let d = detail_mut(&mut rt.state).unwrap();
    assert!(d.order.items.get().is_none() && d.filtered_items.get().is_none());
    d.set_sort(SortKey::Title, false);
    d.set_tracks(Some(rows(&["replacement"]).into()));
    menu_keys(&mut rt.state, [Key::Home, Key::Enter]);
    let queue = &rt.state.player.queue;
    assert_eq!(queue.iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["a", "b", "b", "c"]);
    assert!(std::ptr::eq(rt.state.player.current().unwrap(), &queue[1]));
    assert!(original.upgrade().is_none());
    assert!(detail(&rt.state).unwrap().order.items.get().is_none());
    assert_eq!(queue_source(&rt.state)[0].id, "replacement");
}

#[test]
fn playlist_menu_selection_uses_visible_rows_without_building_either_list() {
    let mut rt = playlist_table(&["y2", "hidden", "y1", "y2"]);
    crate::ui::track_select::select_all(&mut rt.state, TRACKS_LIST, shown_source);
    let d = detail_mut(&mut rt.state).unwrap();
    d.set_sort(SortKey::Title, true);
    d.derive("y".into());
    right_click(&mut rt, "pl-row-0-y2");
    let d = detail(&rt.state).unwrap();
    assert!(d.order.items.get().is_none() && d.filtered_items.get().is_none());
    menu_keys(&mut rt.state, [Key::Home, Key::Enter]);
    assert_eq!(rt.state.player.queue.iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["y1", "y2"]);
    assert_eq!(rt.state.widgets.lists.selection(TRACKS_LIST).ids.len(), 3);
    assert!(detail(&rt.state).unwrap().order.items.get().is_none());
}

#[test]
fn playlist_menu_filters_unavailable_tracks_from_a_shared_queue() {
    let mut rt = playlist_table(&["a", "b", "c"]);
    // The playlist wire entries don't carry availability. Exercise a
    // converted queue that already has it, just as other list menus do.
    let d = detail(&rt.state).unwrap();
    let mut items: Vec<_> = d.rows().iter().map(PlaylistTrackEntry::as_track).collect();
    items[1].unavailable = Some(true);
    d.order.items.set(Arc::new(items)).unwrap();
    right_click(&mut rt, "pl-row-2-c");
    menu_keys(&mut rt.state, [Key::Home, Key::Enter]);
    assert_eq!(rt.state.player.queue.iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["a", "c"]);
    assert_eq!(rt.state.player.current().unwrap().id, "c");
    assert_eq!(queue_source(&rt.state).len(), 3);
}

#[test]
fn playlist_menu_tracks_follow_selection_and_display_changes() {
    use crate::ui::track_select::{select_all, toggle_row};

    let mut rt = playlist_table(&["c", "a", "b", "b"]);
    let app = &mut rt.state;
    let selected = |app: &App| {
        let selection = app.widgets.lists.selection(TRACKS_LIST);
        selection.selected(shown_source(app)).into_iter().map(|t| t.id).collect::<Vec<_>>()
    };
    select_all(app, TRACKS_LIST, shown_source);
    assert_eq!(selected(app), ["c", "a", "b", "b"]);
    toggle_row(app, TRACKS_LIST, shown_source, "a", 1, false);
    assert_eq!(selected(app), ["c", "b", "b"]);
    detail_mut(app).unwrap().set_sort(SortKey::Title, true);
    assert_eq!(selected(app), ["b", "b", "c"]);
    detail_mut(app).unwrap().derive("b".into());
    assert_eq!(selected(app), ["b", "b"]);
    detail_mut(app).unwrap().set_tracks(Some(rows(&["b"]).into()));
    assert_eq!(selected(app), ["b"]);
    assert!(detail(app).unwrap().order.items.get().is_none());
}
