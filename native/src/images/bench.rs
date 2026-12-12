//! A playlist scroll followed by the same albums in Library (64px URLs).
use super::*;
use crate::api::testing::{MockServer, Res, temp_path};
use std::sync::atomic::AtomicUsize;
use std::time::Instant;

#[test]
#[ignore = "release workload"]
fn perf_cover_scroll() {
    // Create both responses outside the timer. The server serves at most
    // 1024 px by default and a 64 px thumbnail for the Library rows.
    let src = image::open("../landing/src/assets/covers/love-tattoos.webp").unwrap();
    let jpeg = |size| {
        let mut bytes = vec![];
        let scaled = src.resize_exact(size, size, image::imageops::FilterType::CatmullRom);
        image::codecs::jpeg::JpegEncoder::new_with_quality(&mut bytes, 82).encode_image(&scaled).unwrap();
        bytes
    };
    let (full, thumb) = (jpeg(1024), jpeg(64));
    let bytes = Arc::new(AtomicUsize::new(0));
    let sent = bytes.clone();
    let server = MockServer::with_handler(move |r| {
        let body = if r.path.ends_with("?size=64") { &thumb } else { &full };
        sent.fetch_add(body.len(), Ordering::Relaxed);
        Res::new(200).header("Content-Type", "image/jpeg").header("Cache-Control", "private, max-age=86400").bytes(body.clone())
    });
    let dir = temp_path("bench-covers");
    let _ = std::fs::remove_dir_all(&dir);
    let mut images = Images::new(LateWaker::default());
    images.disk = Some(disk::Cache::new(dir.clone(), DISK_BUDGET));
    images.set_client(Some(server.client()));
    images.set_sync(true);
    let start = Instant::now();
    for size in [None, Some(64)] {
        for i in 0..32 {
            let path = crate::api::media::album_cover_path(&i.to_string(), size, None);
            let Cover::Ready(pic) = images.get_lazy(&path, images.sized(32.0, 32.0)) else { panic!("missing cover") };
            assert_eq!(pic.size(), Some([32, 32]));
        }
    }
    let elapsed = start.elapsed();
    let repaint = Instant::now();
    for _ in 0..120 {
        for i in 0..32 {
            let path = crate::api::media::album_cover_path(&i.to_string(), None, None);
            assert!(matches!(images.get_lazy(&path, images.sized(32., 32.)), Cover::Ready(_)));
        }
    }
    eprintln!("repaint_ns={}", repaint.elapsed().as_nanos());
    let disk: u64 = std::fs::read_dir(&dir).unwrap().map(|f| f.unwrap().metadata().unwrap().len()).sum();
    eprintln!("work_ns={} response_bytes={} disk_bytes={} requests={}", elapsed.as_nanos(), bytes.load(Ordering::Relaxed), disk, server.requests().len());
    std::fs::remove_dir_all(dir).unwrap();
}
