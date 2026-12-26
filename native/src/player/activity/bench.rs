//! Repeated activity updates: while playing, dragging volume or seeking.
//! A local channel is the socket writer. Count exactly what it receives.
use super::*;
use crate::player::Queue;

#[test]
#[ignore = "release workload"]
fn perf_activity_updates() {
    let mut s = Session::new("me".into(), LateWaker::default());
    s.server = Some("http://localhost".into());
    let queue: Queue = (0..1000).map(|i| TrackListItem {
        artist: Some(format!("Artist {}", i % 20)),
        album_title: Some(format!("Album {}", i / 12)),
        album_id: Some(format!("a{}", i / 12)),
        ..crate::player::core::track(&format!("t{i}"))
    }).collect::<Vec<_>>().into();
    let mut p = Published {
        track: queue.get(500), playing: true, volume: 0.6, muted: false, time: (12.0, 200.0),
        queue: &queue, queue_rev: 1, index: 500, shuffle: false, repeat: Repeat::Off,
    };
    let start = Instant::now();
    for i in 0..250 {
        p.time.0 = (i % 200) as f64;
        s.publish(&p);
        assert!(matches!(s.rest.pop(), Some(Rest::Upsert(_))));
    }
    eprintln!("fallback_ns={}", start.elapsed().as_nanos());
    let (out, rx) = socket::outgoing();
    s.socket = Some(SocketHandle { out, stop: Arc::default(), poller: None });
    s.connected = true;
    let start = Instant::now();
    let mut bytes = 0;
    for i in 0..250 {
        p.time.0 = (i % 200) as f64;
        s.publish(&p);
        let Out::Send(text) = rx.try_recv().unwrap() else { panic!("no socket update") };
        bytes += text.len();
        if i == 0 || i == 249 {
            let v: Value = serde_json::from_str(&text).unwrap();
            if i == 0 {
                assert_eq!(v["queue"]["tracks"][24]["id"], "t500");
            }
            assert_eq!(v["activity"]["position_sec"], i % 200);
        }
    }
    eprintln!("connected_ns={} socket_bytes={bytes}", start.elapsed().as_nanos());
    assert!(s.rest.is_empty());
}

#[test]
#[ignore = "release workload"]
fn perf_remote_polls() {
    // A selected remote device with the full 50-track queue window.
    let mut app = crate::app::App::for_tests(None);
    let tracks: Vec<_> = (0..50).map(|i| TrackListItem {
        artist: Some(format!("Artist {i}")),
        album_title: Some(format!("Album {}", i / 12)),
        ..crate::player::core::track(&format!("t{i}"))
    }).collect();
    let queue = QueueSnapshot { revision: "r1".into(), tracks, index: 24, offset: 76, total: 250, shuffle: false, repeat: "off".into() };
    let phone = PlaybackDevice {
        device_id: "phone".into(), device_name: "Phone".into(), online: true, control_enabled: true,
        capabilities: vec!["playback".into()], connected_at: String::new(), activity: None, queue: Some(queue),
    };
    app.player.scene_set_session(true, vec![phone]);
    app.player.select_target(Some("phone"));
    let start = Instant::now();
    for _ in 0..10_000 {
        std::hint::black_box(&mut app.player).poll_remote();
        std::hint::black_box(app.player.target_device());
    }
    eprintln!("work_ns={}", start.elapsed().as_nanos());
    assert_eq!(app.player.target_device().unwrap().queue.as_ref().unwrap().tracks.len(), 50);
}
