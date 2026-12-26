use super::*;
use crate::api::testing::{MockServer, Res};
use crate::player::core::track;

fn playlist(n: usize, role: &str) -> Playlist {
    serde_json::from_value(serde_json::json!({"id": format!("p{n}"), "name": format!("Mix {n}"), "effective_role": role})).unwrap()
}

#[test]
fn prepending_a_playlist_keeps_the_top_or_the_scrolled_row_in_place() {
    for offset in [0.0, 12.0] {
        let mut app = App::for_tests(None);
        app.playlists.set((0..200).map(|i| playlist(i, "editor")).collect());
        open(&mut app, track("song"), [20.0; 2], MenuContext::default());
        let m = app.overlays.track_menu.menu.as_mut().unwrap();
        m.fresh = true;
        m.highlight = Some(Item::Playlist("p0".into()));
        let draw = |app: &App, cx: &mut rune::Cx<App>| view(app, &app.theme(), cx).unwrap();
        let mut rt = rune::Runtime::new(app, draw, (800.0, 600.0), rune::Env::new(true, 1.0));
        rt.frame(0.0);
        rt.update(|_, tx| tx.scroll_to_instant("ctx-scroll", 0.0, offset));
        rt.frame(0.02);
        rt.settle_all();
        rt.frame(0.02);
        let row = |rt: &rune::Runtime<App>, key: &str| rt.elements().into_iter().find(|e| !e.exiting && e.key.as_deref() == Some(key)).unwrap();
        let before = row(&rt, "ctx-pl-p0");
        assert_eq!(before.scrolled[1], offset);

        rt.update(|app, tx| {
            app.playlists.update(|list| list.insert(0, playlist(200, "owner")));
            tx.instant();
        });
        rt.frame(0.02);
        let after = row(&rt, if offset == 0.0 { "ctx-pl-p200" } else { "ctx-pl-p0" });
        assert!(row(&rt, "track-menu-layer").focused);
        assert_eq!(rt.state.overlays.track_menu.menu.as_ref().unwrap().highlight, Some(Item::Playlist("p0".into())));
        assert!((after.visible[3] - before.visible[3]).abs() < 0.5);
        assert!((after.rect[1] - before.rect[1]).abs() < 0.5);
    }
}

#[test]
fn playlist_window_reveals_keyboard_targets_and_clicks_by_id_after_reorder() {
    let mut app = App::for_tests(None);
    let server = MockServer::start(vec![Res::new(204)]);
    app.playlists.set((0..400).map(|i| playlist(i, if i % 2 == 0 { "editor" } else { "viewer" })).collect());
    open(&mut app, track("song"), [20.0; 2], MenuContext::default());
    app.overlays.track_menu.menu.as_mut().unwrap().fresh = true;
    app.client = Some(server.client());

    let draw = |app: &App, cx: &mut rune::Cx<App>| view(app, &app.theme(), cx).unwrap();
    let mut rt = rune::Runtime::new(app, draw, (800.0, 600.0), rune::Env::new(true, 1.0));
    rt.frame(0.0);
    assert!(rt.find("ctx-pl-p0").is_some());
    assert!(rt.find("ctx-pl-p1").is_none());
    assert!(rt.find("ctx-pl-p398").is_none());

    let end = KeyEvent { key: Key::End, mods: Default::default() };
    rt.update(|app, tx| assert!(on_key(app, &end, tx)));
    rt.frame(0.02);
    let last = rt.elements().into_iter().find(|e| e.key.as_deref() == Some("ctx-pl-p398")).unwrap();
    assert_eq!(last.label.as_deref(), Some("Mix 398"));
    assert_eq!(last.role, "menuitem");
    assert!(last.visible[3] > 27.0);

    rt.update(|app, tx| {
        app.playlists.update(|list| list.reverse());
        assert!(on_key(app, &end, tx));
    });
    rt.frame(0.02);
    rt.settle_all();
    rt.frame(0.02);
    let (x, y) = rt.find("ctx-pl-p0").unwrap();
    rt.pointer_down(x, y);
    rt.pointer_up(x, y);
    rt.frame(0.02);
    assert_eq!(server.requests().len(), 1);
    assert_eq!(server.requests()[0].path, "/api/playlists/p0/tracks");
    assert_eq!(server.requests()[0].json()["track_ids"], serde_json::json!(["song"]));
}

#[test]
fn stale_or_already_added_playlists_do_not_accept_an_add() {
    let server = MockServer::start(vec![Res::new(204)]);
    let mut app = App::for_tests(None);
    app.playlists.set(vec![playlist(1, "owner")]);
    open(&mut app, track("song"), [0.0; 2], MenuContext::default());
    app.client = Some(server.client());
    let m = app.overlays.track_menu.menu.as_mut().unwrap();
    m.highlight = Some(Item::Playlist("p1".into()));
    let enter = |app: &mut App| {
        assert!(on_key(app, &KeyEvent { key: Key::Enter, mods: Default::default() }, &mut rune::Tx::default()));
        app.settle_sync();
    };
    enter(&mut app);
    app.overlays.track_menu.menu.as_mut().unwrap().fresh = true;
    app.playlists.set(vec![playlist(2, "owner")]);
    enter(&mut app);
    app.playlists.set(vec![playlist(1, "viewer")]);
    enter(&mut app);
    assert!(server.requests().is_empty());
    app.playlists.set(vec![playlist(1, "editor")]);
    enter(&mut app);
    enter(&mut app);
    assert_eq!(server.requests().len(), 1);
    assert_eq!(server.requests()[0].path, "/api/playlists/p1/tracks");
}

#[test]
fn clicking_a_disabled_destination_keeps_retry_available_until_tab_closes_the_menu() {
    let mut app = App::for_tests(None);
    app.playlists.set(vec![playlist(1, "owner")]);
    open(&mut app, track("song"), [20.0; 2], MenuContext::default());
    app.overlays.track_menu.menu.as_mut().unwrap().playlists_error = Some("Offline".into());
    let draw = |app: &App, cx: &mut rune::Cx<App>| view(app, &app.theme(), cx).unwrap_or_else(rune::el);
    let mut rt = rune::Runtime::new(app, draw, (800.0, 600.0), rune::Env::new(true, 1.0));
    rt.frame(0.0);
    let (x, y) = rt.find("ctx-pl-p1").unwrap();
    rt.pointer_down(x, y);
    rt.pointer_up(x, y);
    rt.frame(0.02);
    assert!(rt.find("ctx-retry-item").is_some());
    rt.key(KeyEvent { key: Key::Tab, mods: Default::default() });
    rt.frame(0.02);
    assert!(!rt.state.overlays.track_menu.is_open());
}
