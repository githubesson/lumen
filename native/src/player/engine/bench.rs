//! Exercise the engine and real network readers without a sound card.
use super::hls::HlsStream;
use super::source::{Http, HttpSource};
use super::VoiceState;
use super::test_server::{Server, wav};
use std::io::{Read, Seek, SeekFrom};
use std::sync::Arc;
use std::time::Instant;

/// When ALSA can't open a device, play briefly on the fallback clock.
/// Measure the output thread alone during the first second after Pause.
#[cfg(all(target_os = "linux", feature = "alsa"))]
#[test]
#[ignore = "tools/bench.py --alsa supplies an isolated ALSA config"]
fn perf_idle_output() {
    use super::{Engine, EngineEvent, MixerCmd};
    use std::{fs, time::Duration};
    let config = std::env::var_os("ALSA_CONFIG_PATH").expect("use tools/bench.py --alsa");
    assert_eq!(fs::read_to_string(config).unwrap(), "# Lumen test without an output device\n");
    let mut engine = Engine::start(crate::net::LateWaker::default(), None);
    for (cmd, event) in [
        (MixerCmd::Play { seq: 1 }, EngineEvent::Played { seq: 1 }),
        (MixerCmd::Pause { seq: 2 }, EngineEvent::Paused { seq: 2 }),
    ] {
        engine.send_mixer(cmd);
        let start = Instant::now();
        while engine.mixer_events.pop().ok() != Some(event.clone()) {
            assert!(start.elapsed() < Duration::from_secs(3));
            std::thread::sleep(Duration::from_millis(1));
        }
    }
    let task = fs::read_dir("/proc/self/task").unwrap().flatten().map(|e| e.path())
        .find(|p| fs::read_to_string(p.join("comm")).is_ok_and(|s| s.trim() == "lumen-output")).unwrap();
    let sample = || {
        let status = fs::read_to_string(task.join("status")).unwrap();
        let switches = status.lines().find_map(|s| s.strip_prefix("voluntary_ctxt_switches:")).unwrap().trim().parse::<u64>().unwrap();
        let cpu = fs::read_to_string(task.join("schedstat")).unwrap().split_whitespace().next().unwrap().parse::<u64>().unwrap();
        (switches, cpu)
    };
    std::thread::sleep(Duration::from_millis(50));
    let (before, cpu0) = sample();
    std::thread::sleep(Duration::from_secs(1));
    let (after, cpu1) = sample();
    eprintln!("idle_switches={} output_cpu_ns={}", after - before, cpu1 - cpu0);
}

#[test]
#[ignore = "release workload"]
fn perf_hls_seeks() {
    // Listen through 24 s, then replay parts of the ending using the
    // same segment boundaries the decoder asks for when seeking.
    let server = Server::start();
    let mut list = String::from("#EXTM3U\n#EXT-X-MAP:URI=\"init\"\n");
    server.route("/init", b"init".to_vec(), "video/mp4", false);
    const SIZE: usize = 256 << 10;
    for i in 0..6 {
        let path = format!("/seg{i}");
        server.route(&path, vec![i; SIZE], "video/mp4", false);
        list.push_str(&format!("#EXTINF:4,\n{path}\n"));
    }
    let stream = HlsStream::open(Http::new(None), &server.url("/playlist"), &list, Arc::default()).unwrap();
    let mut buf = vec![0; SIZE];
    let start = Instant::now();
    for seconds in [0., 18., 13., 20., 15., 19.] {
        let first = stream.playlist.segment_at(seconds).0;
        let mut reader = stream.reader(first);
        reader.read_exact(&mut buf[..4]).unwrap();
        assert_eq!(&buf[..4], b"init");
        for i in first..6 {
            reader.read_exact(&mut buf).unwrap();
            assert!(buf.iter().all(|&b| b == i as u8));
        }
        assert_eq!(reader.read(&mut buf).unwrap(), 0);
    }
    let requests = server.log.lock().unwrap().len();
    eprintln!("work_ns={} response_bytes={} requests={requests}", start.elapsed().as_nanos(), (requests - 1) * SIZE + 4);
}

#[test]
#[ignore = "release workload"]
fn perf_file_seeks() {
    // The local stream handler honors Range. Include forward reads, short
    // backwards scrubs and a far jump, with byte-for-byte checks.
    let server = Server::start();
    let file = wav(48_000, 48_000 * 12, |i| ((i % 997) as f32 / 997.0, 0.0));
    server.route("/track", file.clone(), "audio/wav", true);
    let url = server.url("/track");
    let http = Http::new(None);
    let start = Instant::now();
    let voice = Arc::<VoiceState>::default();
    let response = http.get(&url, &voice.cancelled).unwrap();
    let mut source = HttpSource::from_response(http, &url, response, voice);
    let mut buf = vec![0; 128 << 10];
    for start_kib in [0, 128, 256, 150, 164, 135, 192, 256, 1800, 1928, 1820, 1860] {
        let pos = start_kib * 1024;
        source.seek(SeekFrom::Start(pos as u64)).unwrap();
        source.read_exact(&mut buf).unwrap();
        assert_eq!(&buf, &file[pos..pos + buf.len()]);
    }
    eprintln!("work_ns={} requests={}", start.elapsed().as_nanos(), server.log.lock().unwrap().len());
}

fn stereo(frames: usize) -> Vec<f32> {
    (0..frames).flat_map(|i| {
        let phase = i as f32 * std::f32::consts::TAU / frames as f32;
        [0.27 * (phase * 11.).sin(), 0.4 * (phase * 64.).cos()]
    }).collect()
}

fn fingerprint(samples: &[f32]) -> u64 {
    samples.iter().fold(0_u64, |v, x| v.wrapping_mul(31).wrapping_add(x.to_bits() as u64))
}

#[test]
#[ignore = "release workload"]
fn perf_resample() {
    // Sixty seconds at CD rate in FLAC-sized packets to a 48 kHz sink.
    let mut pipe = super::resample::Pipeline::new(44_100, 2, super::OutFormat::default());
    let data = stereo(4096);
    let mut samples = 0;
    let start = Instant::now();
    for at in (0..44_100 * 60).step_by(4096) {
        let n = 4096.min(44_100 * 60 - at);
        samples += std::hint::black_box(pipe.process(&data[..n * 2])).len();
    }
    let tail = pipe.flush();
    let elapsed = start.elapsed();
    assert_eq!(samples + tail.len(), 48_000 * 60 * 2);
    assert!(tail.iter().all(|v| v.is_finite()));
    eprintln!("work_ns={} tail_hash={}", elapsed.as_nanos(), fingerprint(tail));
}

#[test]
#[ignore = "release workload"]
fn perf_equalizer() {
    // The real Vocal preset, in the same 10 ms chunks as the test sink.
    use super::equalizer::{Equalizer, PRESETS, Settings, Tuning};
    let mut eq = Equalizer::new(48_000, 2);
    eq.configure(Tuning::new(Settings { enabled: true, bands: PRESETS[2].1, ..Default::default() }));
    let data = stereo(480);
    let mut buf = data.clone();
    let start = Instant::now();
    for _ in 0..2000 {
        buf.copy_from_slice(&data);
        eq.process(std::hint::black_box(&mut buf));
    }
    let elapsed = start.elapsed();
    assert!(buf.iter().all(|v| v.is_finite()));
    eprintln!("work_ns={} output_hash={}", elapsed.as_nanos(), fingerprint(&buf));
}
