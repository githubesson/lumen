//! `core/tests/api.test.ts`: when a 401 signs the user out, stale
//! sessions, and request deadlines, against the scripted server.

use std::sync::{Arc, Mutex};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::Duration;

use super::testing::{MockServer, Res};
use super::*;

/// A client whose sign-out handler counts calls.
fn watched(server: &MockServer) -> (Client, Arc<AtomicUsize>) {
    let c = server.client();
    let calls = Arc::new(AtomicUsize::new(0));
    let n = calls.clone();
    c.on_unauthorized(move || {
        n.fetch_add(1, Ordering::SeqCst);
    });
    (c, calls)
}

#[test]
fn lets_the_auth_refresh_own_me_401s() {
    let server = MockServer::start(vec![Res::new(401).body("unauthorized")]);
    let (c, calls) = watched(&server);
    assert_eq!(auth::me(&c).unwrap_err().status, 401);
    assert_eq!(calls.load(Ordering::SeqCst), 0);
    assert!(!c.take_unauthorized());
    assert_eq!(server.requests()[0].path, "/api/auth/me");
}

#[test]
fn reports_401s_from_other_endpoints() {
    let server = MockServer::start(vec![Res::new(401).body("unauthorized")]);
    let (c, calls) = watched(&server);
    assert_eq!(admin::list_invites(&c).unwrap_err().status, 401);
    assert_eq!(calls.load(Ordering::SeqCst), 1);
    assert!(c.take_unauthorized());
    assert!(!c.take_unauthorized());
}

#[test]
fn a_wrong_current_password_keeps_the_session() {
    let server = MockServer::start(vec![Res::new(401).body("invalid credentials\n")]);
    let (c, calls) = watched(&server);
    let err = auth::reset_password(&c, "wrong", "new-password").unwrap_err();
    assert_eq!((err.status, err.message.as_str()), (401, "invalid credentials"));
    assert_eq!(calls.load(Ordering::SeqCst), 0);
}

#[test]
fn a_password_change_without_a_session_signs_out() {
    let server = MockServer::start(vec![Res::new(401).body("unauthorized\n")]);
    let (c, calls) = watched(&server);
    assert_eq!(auth::reset_password(&c, "current", "new-password").unwrap_err().status, 401);
    assert_eq!(calls.load(Ordering::SeqCst), 1);
}

#[test]
fn a_stale_401_never_ends_a_newer_session() {
    let server = MockServer::start(vec![Res::new(401).body("unauthorized").delay(Duration::from_millis(300))]);
    let (c, calls) = watched(&server);
    let c2 = c.clone();
    let pending = std::thread::spawn(move || admin::list_invites(&c2));
    std::thread::sleep(Duration::from_millis(100));
    c.advance_auth_generation();
    assert_eq!(pending.join().unwrap().unwrap_err().status, 401);
    assert_eq!(calls.load(Ordering::SeqCst), 0);
}

#[test]
fn login_and_logout_handle_their_own_401s() {
    let server = MockServer::start(vec![Res::new(401).body("unauthorized")]);
    let (c, calls) = watched(&server);
    assert_eq!(auth::login(&c, "user", "wrong").unwrap_err().status, 401);
    assert_eq!(auth::logout(&c).unwrap_err().status, 401);
    assert_eq!(calls.load(Ordering::SeqCst), 0);
    let body = server.requests()[0].json();
    assert_eq!(body, serde_json::json!({ "username": "user", "password": "wrong" }));
}

#[test]
fn a_deadline_aborts_a_stalled_request() {
    let server = MockServer::start(vec![Res::json("[]").delay(Duration::from_millis(1500))]);
    let c = server.client();
    let err = c.get_with::<Vec<u32>>("/api/admin/library/roots", &Behavior::timeout(Duration::from_millis(200))).unwrap_err();
    assert_eq!(err.kind, ErrorKind::Timeout);
    assert!(!err.is_api_error());
    assert_eq!(error_message(&err, "fallback"), "fallback");
}

#[test]
fn routes_keep_their_deadlines() {
    assert_eq!(Behavior::default().timeout, Some(Duration::from_secs(30)));
    assert!(admin::MUSIC_ROOT_USAGE_TIMEOUT > Duration::from_secs(5 * 60));
    assert_eq!(stats::REPLAY_IMAGE_TIMEOUT, Duration::from_secs(60));
    assert_eq!(tidal::TIDAL_TRACK_TIMEOUT, Duration::from_secs(10));
}

#[test]
fn sends_the_sort_with_every_page_and_reads_the_total() {
    let server = MockServer::start(vec![Res::json("[]").header("X-Total-Count", "101")]);
    let params = PageParams { limit: Some(100), offset: Some(100), sort: Some(ListSort::Title), ..Default::default() };
    let (items, total) = library::list_tracks(&server.client(), &params).unwrap();
    assert!(items.is_empty());
    assert_eq!(total, 101);
    assert_eq!(server.requests()[0].path, "/api/tracks?limit=100&offset=100&sort=title");
}

#[test]
fn null_lists_read_as_empty() {
    let server = MockServer::start(vec![Res::json("null")]);
    assert!(admin::list_users(&server.client()).unwrap().is_empty());
}

#[test]
fn json_bodies_carry_their_headers() {
    let server = MockServer::start(vec![Res::new(204)]);
    playlists::add_playlist_tracks(&server.client(), "p 1", &["a".into(), "b".into()]).unwrap();
    let req = &server.requests()[0];
    assert_eq!((req.method.as_str(), req.path.as_str()), ("POST", "/api/playlists/p%201/tracks"));
    assert_eq!(req.header("content-type").as_deref(), Some("application/json"));
    assert_eq!(req.header("accept").as_deref(), Some("application/json"));
    assert_eq!(req.json(), serde_json::json!({ "track_ids": ["a", "b"] }));
}

/// Answers one request per connection, keeps the connection, and closes it
/// when the next request comes in on it. Returns what was asked, by connection.
fn closes_kept_connections() -> (String, Arc<Mutex<Vec<(usize, String)>>>) {
    use std::io::{BufRead, BufReader, Read, Write};
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let base = format!("http://{}", listener.local_addr().unwrap());
    let asked = Arc::new(Mutex::new(Vec::new()));
    let log = asked.clone();
    std::thread::spawn(move || {
        for (n, mut socket) in listener.incoming().flatten().enumerate() {
            let log = log.clone();
            std::thread::spawn(move || {
                let mut reader = BufReader::new(socket.try_clone().unwrap());
                for first in [true, false] {
                    let mut request = String::new();
                    if reader.read_line(&mut request).unwrap_or(0) == 0 { return; }
                    let request = request.split_whitespace().take(2).collect::<Vec<_>>().join(" ");
                    let (mut line, mut len) = (String::new(), 0);
                    while reader.read_line(&mut line).unwrap_or(0) > 2 {
                        if let Some(n) = line.to_ascii_lowercase().strip_prefix("content-length:") {
                            len = n.trim().parse().unwrap();
                        }
                        line.clear();
                    }
                    reader.read_exact(&mut vec![0; len]).unwrap();
                    log.lock().unwrap().push((n, request));
                    if first {
                        socket.write_all(b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n[]").unwrap();
                    }
                }
            });
        }
    });
    (base, asked)
}

#[test]
fn a_read_on_a_connection_the_server_closes_is_sent_once_more() {
    let (base, asked) = closes_kept_connections();
    let c = Client::new(&base, None);
    // Three kept connections, all of which the server closes when used again.
    std::thread::scope(|s| {
        for _ in 0..3 { s.spawn(|| c.get::<Vec<u32>>("/api/first").unwrap()); }
    });
    asked.lock().unwrap().clear();
    assert!(c.get::<Vec<u32>>("/api/again").unwrap().is_empty());
    let sent = asked.lock().unwrap().clone();
    assert_eq!(sent.len(), 2, "{sent:?}");
    assert_ne!(sent[0].0, sent[1].0, "the second try needs a new connection");
}

#[test]
fn a_request_that_changes_something_is_never_sent_twice() {
    for (method, path) in [
        ("POST", "/api/playlists"),
        ("DELETE", "/api/playlists/p"),
        ("GET", "/api/discovery/radio?seed=a&page=0"),
        ("GET", "/api/admin/tidal/auth/flow"),
    ] {
        let (base, asked) = closes_kept_connections();
        let c = Client::new(&base, None);
        c.get::<Vec<u32>>("/api/first").unwrap();
        assert_eq!(c.send(method, path, Body::None).map(drop).unwrap_err().kind, ErrorKind::Network, "{method} {path}");
        assert_eq!(asked.lock().unwrap().len(), 2, "{method} {path}");
    }
}

#[test]
fn connections_outlast_a_pause_between_clicks() {
    let agent: ureq::Agent = crate::net::agent_config().build().into();
    assert_eq!(agent.config().max_idle_age(), Duration::from_secs(55));
}
