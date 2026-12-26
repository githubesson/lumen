//! The engine end to end: streams served over local HTTP (with and without
//! range support, and HLS as the server rewrites and encrypts it), decoded,
//! mixed and rendered by hand at 48 kHz stereo.
//!
//! Lossless WAV fixtures are written here; the other formats come from
//! ffmpeg (`LUMEN_FFMPEG`, `~/tools/ffmpeg/bin/ffmpeg`, the static build in
//! `/tmp/ffmpeg`, or `ffmpeg` on the path). Without one those tests say so
//! and pass.

use std::path::PathBuf;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use super::test_server::{Route, Server, wav};
use super::*;
use crate::player::adapter::{AdapterEvent, AudioAdapter};

fn ffmpeg() -> Option<PathBuf> {
    let home = std::env::var("HOME").unwrap_or_default();
    let candidates = [
        std::env::var("LUMEN_FFMPEG").ok().map(PathBuf::from),
        Some(PathBuf::from(format!("{home}/tools/ffmpeg/bin/ffmpeg"))),
        Some(PathBuf::from("/tmp/ffmpeg/ffmpeg-7.0.2-amd64-static/ffmpeg")),
    ];
    if let Some(p) = candidates.into_iter().flatten().find(|p| p.exists()) {
        return Some(p);
    }
    std::process::Command::new("ffmpeg").arg("-version").output().ok().filter(|o| o.status.success()).map(|_| PathBuf::from("ffmpeg"))
}

fn fixtures_dir() -> PathBuf {
    let dir = PathBuf::from(concat!(env!("CARGO_MANIFEST_DIR"), "/target/player-fixtures"));
    std::fs::create_dir_all(&dir).unwrap();
    dir
}

/// 4 s of a 440 Hz tone swelling from silence (amplitude t/4; the right
/// channel inverted), encoded by ffmpeg with `args`. A tone, not a ramp:
/// Opus filters out what's close to DC.
fn encoded(name: &str, rate: u32, args: &[&str]) -> Option<Vec<u8>> {
    let path = fixtures_dir().join(name);
    if !path.exists() {
        let Some(ffmpeg) = ffmpeg() else {
            eprintln!("no ffmpeg: skipping {name}");
            return None;
        };
        let src = format!("aevalsrc=exprs='t/4*sin(2*PI*440*t)|-t/4*sin(2*PI*440*t)':s={rate}:d=4");
        let status = std::process::Command::new(ffmpeg)
            .args(["-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", &src])
            .args(args)
            .arg(&path)
            .status()
            .unwrap();
        assert!(status.success(), "ffmpeg failed for {name}");
    }
    Some(std::fs::read(path).unwrap())
}

// ---- the rig ----

const FORMAT: OutFormat = OutFormat { rate: 48_000, channels: 2 };

struct Rig {
    a: EngineAdapter,
    server: Server,
    /// Left channel of everything rendered.
    played: Vec<f32>,
    events: Vec<AdapterEvent>,
}

impl EngineAdapter {
    fn render(&self, out: &mut [f32]) {
        self.engine.render(out);
    }

    /// Wait (up to 2 s) until the mix has `frames` frames to play.
    fn settle(&self, frames: usize) {
        let deadline = Instant::now() + Duration::from_secs(2);
        while !self.engine.mixer.lock().unwrap().has_buffered(frames) && Instant::now() < deadline {
            std::thread::sleep(Duration::from_millis(1));
        }
    }
}

fn rig() -> Rig {
    let server = Server::start();
    let a = EngineAdapter::new(Engine::manual(FORMAT), Arc::new(Mutex::new(None)));
    let mut rig = Rig { a, server, played: Vec::new(), events: Vec::new() };
    rig.a.set_volume(1.0);
    rig.a.set_muted(false);
    rig
}

impl Rig {
    fn pump(&mut self) {
        while let Some(e) = self.a.next_event() {
            self.events.push(e);
        }
    }

    /// Render `seconds` in 10 ms buffers, giving the decoders a moment between them.
    fn render(&mut self, seconds: f64) {
        let mut buf = vec![0.0; 480 * 2];
        for _ in 0..(seconds * 100.0).round() as usize {
            self.a.settle(480);
            self.a.render(&mut buf);
            self.played.extend(buf.chunks(2).map(|f| f[0]));
            self.pump();
            std::thread::sleep(Duration::from_micros(300));
        }
    }

    /// Wait (without rendering) until `cond`.
    fn wait(&mut self, what: &str, cond: impl Fn(&Rig) -> bool) {
        let deadline = Instant::now() + Duration::from_secs(10);
        while !cond(self) {
            assert!(Instant::now() < deadline, "timed out waiting for {what}; events {:?}", self.events);
            // Commands reach the mixer when it renders: render nothing.
            self.a.render(&mut []);
            self.pump();
            std::thread::sleep(Duration::from_millis(2));
        }
    }

    fn ready(&self) -> bool {
        self.a.active.as_ref().is_some_and(|v| v.state.ready.load(Ordering::Acquire))
    }

    fn has(&self, e: AdapterEvent) -> bool {
        self.events.contains(&e)
    }

    /// Load `url`, start it, and wait for its metadata and audio.
    fn start(&mut self, url: &str) {
        self.a.load(url);
        self.a.play();
        self.wait("audio", |r| r.ready() && r.has(AdapterEvent::LoadedMetadata));
        // Let it buffer ahead.
        std::thread::sleep(Duration::from_millis(50));
    }

    fn seek(&mut self, seconds: f64) {
        self.events.clear();
        self.a.seek(seconds);
        self.wait("the seek", |r| r.has(AdapterEvent::Seeked));
        std::thread::sleep(Duration::from_millis(50));
        self.played.clear();
    }

    /// Mean of the rendered left channel over `range` (in frames).
    fn mean(&self, range: std::ops::Range<usize>) -> f32 {
        let s = &self.played[range];
        s.iter().sum::<f32>() / s.len() as f32
    }

    /// The tone's amplitude over `range` (RMS × √2).
    fn amplitude(&self, range: std::ops::Range<usize>) -> f32 {
        let s = &self.played[range];
        (s.iter().map(|x| x * x).sum::<f32>() / s.len() as f32).sqrt() * std::f32::consts::SQRT_2
    }
}

// ---- tests ----

#[test]
fn a_wav_plays_through_to_its_end() {
    let mut r = rig();
    let ramp = wav(48_000, 48_000, |i| (i as f32 / 48_000.0, 0.0));
    r.server.route("/api/tracks/a/stream", ramp, "audio/wav", true);
    r.start(&r.server.url("/api/tracks/a/stream"));
    assert!((r.a.duration() - 1.0).abs() < 1e-6, "{}", r.a.duration());
    r.render(0.5);
    assert!((r.a.current_time() - 0.5).abs() < 0.011, "{}", r.a.current_time());
    // Lossless and at the output's rate: every sample is the source's.
    for (i, s) in r.played.iter().enumerate().take(24_000) {
        assert!((s - i as f32 / 48_000.0).abs() < 1e-4, "frame {i}: {s}");
    }
    r.render(0.7);
    assert_eq!(r.events.iter().filter(|e| **e == AdapterEvent::Ended).count(), 1, "{:?}", r.events);
    assert!((r.a.current_time() - 1.0).abs() < 1e-6);
}

#[test]
fn a_song_carries_on_where_it_was_after_an_outage() {
    let mut r = rig();
    let frames = 48_000 * 3;
    let ramp = wav(48_000, frames, |i| ((i + 1) as f32 / frames as f32 * 0.9, 0.0));
    r.server.route("/api/tracks/a/stream", ramp, "audio/wav", true);
    // One second arrives, then nobody answers for three.
    r.server.cut(192_000, Duration::from_secs(3));
    r.start(&r.server.url("/api/tracks/a/stream"));
    r.render(3.5);
    assert!(!r.has(AdapterEvent::Error), "{:?}", r.events);
    assert_eq!(r.events.iter().filter(|e| **e == AdapterEvent::Ended).count(), 1, "{:?}", r.events);
    // Silence while there was nothing to play, but no part missing or repeated.
    let heard: Vec<f32> = r.played.iter().copied().filter(|s| *s != 0.0).collect();
    assert!(heard.len().abs_diff(frames) < 10, "{} of {frames} frames", heard.len());
    for (i, s) in heard.iter().enumerate() {
        assert!((s - (i + 1) as f32 / frames as f32 * 0.9).abs() < 1e-3, "frame {i}: {s}");
    }
}

#[test]
fn the_prepared_track_follows_without_a_gap() {
    let mut r = rig();
    r.server.route("/a", wav(48_000, 24_000, |_| (0.25, 0.0)), "audio/wav", true);
    r.server.route("/b", wav(48_000, 48_000, |_| (-0.5, 0.0)), "audio/wav", true);
    let (a, b) = (r.server.url("/a"), r.server.url("/b"));
    r.start(&a);
    r.a.prepare_next(&b);
    r.wait("the next track", |r| r.a.prepared.as_ref().is_some_and(|p| p.voice.state.ready.load(Ordering::Acquire)));
    std::thread::sleep(Duration::from_millis(50));
    r.render(0.8);
    let first_b = r.played.iter().position(|s| *s == -0.5).unwrap();
    assert_eq!(first_b, 24_000, "the hand-off is sample-exact");
    assert!(r.played[..24_000].iter().all(|s| *s == 0.25));
    assert!(r.played[24_000..].iter().all(|s| *s == -0.5), "no silence at the join");
    assert!(r.has(AdapterEvent::Ended));
    // The core then activates what the engine already plays.
    assert!(r.a.activate_prepared(&b));
    assert!((r.a.current_time() - 0.3).abs() < 0.011, "{}", r.a.current_time());
    assert!((r.a.duration() - 1.0).abs() < 1e-6);
}

fn prepared_silence() -> (Rig, String) {
    let mut r = rig();
    *r.a.client.lock().unwrap() = Some(Client::new(&r.server.base, None));
    r.server.route("/a", wav(48_000, 4_800, |_| (0.0, 0.0)), "audio/wav", true);
    r.server.route("/b", wav(48_000, 48_000, |_| (0.0, 0.0)), "audio/wav", true);
    r.start(&r.server.url("/a"));
    let b = r.server.url("/b");
    r.a.prepare_next(&b);
    r.wait("prepared audio", |r| r.a.prepared_ready(&b));
    r.pump();
    r.events.clear();
    (r, b)
}

#[test]
fn queue_click_loads_the_buffered_voice_with_metadata_and_play() {
    let (mut r, b) = prepared_silence();
    r.a.set_volume(0.35);
    assert!(r.a.load_prepared(&b));
    assert_eq!(r.a.current_time(), 0.0);
    assert!(r.a.play());
    r.render(0.01);
    assert_eq!(r.events, [AdapterEvent::LoadedMetadata, AdapterEvent::Play]);
    assert_eq!((r.a.current_time(), r.a.duration()), (0.01, 1.0));
    assert_eq!(r.a.engine.levels.gain(), 0.35);
    assert_eq!(r.server.log.lock().unwrap().len(), 2);
    r.seek(0.5);
    r.render(0.01);
    assert!((r.a.current_time() - 0.51).abs() < 1e-6);
}

#[test]
fn queue_click_cannot_reuse_a_failed_or_stale_session_voice() {
    let (mut r, b) = prepared_silence();
    r.a.client.lock().unwrap().as_ref().unwrap().advance_auth_generation();
    assert!(!r.a.load_prepared(&b));
    let bad = r.server.url("/missing");
    r.a.prepare_next(&bad);
    r.wait("failed preparation", |r| r.a.prepared_error.is_some());
    assert!(!r.a.load_prepared(&bad));
    assert!(!r.has(AdapterEvent::Error));
    r.server.route("/missing", wav(48_000, 48_000, |_| (0.0, 0.0)), "audio/wav", true);
    r.start(&bad);
    assert_eq!(r.server.log.lock().unwrap().iter().filter(|(path, _)| path == "/missing").count(), 2);
}

#[test]
fn queue_click_during_a_crossfade_falls_back_to_an_ordinary_load() {
    let (mut r, b) = prepared_silence();
    assert!(r.a.crossfade_to_prepared(&b, 0.5));
    let a = r.server.url("/a");
    r.a.prepare_next(&a);
    r.wait("next audio during fade", |r| r.a.prepared_ready(&a));
    assert!(!r.a.load_prepared(&a));
    r.a.load(&a);
    assert!(r.a.outgoing.is_none() && r.a.prepared.is_none());
}

#[test]
fn queue_click_after_gapless_audio_started_must_reload_even_before_ended_arrives() {
    let (mut r, b) = prepared_silence();
    r.a.render(&mut [0.0; (4_800 + 480) * 2]);
    assert!(r.a.auto.is_none());
    assert!(!r.a.load_prepared(&b));
    r.pump();
    assert!(r.has(AdapterEvent::Ended));
    assert!(r.a.activate_prepared(&b));
    assert_eq!(r.a.current_time(), 0.01);
}

#[test]
fn smooth_mix_crossfades_with_equal_power() {
    let mut r = rig();
    r.server.route("/a", wav(48_000, 48_000 * 3, |_| (0.5, 0.0)), "audio/wav", true);
    r.server.route("/b", wav(48_000, 48_000 * 3, |_| (0.5, 0.0)), "audio/wav", true);
    let (a, b) = (r.server.url("/a"), r.server.url("/b"));
    r.start(&a);
    r.render(0.2);
    r.a.prepare_next(&b);
    r.wait("the next track", |r| r.a.prepared_ready(&b));
    std::thread::sleep(Duration::from_millis(50));
    r.played.clear();
    assert!(r.a.crossfade_to_prepared(&b, 1.0));
    r.render(1.5);
    let peak = r.played.iter().cloned().fold(0.0f32, f32::max);
    assert!((peak - 0.5 * std::f32::consts::SQRT_2).abs() < 0.01, "{peak}");
    assert!((r.mean(60_000..72_000) - 0.5).abs() < 1e-3, "only the new track after the fade");
    assert!((r.a.current_time() - 1.5).abs() < 0.02, "the clock is the new track's: {}", r.a.current_time());
}

#[test]
fn seeking_lands_on_the_target() {
    let mut r = rig();
    let frames = 48_000 * 4;
    r.server.route("/a", wav(48_000, frames, |i| (i as f32 / frames as f32, 0.0)), "audio/wav", true);
    r.start(&r.server.url("/a"));
    r.render(0.1);
    r.seek(3.0);
    assert_eq!(r.a.current_time(), 3.0);
    r.render(0.1);
    assert!((r.played[0] - 0.75).abs() < 1e-3, "{}", r.played[0]);
    assert!((r.a.current_time() - 3.1).abs() < 0.011);
    // And back.
    r.seek(0.5);
    r.render(0.05);
    assert!((r.played[0] - 0.125).abs() < 1e-3, "{}", r.played[0]);
}

#[test]
fn a_server_without_ranges_still_seeks() {
    let mut r = rig();
    let frames = 48_000 * 2;
    r.server.route("/a", wav(48_000, frames, |i| (i as f32 / frames as f32, 0.0)), "audio/wav", false);
    r.start(&r.server.url("/a"));
    r.seek(1.5);
    r.render(0.05);
    assert!((r.played[0] - 0.75).abs() < 1e-3, "{}", r.played[0]);
    r.seek(0.25);
    r.render(0.05);
    assert!((r.played[0] - 0.125).abs() < 1e-3, "{}", r.played[0]);
}

#[test]
fn a_missing_file_is_an_error_with_the_servers_reason() {
    let mut r = rig();
    let route = Route { status: 410, body: b"file missing on disk".to_vec(), ty: "text/plain".into(), ranges: false, headers: vec![] };
    r.server.routes.lock().unwrap().insert("/gone".into(), route);
    r.a.load(&r.server.url("/gone"));
    r.a.play();
    r.wait("the error", |r| r.has(AdapterEvent::Error));
    assert_eq!(r.a.error_detail().as_deref(), Some("Stream: HTTP 410: file missing on disk"));
    // A file that isn't audio.
    r.server.route("/junk", b"definitely not audio".repeat(100), "application/octet-stream", true);
    r.events.clear();
    r.a.load(&r.server.url("/junk"));
    r.wait("the error", |r| r.has(AdapterEvent::Error));
    assert!(r.a.error_detail().unwrap().starts_with("Decoder"), "{:?}", r.a.error_detail());
}

#[test]
fn media_requests_carry_the_session() {
    let mut r = rig();
    let mut login = Route { status: 200, body: b"{}".to_vec(), ty: "application/json".into(), ranges: false, headers: vec![] };
    login.headers.push(("Set-Cookie".into(), "lumen_session=s3cret; Path=/; HttpOnly".into()));
    r.server.routes.lock().unwrap().insert("/api/auth/login".into(), login);
    r.server.route("/api/tracks/a/stream", wav(48_000, 4800, |_| (0.1, 0.1)), "audio/wav", true);
    let client = Client::new(&r.server.base, None);
    client.post_void("/api/auth/login", None).unwrap();
    *r.a.client.lock().unwrap() = Some(client);
    r.start(&r.server.url("/api/tracks/a/stream"));
    let log = r.server.log.lock().unwrap().clone();
    let stream = log.iter().find(|(p, _)| p == "/api/tracks/a/stream").unwrap();
    assert_eq!(stream.1.as_deref(), Some("lumen_session=s3cret"));
}

/// Every library format: decoded, the right length, the right audio, seekable.
#[test]
fn library_formats_decode_and_seek() {
    let cases: [(&str, u32, &[&str], f32); 6] = [
        ("swell.flac", 44_100, &["-c:a", "flac"], 0.005),
        ("swell.mp3", 44_100, &["-c:a", "libmp3lame", "-b:a", "256k"], 0.02),
        ("swell-aac.m4a", 44_100, &["-c:a", "aac", "-b:a", "256k"], 0.02),
        ("swell-alac.m4a", 44_100, &["-c:a", "alac"], 0.005),
        ("swell.ogg", 44_100, &["-c:a", "libvorbis", "-q:a", "8"], 0.02),
        ("swell.opus", 48_000, &["-c:a", "libopus", "-b:a", "192k"], 0.02),
    ];
    for (name, rate, args, tolerance) in cases {
        let Some(bytes) = encoded(name, rate, args) else { return };
        let mut r = rig();
        let ty = match name.rsplit('.').next().unwrap() {
            "flac" => "audio/flac",
            "mp3" => "audio/mpeg",
            "m4a" => "audio/mp4",
            "opus" => "audio/ogg",
            _ => "audio/ogg",
        };
        r.server.route("/s", bytes, ty, true);
        r.start(&r.server.url("/s"));
        assert!((r.a.duration() - 4.0).abs() < 0.08, "{name}: duration {}", r.a.duration());
        r.render(1.0);
        // The tone's amplitude at 0.5 s is 0.125 (some codecs start a few ms late).
        let at = r.amplitude(23_000..25_000);
        assert!((at - 0.125).abs() < tolerance, "{name}: {at} at 0.5 s");
        r.seek(3.0);
        r.render(0.2);
        let at = r.amplitude(2_000..4_000);
        assert!((at - 3.0625 / 4.0).abs() < tolerance, "{name}: {at} after seeking to 3 s");
        assert!((r.a.current_time() - 3.2).abs() < 0.03, "{name}: clock {}", r.a.current_time());
    }
}

/// A TIDAL stream: a playlist of AES-encrypted fMP4/FLAC segments behind
/// server paths, as the backend rewrites it.
#[test]
fn hls_streams_play_and_seek() {
    use aes::cipher::{BlockEncryptMut, KeyIvInit, block_padding::Pkcs7};
    let Some(ffmpeg) = ffmpeg() else {
        eprintln!("no ffmpeg: skipping the HLS test");
        return;
    };
    let dir = fixtures_dir().join("hls");
    if !dir.join("list.m3u8").exists() {
        std::fs::create_dir_all(&dir).unwrap();
        let status = std::process::Command::new(ffmpeg)
            .current_dir(&dir)
            .args(["-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "aevalsrc=exprs='t/4|-t/4':s=44100:d=4"])
            .args(["-c:a", "flac", "-f", "hls", "-hls_time", "1", "-hls_segment_type", "fmp4", "-hls_playlist_type", "vod"])
            .args(["-hls_fmp4_init_filename", "init.mp4", "-hls_segment_filename", "seg%d.m4s", "list.m3u8"])
            .status()
            .unwrap();
        assert!(status.success());
    }
    let mut r = rig();
    let key = [9u8; 16];
    let encrypt = |data: &[u8], sequence: u64| {
        let mut iv = [0u8; 16];
        iv[8..].copy_from_slice(&sequence.to_be_bytes());
        cbc::Encryptor::<aes::Aes128>::new(&key.into(), &iv.into()).encrypt_padded_vec_mut::<Pkcs7>(data)
    };
    let hls = |name: &str| format!("/api/tracks/tidal%3A7/hls?u={name}");
    let mut playlist = String::new();
    let mut segment = 0u64;
    for line in std::fs::read_to_string(dir.join("list.m3u8")).unwrap().lines() {
        if line.starts_with("#EXT-X-MAP") {
            playlist.push_str(&format!("#EXT-X-KEY:METHOD=AES-128,URI=\"{}\"\n", hls("key")));
            playlist.push_str(&format!("#EXT-X-MAP:URI=\"{}\"\n", hls("init")));
            let init = std::fs::read(dir.join("init.mp4")).unwrap();
            r.server.route(&hls("init"), encrypt(&init, 0), "video/mp4", false);
        } else if line.ends_with(".m4s") {
            let body = std::fs::read(dir.join(line)).unwrap();
            r.server.route(&hls(&format!("s{segment}")), encrypt(&body, segment), "video/mp4", false);
            playlist.push_str(&hls(&format!("s{segment}")));
            playlist.push('\n');
            segment += 1;
        } else {
            playlist.push_str(line);
            playlist.push('\n');
        }
    }
    r.server.route(&hls("key"), key.to_vec(), "application/octet-stream", false);
    r.server.route("/api/tracks/tidal%3A7/stream", playlist.into_bytes(), "application/vnd.apple.mpegurl", false);
    r.start(&r.server.url("/api/tracks/tidal%3A7/stream"));
    assert!((r.a.duration() - 4.02).abs() < 0.05, "the playlist's length: {}", r.a.duration());
    r.render(1.5);
    // Across the first segment boundary, resampled from 44.1 kHz.
    for t in [0.5f64, 1.0, 1.25] {
        let i = (t * 48_000.0) as usize;
        assert!((r.played[i] - t as f32 / 4.0).abs() < 0.01, "{} at {t} s", r.played[i]);
    }
    r.seek(2.5);
    assert_eq!(r.a.current_time(), 2.5);
    r.render(0.6);
    assert!((r.mean(0..480) - 2.505 / 4.0).abs() < 0.01, "{}", r.mean(0..480));
    assert!((r.played[24_000] - 3.0 / 4.0).abs() < 0.01, "{}", r.played[24_000]);
    r.render(1.2);
    assert!(r.has(AdapterEvent::Ended), "{:?}", r.events);
}

#[test]
fn a_long_fade_keeps_the_outgoing_track_playing() {
    let mut r = rig();
    // Longer than a voice's buffer, so the outgoing decoder must keep going.
    r.server.route("/a", wav(48_000, 48_000 * 12, |_| (0.5, 0.0)), "audio/wav", true);
    r.server.route("/b", wav(48_000, 48_000 * 12, |_| (0.5, 0.0)), "audio/wav", true);
    let (a, b) = (r.server.url("/a"), r.server.url("/b"));
    r.start(&a);
    r.a.prepare_next(&b);
    r.wait("the next track", |r| r.a.prepared_ready(&b));
    std::thread::sleep(Duration::from_millis(50));
    r.played.clear();
    assert!(r.a.crossfade_to_prepared(&b, 6.0));
    r.render(6.2);
    let low = r.played[..48_000 * 6 - 480].iter().cloned().fold(f32::MAX, f32::min);
    assert!(low >= 0.495, "the old track dropped out mid-fade: {low}");
}

#[test]
fn a_failed_next_track_isnt_handed_off() {
    let mut r = rig();
    r.server.route("/a", wav(48_000, 9_600, |_| (0.25, 0.0)), "audio/wav", true);
    r.server.route("/bad", b"not audio at all".repeat(64), "application/octet-stream", true);
    let (a, bad) = (r.server.url("/a"), r.server.url("/bad"));
    r.start(&a);
    r.a.prepare_next(&bad);
    r.wait("the next track to fail", |r| r.a.prepared.as_ref().is_some_and(|p| p.voice.state.failed.load(Ordering::Relaxed)));
    r.render(0.4);
    assert!(r.has(AdapterEvent::Ended));
    assert!(r.a.auto.is_none(), "the engine stayed on the ended track");
    assert!(!r.a.activate_prepared(&bad), "the core loads it again instead, and hears why it fails");
    assert!(!r.has(AdapterEvent::Error), "a prepared track's failure isn't the current track's");
}

#[test]
fn equalizer_shapes_decoded_audio_and_survives_seek_and_next() {
    let mut r = rig();
    let signal = || wav(48_000, 48_000 * 3, |i| {
        let v = 0.1 * (std::f32::consts::TAU * 1000.0 * i as f32 / 48_000.0).sin();
        (v, 0.0)
    });
    r.server.route("/eq-a", signal(), "audio/wav", true);
    r.server.route("/eq-b", signal(), "audio/wav", true);
    let mut settings = equalizer::Settings { enabled: true, ..Default::default() };
    settings.bands[5] = -12.0;
    r.a.set_equalizer(settings);
    r.start(&r.server.url("/eq-a"));
    r.render(0.4);
    assert!((r.amplitude(4800..19200) - 0.02512).abs() < 0.001);
    r.a.pause(); r.played.clear(); r.render(0.1);
    assert!(r.played.iter().all(|v| *v == 0.0));
    r.a.play(); r.seek(1.0); r.render(0.3);
    assert!((r.amplitude(4800..14400) - 0.02512).abs() < 0.001);
    r.a.set_equalizer(equalizer::Settings::default()); r.played.clear(); r.render(0.3);
    assert!((r.amplitude(4800..14400) - 0.1).abs() < 0.001);
    r.a.set_equalizer(settings);
    r.start(&r.server.url("/eq-b")); r.played.clear(); r.render(0.3);
    assert!((r.amplitude(4800..14400) - 0.02512).abs() < 0.001);
}

#[test]
fn parked_decoder_survives_retired_feed_before_seek_and_wakes_on_pull_and_cancel() {
    let mut r = rig();
    let frames = 48_000 * 6;
    // 6 s exceeds the 4 s ring buffer so the decoder fills it and parks.
    r.server.route("/long", wav(48_000, frames, |i| (i as f32 / frames as f32, 0.0)), "audio/wav", true);
    let url = r.server.url("/long");
    r.a.load(&url);
    r.wait("decoder to park on full ring", |r| {
        r.a.active.as_ref().is_some_and(|v| v.state.decoder_waiting.load(Ordering::Acquire))
    });

    // Simulate the race where MixerCmd::Seeking retires the old feed and wakes
    // the decoder before DecoderCmd::Seek reaches it: the decoder must stay
    // alive, not silently exit on `tx.is_abandoned()`.
    let (id, ctl, state) = {
        let active = r.a.active.as_ref().unwrap();
        (active.state.id, active.ctl.clone(), active.state.clone())
    };
    r.a.seek_epoch += 1;
    let epoch = r.a.seek_epoch;
    r.a.send(MixerCmd::Seeking { id, epoch });
    r.a.render(&mut []);
    // Wait for the porter to drop the retired feed, then explicitly wake the
    // decoder with `tx.is_abandoned() == true` and no command queued yet.
    std::thread::sleep(Duration::from_millis(25));
    state.wake_decoder();
    std::thread::sleep(Duration::from_millis(25));
    ctl.send(DecoderCmd::Seek { seconds: 5.0, epoch }).unwrap();
    state.wake_decoder();
    r.wait("seek after early feed retirement", |r| r.has(AdapterEvent::Seeked));
    r.a.play();
    r.render(0.1);
    assert!((r.played[0] - 5.0 / 6.0).abs() < 1e-3, "expected audio near 5.0s, got {}", r.played[0]);

    // Low-water pull wakeup: seek back to 0, let the decoder park on a full
    // ring again, then play past the 4 s ring all the way to Ended.
    r.a.pause();
    r.seek(0.0);
    r.wait("decoder to park again", |r| {
        r.a.active.as_ref().is_some_and(|v| v.state.decoder_waiting.load(Ordering::Acquire))
    });
    r.a.play();
    r.render(6.2);
    assert!(r.has(AdapterEvent::Ended), "low-water pulls must wake a parked decoder to EOF");

    // Cancel wakeup: load again, wait for park, and drop via load("").
    r.a.pause();
    r.a.load(&url);
    r.wait("decoder to park before cancel", |r| {
        r.a.active.as_ref().is_some_and(|v| v.state.decoder_waiting.load(Ordering::Acquire))
    });
    let cancelled_ctl = r.a.active.as_ref().unwrap().ctl.clone();
    r.a.load("");
    let deadline = Instant::now() + Duration::from_secs(2);
    while cancelled_ctl.send(DecoderCmd::Seek { seconds: 0.0, epoch: 99 }).is_ok() {
        assert!(Instant::now() < deadline, "parked decoder did not wake and exit after cancel");
        std::thread::sleep(Duration::from_millis(2));
    }
}

#[test]
fn idle_output_parks_and_never_loses_a_mixer_wakeup() {
    let mut engine = Engine::start(LateWaker::default(), None);
    let wait_sleeping = |engine: &Engine, want: bool| {
        let deadline = Instant::now() + Duration::from_secs(2);
        while engine.output.sleeping.load(Ordering::SeqCst) != want {
            assert!(Instant::now() < deadline, "timed out waiting for output sleeping={want}");
            std::thread::sleep(Duration::from_millis(2));
        }
    };
    let wait_event = |engine: &mut Engine, want: EngineEvent| {
        let deadline = Instant::now() + Duration::from_secs(2);
        loop {
            while let Ok(ev) = engine.mixer_events.pop() {
                if ev == want {
                    return;
                }
            }
            assert!(Instant::now() < deadline, "timed out waiting for {want:?}");
            std::thread::sleep(Duration::from_millis(2));
        }
    };

    // Works on hardware builds too, without opening the test host's device.
    for seq in 1..=8 {
        wait_sleeping(&engine, true);
        engine.send_mixer(MixerCmd::Pause { seq });
        wait_event(&mut engine, EngineEvent::Paused { seq });
    }
    wait_sleeping(&engine, true);
    assert_eq!(engine.output.changes.load(Ordering::Relaxed), 0);
    #[cfg(not(any(windows, target_os = "macos", feature = "alsa")))]
    {
        engine.send_mixer(MixerCmd::Play { seq: 9 });
        wait_event(&mut engine, EngineEvent::Played { seq: 9 });
        wait_sleeping(&engine, false);
        engine.send_mixer(MixerCmd::Pause { seq: 10 });
        wait_event(&mut engine, EngineEvent::Paused { seq: 10 });
        wait_sleeping(&engine, true);
    }
}

#[test]
#[ignore = "release workload"]
fn perf_audio_start_and_mix() {
    // Actual HTTP, WAV probe, decoder, resampler, mixer and output buffers.
    // Drive the test sink directly to avoid hardware and rig pacing sleeps.
    let mut r = rig();
    let frames = 44_100 * 8;
    r.server.route("/song", wav(44_100, frames, |i| (i as f32 / frames as f32, 0.0)), "audio/wav", true);
    let url = r.server.url("/song");
    let start = Instant::now();
    r.a.load(&url);
    r.a.play();
    let mut buf = [0.0; 960];
    for i in 0..700 {
        r.a.render(&mut []);
        r.pump();
        r.a.settle(480);
        r.a.render(&mut buf);
        if i == 0 { eprintln!("first_buffer_ns={}", start.elapsed().as_nanos()); }
        let expected = (i as f32 + 0.5) / 800.0;
        assert!((buf[480] - expected).abs() < 0.003, "buffer {i}: {} vs {expected}", buf[480]);
    }
    eprintln!("work_ns={} requests={}", start.elapsed().as_nanos(), r.server.log.lock().unwrap().len());
}
