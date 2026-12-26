use super::*;
use crate::api::testing::{MockServer, Res};
use crate::api::{Me, Role};

fn rows(ids: &str) -> Vec<TrackListItem> {
    ids.chars().map(|c| TrackListItem { id: c.to_string(), title: c.to_string(), ..Default::default() }).collect()
}

fn reply(ids: &str) -> Res {
    Res::json(&serde_json::to_string(&rows(ids)).unwrap())
}

fn setup(server: &MockServer) -> App {
    let mut app = App::for_tests(Some(server.client()));
    refresh(&mut app);
    app.settle_sync();
    app
}

fn assert_ids(app: &App, ids: &str) {
    assert_eq!(*app.pages.favorites.tracks, rows(ids));
    assert_eq!(app.pages.favorite_ids, rows(ids).into_iter().map(|r| r.id).collect());
}

#[test]
fn home_and_shell_share_first_load_but_later_visits_revalidate() {
    let server = MockServer::with_handler(|_| Res::json("[]"));
    let mut app = App::for_tests(Some(server.client()));
    app.signed_in(Me { id: "u".into(), username: "user".into(), role: Role::User, must_reset_password: false });
    app.settle_sync();
    let count = |path: &str| server.requests().iter().filter(|r| r.path == path).count();
    assert_eq!(count("/api/favorites?limit=all"), 1);
    assert_eq!(count("/api/playlists"), 1);
    enter(&mut app, &Location::parse("/favorites"));
    app.settle_sync();
    assert_eq!(count("/api/favorites?limit=500&offset=0"), 1);
}

#[test]
fn heart_reads_just_the_first_row_and_preserves_playing_snapshot() {
    let server = MockServer::start(vec![reply("ab"), Res::new(204), reply("c"), Res::new(204)]);
    let mut app = setup(&server);
    let playing = queue(&app);
    assert!(Arc::ptr_eq(&playing, &app.pages.favorites.tracks));
    toggle(&mut app, "c");
    app.settle_sync();
    assert_ids(&app, "cab");
    assert_eq!(server.requests()[2].path, "/api/favorites?limit=1&offset=0");
    let list = Arc::as_ptr(&app.pages.favorites.tracks);
    toggle(&mut app, "a");
    toggle(&mut app, "a"); // duplicate click while busy
    assert_ids(&app, "cb");
    app.settle_sync();
    assert_eq!(server.requests().len(), 4);
    assert_eq!(list, Arc::as_ptr(&app.pages.favorites.tracks));
    assert_eq!(*playing, rows("ab"));
}

#[test]
fn unexpected_first_row_falls_back_to_server_order() {
    let server = MockServer::start(vec![reply("ab"), Res::new(204), reply("a"), reply("acb")]);
    let mut app = setup(&server);
    toggle(&mut app, "c");
    app.settle_sync();
    assert_ids(&app, "acb");
    assert_eq!(server.requests()[3].path, "/api/favorites?limit=500&offset=0");
}

#[test]
fn unchanged_refresh_preserves_the_queue_but_changed_metadata_lands() {
    let mut renamed = rows("ab");
    renamed[1].title = "Renamed".into();
    let server = MockServer::start(vec![reply("ab"), reply("ab"), Res::json(&serde_json::to_string(&renamed).unwrap())]);
    let mut app = setup(&server);
    let playing = queue(&app);
    let revision = app.pages.favorites.revision;
    refresh(&mut app);
    app.settle_sync();
    assert!(Arc::ptr_eq(&playing, &app.pages.favorites.tracks));
    assert_eq!(app.pages.favorites.revision, revision);
    refresh(&mut app);
    app.settle_sync();
    assert_eq!(*app.pages.favorites.tracks, renamed);
    assert_eq!(*playing, rows("ab"));
    assert_ne!(app.pages.favorites.revision, revision);
}

#[test]
fn the_newest_heart_can_be_restored_if_an_immediate_undo_fails() {
    let server = MockServer::start(vec![reply("ab"), Res::new(204), reply("c"), Res::new(500)]);
    let mut app = setup(&server);
    toggle(&mut app, "c");
    // Undo after the write succeeds but before the newest row is applied.
    app.net.sender().send(|app| toggle(app, "c"));
    app.settle_sync();
    assert_ids(&app, "cab");
    assert!(app.pages.favorites.deduplicated);
}

#[test]
fn concurrent_removal_rollbacks_preserve_positions_in_either_order() {
    for order in ["bda", "adb", "dba"] {
        let mut s = State { tracks: Arc::new(rows("abcde")), ..Default::default() };
        for id in ["b", "d", "a"] { s.hide(id); }
        assert_eq!(*s.tracks, rows("ce"));
        for id in order.chars() { s.restore(&id.to_string()); }
        assert_eq!(*s.tracks, rows("abcde"));
    }
    let server = MockServer::start(vec![reply("abcde"), Res::new(500), Res::new(204), Res::new(500)]);
    let mut app = setup(&server);
    for id in ["d", "b", "a"] { toggle(&mut app, id); }
    assert_ids(&app, "ce");
    app.settle_sync();
    assert_ids(&app, "acde");
    assert!(app.pages.favorites.removed.is_empty());
}

#[test]
fn concurrent_adds_fetch_a_single_complete_snapshot() {
    let server = MockServer::start(vec![reply("ab"), Res::new(204), Res::new(204), reply("dcab")]);
    let mut app = setup(&server);
    toggle(&mut app, "c");
    toggle(&mut app, "d");
    app.settle_sync();
    assert_ids(&app, "dcab");
    assert_eq!(server.requests().len(), 4);
}

#[test]
fn selection_counts_visible_copies_when_a_refresh_overlaps_new_hearts() {
    use crate::ui::track_select::toggle_row;

    // The refresh can already include the row the newest read returns.
    let server = MockServer::start(vec![reply(""), reply("c"), Res::new(204), Res::new(204), reply("c")]);
    let mut app = setup(&server);
    refresh(&mut app);
    toggle(&mut app, "b");
    toggle(&mut app, "c");
    app.settle_sync();
    toggle_row(&mut app, "favorites", selection_rows, "c", 0, false);
    let s = app.widgets.lists.selection("favorites");
    let rows = selection_rows(&app);
    assert_eq!(s.all_some(rows), (s.selected(rows).len() == rows.len(), true));
}

#[test]
fn a_new_heart_also_checks_rows_held_for_rollback() {
    let server = MockServer::start(vec![reply(""), reply("c"), Res::new(204), Res::new(204), reply("c"), Res::new(500)]);
    let mut app = setup(&server);
    refresh(&mut app);
    toggle(&mut app, "b");
    toggle(&mut app, "c");
    // The refresh already installed c. Hide it while the newest read is out.
    app.net.sender().send(|app| toggle(app, "c"));
    app.settle_sync();
    assert_eq!(*app.pages.favorites.tracks, rows("c"));
    assert!(!app.pages.favorites.deduplicated);
}

#[test]
fn a_refresh_cannot_roll_back_a_pending_heart_or_leak_across_sessions() {
    let server = MockServer::start(vec![reply("ab"), reply("ab"), Res::new(204), reply("c"), Res::new(500)]);
    let mut app = setup(&server);
    refresh(&mut app);
    toggle(&mut app, "c");
    app.settle_sync();
    assert_ids(&app, "cab");
    toggle(&mut app, "a");
    app.signed_out();
    app.settle_sync();
    assert_ids(&app, "");
}

#[test]
fn an_unauthorized_newest_read_does_not_retry_the_full_collection() {
    let server = MockServer::start(vec![reply("ab"), Res::new(204), Res::new(401)]);
    let mut app = setup(&server);
    toggle(&mut app, "c");
    app.settle_sync();
    assert_eq!(server.requests().len(), 3);
    assert!(app.client.as_ref().unwrap().take_unauthorized());
}

#[test]
fn a_removal_after_an_overlapping_add_uses_the_confirmed_order() {
    let server = MockServer::start(vec![reply("ab"), Res::new(204), Res::new(204), reply("ccb")]);
    let mut app = setup(&server);
    toggle(&mut app, "c");
    toggle(&mut app, "a");
    app.settle_sync();
    assert_eq!(server.requests()[3].path, "/api/favorites?limit=500&offset=0");
    assert_ids(&app, "cb");
}

fn tagged(ids: &str, tag: &str) -> Res {
    reply(ids).header("ETag", tag)
}

fn revisit(app: &mut App) {
    refresh(app);
    app.settle_sync();
    assert_eq!(app.pages.favorites.error, None);
}

#[test]
fn a_304_reuses_the_snapshot_and_a_200_updates_even_just_metadata() {
    let mut renamed = rows("ab");
    renamed[1].artist = Some("Artist".into());
    let server = MockServer::start(vec![
        tagged("ab", "\"1\""), Res::new(304), tagged("ab", "\"2\""),
        Res::json(&serde_json::to_string(&renamed).unwrap()).header("ETag", "\"3\""),
        tagged("ba", "\"4\""), tagged("bc", "\"5\""),
    ]);
    let mut app = setup(&server);
    let playing = queue(&app);
    let revision = app.pages.favorites.revision;
    revisit(&mut app);
    revisit(&mut app);
    assert!(Arc::ptr_eq(&playing, &app.pages.favorites.tracks));
    assert_eq!(app.pages.favorites.revision, revision);
    revisit(&mut app);
    assert_eq!(*app.pages.favorites.tracks, renamed);
    assert_eq!(*playing, rows("ab"));
    revisit(&mut app);
    assert_ids(&app, "ba");
    revisit(&mut app);
    assert_ids(&app, "bc");
    let requests = server.requests();
    assert!(requests.iter().all(|r| r.path == "/api/favorites?limit=all"));
    let tags: Vec<_> = requests.iter().map(|r| r.header("If-None-Match")).collect();
    let expected = [None, Some("\"1\""), Some("\"1\""), Some("\"2\""), Some("\"3\""), Some("\"4\"")];
    assert_eq!(tags, expected.map(|t| t.map(str::to_owned)));
}

#[test]
fn validators_do_not_follow_local_edits_or_a_new_session() {
    let server = MockServer::start(vec![tagged("ab", "\"original\"")]);
    let mut app = setup(&server);
    Arc::make_mut(&mut app.pages.favorites.tracks).reverse();
    revisit(&mut app);
    assert_ids(&app, "ab");
    app.pages.favorites.tracks = Arc::new(rows("cd"));
    revisit(&mut app);
    assert_ids(&app, "ab");
    app.client.as_ref().unwrap().advance_auth_generation();
    revisit(&mut app);
    refresh(&mut app);
    app.signed_out();
    app.settle_sync();
    assert_ids(&app, "");
    revisit(&mut app);
    assert_ids(&app, "ab");
    let requests = server.requests();
    assert_eq!(requests.len(), 6);
    for (i, request) in requests.iter().enumerate() {
        assert_eq!(request.header("If-None-Match").is_some(), i == 4);
    }
}

#[test]
fn a_late_304_and_a_refresh_during_a_write_cannot_validate_optimistic_rows() {
    let server = MockServer::start(vec![
        tagged("ab", "\"1\""), Res::new(304), Res::new(204), tagged("b", "\"2\""),
        Res::new(204), tagged("b", "\"2\""), tagged("cb", "\"3\""), Res::new(304),
    ]);
    let mut app = setup(&server);
    refresh(&mut app);
    toggle(&mut app, "a");
    app.settle_sync();
    assert_ids(&app, "b");
    revisit(&mut app);
    toggle(&mut app, "c");
    refresh(&mut app);
    app.settle_sync();
    assert_ids(&app, "cb");
    revisit(&mut app);
    let requests = server.requests();
    assert_eq!(requests.len(), 8);
    assert_eq!(requests[1].header("If-None-Match").as_deref(), Some("\"1\""));
    for i in [3, 5, 6] { assert_eq!(requests[i].header("If-None-Match"), None); }
    assert_eq!(requests[7].header("If-None-Match").as_deref(), Some("\"3\""));
}

#[test]
fn a_changed_reply_racing_a_heart_never_names_the_merged_list() {
    let server = MockServer::start(vec![
        tagged("ab", "\"1\""), tagged("cab", "\"2\""), Res::new(204), tagged("cb", "\"3\""),
    ]);
    let mut app = setup(&server);
    refresh(&mut app);
    toggle(&mut app, "a");
    app.settle_sync();
    assert_ids(&app, "cb");
    revisit(&mut app);
    assert_eq!(server.requests()[3].header("If-None-Match"), None);
}

#[test]
fn mismatched_304_rechecks_from_zero_and_switches_to_pages_only_on_success() {
    let server = MockServer::start(vec![
        tagged("ab", "\"1-gzip\""),
        Res::new(304).header("ETag", "\"1\""), Res::new(503),
        Res::new(304).header("ETag", "\"1\""), reply("bc"),
        reply("cd"),
    ]);
    let mut app = setup(&server);
    refresh(&mut app);
    app.settle_sync();
    assert!(app.pages.favorites.error.is_some());
    assert_ids(&app, "ab");
    revisit(&mut app);
    assert_ids(&app, "bc");
    revisit(&mut app);
    assert_ids(&app, "cd");
    let requests = server.requests();
    assert_eq!(requests.len(), 6);
    for i in [1, 3] {
        assert_eq!(requests[i].header("If-None-Match").as_deref(), Some("\"1-gzip\""));
    }
    for i in [2, 4, 5] {
        assert_eq!(requests[i].path, "/api/favorites?limit=500&offset=0");
        assert_eq!(requests[i].header("If-None-Match"), None);
    }
}

#[test]
fn a_failed_or_partial_read_never_commits_a_prefix_or_a_new_tag() {
    let server = MockServer::start(vec![
        tagged("ab", "\"1\""),
        tagged("a", "\"partial\"").status(206), Res::json("[").header("ETag", "\"broken\""),
        Res::new(401), Res::new(304),
    ]);
    let mut app = setup(&server);
    for i in 1..=3 {
        refresh(&mut app);
        app.settle_sync();
        assert!(app.pages.favorites.error.is_some());
        assert_ids(&app, "ab");
        assert_eq!(server.requests().len(), i + 1);
    }
    assert!(app.client.as_ref().unwrap().take_unauthorized());
    revisit(&mut app);
    assert!(server.requests()[1..].iter().all(|r| r.header("If-None-Match").as_deref() == Some("\"1\"")));
}

#[test]
fn an_old_server_gets_no_repeat_probe_and_no_partial_success() {
    let tracks: Vec<_> = (0..700).map(|i| TrackListItem { id: i.to_string(), ..Default::default() }).collect();
    let page = |range: std::ops::Range<usize>| Res::json(&serde_json::to_string(&tracks[range]).unwrap());
    let server = MockServer::start(vec![
        page(0..200), page(200..700), reply(""), page(0..500), page(500..700),
    ]);
    let mut app = setup(&server);
    assert_eq!(*app.pages.favorites.tracks, tracks);
    let list = app.pages.favorites.tracks.clone();
    revisit(&mut app);
    assert!(Arc::ptr_eq(&list, &app.pages.favorites.tracks));
    let paths: Vec<_> = server.requests().into_iter().map(|r| r.path).collect();
    assert_eq!(paths, [
        "/api/favorites?limit=all", "/api/favorites?limit=500&offset=200", "/api/favorites?limit=500&offset=700",
        "/api/favorites?limit=500&offset=0", "/api/favorites?limit=500&offset=500",
    ]);
}
