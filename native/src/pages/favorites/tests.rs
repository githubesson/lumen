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
    assert_eq!(count("/api/favorites?limit=500&offset=0"), 1);
    assert_eq!(count("/api/playlists"), 1);
    enter(&mut app, &Location::parse("/favorites"));
    app.settle_sync();
    assert_eq!(count("/api/favorites?limit=500&offset=0"), 2);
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
