//! A large original track, generated and verified a block at a time so
//! neither the fixture nor the integrity check masks the client's peak RSS.
use std::io::{BufRead, BufReader, Read, Write};
use std::net::TcpListener;
use std::time::Instant;

#[test]
#[ignore = "release workload for tools/bench.py"]
fn perf_download() {
    const BLOCK: usize = 64 * 1024;
    const SIZE: usize = 128 * 1024 * 1024;
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let client = crate::api::Client::new(&format!("http://{}", listener.local_addr().unwrap()), None);
    let server = std::thread::spawn(move || {
        let (mut socket, _) = listener.accept().unwrap();
        let mut request = BufReader::new(&socket).lines().map(Result::unwrap);
        assert!(request.next().unwrap().starts_with("GET /api/tracks/id/stream?download=1 "));
        assert!(request.any(|line| line.is_empty()));
        write!(socket, "HTTP/1.1 200 OK\r\nContent-Type: audio/flac\r\nContent-Length: {SIZE}\r\nConnection: close\r\n\r\n").unwrap();
        for n in 0..SIZE / BLOCK {
            socket.write_all(&[n as u8; BLOCK]).unwrap();
        }
    });
    let target = crate::api::testing::temp_path("download.flac");
    let path = crate::api::media::download_stream_path("id");
    let start = Instant::now();
    super::download_to_path(&client, &path, &target).unwrap();
    let elapsed = start.elapsed();
    server.join().unwrap();
    let mut file = std::fs::File::open(&target).unwrap();
    assert_eq!(file.metadata().unwrap().len(), SIZE as u64);
    let mut block = [0; BLOCK];
    for n in 0..SIZE / BLOCK {
        file.read_exact(&mut block).unwrap();
        assert!(block.iter().all(|b| *b == n as u8));
    }
    drop(file);
    std::fs::remove_file(target).unwrap();
    println!("work_ns={} response_bytes={SIZE} disk_bytes={SIZE}", elapsed.as_nanos());
}
