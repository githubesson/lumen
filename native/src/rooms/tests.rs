//! `core/tests/listening-room.test.tsx` over the real local player and an
//! in-process HTTP fixture. Exercise the native WebSocket worker separately.

use super::*;
use crate::api::testing::{MockServer, Res};
use crate::api::{Client, Me};
use crate::net::{LateWaker, Net};
use crate::player::adapter::fake::FakeAdapter;

fn guest(server: &MockServer) -> (App, FakeAdapter) {
    let mut app = App::for_tests(Some(server.client()));
    app.session = crate::app::Session::SignedIn(Me {
        id: "guest".into(),
        username: "guest".into(),
        role: crate::api::Role::User,
        must_reset_password: false,
    });
    let adapter = FakeAdapter::default();
    app.player = Player::with_adapter(Box::new(adapter.clone()), true);
    app.rooms.session = Some(Session::new(Role::Guest, "MUSIC234".into(), Instant::now()));
    (app, adapter)
}

fn state(id: &str, position: f64, playing: bool) -> String {
    json!({
        "type":"state", "code":"MUSIC234", "hostOnline":true, "count":2,
        "trackId":id, "position":position, "playing":playing,
    })
    .to_string()
}

fn track(id: &str) -> Res {
    Res::json(
        &json!({
            "id":id, "title":id, "duration_ms":180000,
            "artists":[{"id":"a","name":"Artist"}, {"id":"c","name":"Composer","role":"composer"}],
        })
        .to_string(),
    )
}

#[test]
fn codes_and_host_capability() {
    assert_eq!(normalize("music-234 ").as_deref(), Some("MUSIC234"));
    assert_eq!(normalize("MUSIC012"), None);
    assert_eq!(normalize("not-a-code!"), None);
    let mut room = Session::new(Role::Host, String::new(), Instant::now());
    assert_eq!(room.hello(), json!({"type":"create"}));
    room.state.code = "MUSIC234".into();
    room.state.secret = Some("private".into());
    assert_eq!(room.hello(), json!({"type":"restore","code":"MUSIC234","secret":"private"}));
    room.role = Role::Guest;
    assert_eq!(room.hello(), json!({"type":"join","code":"MUSIC234"}));
}

#[test]
fn unavailable_recovery_depends_on_the_room_role() {
    let mut app = App::for_tests(None);
    let now = Instant::now();
    for (role, secret, hint) in [
        (Role::Host, Some("secret"), "Start a new room"),
        (Role::Host, None, "try again later"),
        (Role::Guest, None, "Check the code"),
    ] {
        let mut room = Session::new(role, "MUSIC234".into(), now);
        room.state.secret = secret.map(str::to_owned);
        app.rooms.session = Some(room);
        receive(&mut app, r#"{"type":"unavailable"}"#, now);
        assert!(app.rooms.session.is_none());
        assert!(app.rooms.error.unwrap().contains(hint));
    }
}

#[test]
fn joining_seeks_before_starting_the_engine() {
    let server = MockServer::start(vec![track("a")]);
    let (mut app, adapter) = guest(&server);
    receive(&mut app, &state("a", 42.0, true), Instant::now());
    Net::drain(&mut app);
    let calls = adapter.calls();
    let seek = calls.iter().position(|c| c.starts_with("seek ")).unwrap();
    let play = calls.iter().position(|c| c == "play").unwrap();
    assert!(seek < play);
}

#[test]
fn joins_paused_follows_seek_and_honors_a_local_pause_until_catch_up() {
    let server = MockServer::start(vec![track("a"), track("b")]);
    let (mut app, adapter) = guest(&server);
    receive(&mut app, &state("a", 15.0, false), Instant::now());
    Net::drain(&mut app);
    assert!(!adapter.calls().iter().any(|c| c == "play"));
    assert_eq!(app.player.room_position(), 15.0);
    assert_eq!(app.player.current().unwrap().artist.as_deref(), Some("Artist"));
    receive(&mut app, &state("a", 30.0, true), Instant::now());
    assert_eq!(app.player.room_position(), 30.0);
    assert!(app.player.playing);
    receive(&mut app, &state("a", 53.75, false), Instant::now());
    assert_eq!(app.player.room_position(), 53.75);
    assert!(!app.player.playing);
    assert!(!observe_guest(&mut app));
    receive(&mut app, &state("a", 54.0, true), Instant::now());
    app.player.pause();
    assert!(observe_guest(&mut app));
    receive(&mut app, &state("a", 70.0, true), Instant::now() - Duration::from_secs(2));
    assert!(!app.player.playing);
    assert!(app.rooms.session.as_ref().unwrap().paused_locally);
    resync(&mut app);
    assert!(app.player.playing);
    assert!((app.player.room_position() - 72.0).abs() < 0.25);
    receive(&mut app, &state("b", 4.0, true), Instant::now());
    Net::drain(&mut app);
    assert_eq!(server.requests().len(), 2);
    assert_eq!(app.player.current().unwrap().id, "b");
    assert!((app.player.room_position() - 4.0).abs() < 0.25);
    receive(&mut app, r#"{"type":"ended"}"#, Instant::now());
    assert!(app.rooms.session.is_none());
    assert!(!app.player.playing);
    assert_eq!(app.rooms.error, Some("The host ended the room."));
}

#[test]
fn a_new_song_retires_stale_reads_and_inaccessible_songs_can_be_retried() {
    let server = MockServer::start(vec![track("a"), Res::new(404), track("b")]);
    let (mut app, _) = guest(&server);
    receive(&mut app, &state("a", 1.0, true), Instant::now());
    receive(&mut app, &state("b", 2.0, true), Instant::now());
    Net::drain(&mut app);
    assert!(!app.player.has_track());
    assert_eq!(app.rooms.error, Some(UNAVAILABLE));
    resync(&mut app);
    Net::drain(&mut app);
    assert_eq!(app.player.current().unwrap().id, "b");
    assert!(app.rooms.error.is_none());
    let now = Instant::now();
    disconnected(&mut app, now);
    assert!(!app.player.playing);
    let room = app.rooms.session.as_ref().unwrap();
    assert_eq!(room.retry, Some(now + Duration::from_millis(500)));
    assert_eq!(room.hello(), json!({"type":"join","code":"MUSIC234"}));
    receive(&mut app, &state("b", 77.0, true), now);
    leave(&mut app);
    Net::drain(&mut app);
    assert!(!app.player.playing);
}

#[test]
fn host_tracks_seeks_and_heartbeat_without_exposing_personal_uploads() {
    let mut player = Player::default();
    let mut song = TrackListItem { id: "a".into(), ..Default::default() };
    player.play_list(vec![song.clone()], 0);
    player.pause();
    let now = Instant::now();
    let mut room = Session::new(Role::Host, String::new(), now);
    assert_eq!(room.publish(&player, now), now + HEARTBEAT);
    player.seek(25.5);
    assert_eq!(room.publish(&player, now), now + SEEK_INTERVAL);
    room.publish(&player, now + SEEK_INTERVAL);
    assert_eq!(room.published.as_ref().unwrap().position, 25.5);
    song.owned = Some(true);
    player.play_list(vec![song], 0);
    room.publish(&player, now + HEARTBEAT);
    let hidden = room.published.unwrap();
    assert!(hidden.track_id.is_empty() && !hidden.playing && hidden.position == 0.0);
}

#[test]
fn native_socket_sends_session_cookie_and_drains_leave_before_close() {
    use std::io::{BufRead, BufReader, Write};
    use std::net::TcpListener;
    use tungstenite::handshake::server::{Request, Response};

    let server = TcpListener::bind("127.0.0.1:0").unwrap();
    let client = Client::new(&format!("http://{}", server.local_addr().unwrap()), None);
    let peer = std::thread::spawn(move || {
        let (mut http, _) = server.accept().unwrap();
        http.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
        for line in BufReader::new(&http).lines() {
            if line.unwrap().is_empty() {
                break;
            }
        }
        http.write_all(
            b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nSet-Cookie: session=test; Path=/; HttpOnly\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}",
        )
        .unwrap();
        drop(http);
        let (tcp, _) = server.accept().unwrap();
        tcp.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
        // The handshake callback's HTTP error response is fixed by tungstenite.
        #[expect(clippy::result_large_err)]
        let mut ws = tungstenite::accept_hdr(tcp, |req: &Request, response: Response| {
            assert_eq!(req.uri().path(), "/api/rooms/ws");
            assert_eq!(req.headers()["cookie"], "session=test");
            Ok(response)
        })
        .unwrap();
        assert_eq!(ws.read().unwrap().into_text().unwrap(), r#"{"type":"create"}"#);
        ws.send(tungstenite::Message::text(state("a", 3.0, true))).unwrap();
        assert_eq!(ws.read().unwrap().into_text().unwrap(), r#"{"type":"leave"}"#);
    });
    client.get::<Value>("/api/auth/me").unwrap();
    let connection = Connection::start(&client, LateWaker::default()).unwrap();
    let event = || connection.events.recv_timeout(Duration::from_secs(5)).unwrap();
    assert!(matches!(event(), SocketEvent::Open));
    connection.send(json!({"type":"create"}));
    assert!(matches!(event(), SocketEvent::Message(ref data) if data == &state("a", 3.0, true)));
    connection.send(json!({"type":"leave"}));
    drop(connection);
    peer.join().unwrap();
}
