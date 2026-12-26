//! TIDAL streams: the server answers `/api/tracks/tidal:…/stream` with an
//! HLS playlist (rewritten so every URI goes back through the server),
//! whose fMP4 segments carry FLAC or AAC, possibly AES-128 encrypted. What
//! hls.js did in the web app: pick the best variant, then hand the decoder
//! the init section and the segments in order, fetched ahead on a thread
//! and decrypted. Seeking starts again at the segment holding the target.

use std::collections::HashMap;
use std::io::{self, Read, Seek, SeekFrom};
use std::sync::{Arc, Mutex};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{Receiver, sync_channel};

use symphonia::core::io::MediaSource;

use super::VoiceState;
use super::source::{FIRST_PAUSE, Http, HttpError, Retry};

mod cache;
use cache::{Cache, Chunk};

/// `#EXT-X-KEY`.
#[derive(Clone, Debug, PartialEq)]
pub struct Key {
    pub method: String,
    pub uri: String,
    pub iv: Option<[u8; 16]>,
}

#[derive(Clone, Debug, PartialEq)]
pub struct Segment {
    pub uri: String,
    pub duration: f64,
    /// Index into the playlist's keys; None when unencrypted.
    pub key: Option<usize>,
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct MediaPlaylist {
    /// `#EXT-X-MAP`: the fMP4 initialization section and its key.
    pub init: Option<(String, Option<usize>)>,
    pub segments: Vec<Segment>,
    pub keys: Vec<Key>,
    pub media_sequence: u64,
}

impl MediaPlaylist {
    pub fn duration(&self) -> f64 {
        self.segments.iter().map(|s| s.duration).sum()
    }

    /// The segment holding `seconds`, and when it starts.
    pub fn segment_at(&self, seconds: f64) -> (usize, f64) {
        let mut start = 0.0;
        for (i, s) in self.segments.iter().enumerate() {
            if seconds < start + s.duration || i + 1 == self.segments.len() {
                return (i, start);
            }
            start += s.duration;
        }
        (0, 0.0)
    }
}

#[derive(Clone, Debug, PartialEq)]
pub enum Playlist {
    /// Variants and their bandwidths.
    Master(Vec<(String, u64)>),
    Media(MediaPlaylist),
}

const MAX_SEGMENTS: usize = 30_000;

/// Parse a playlist, as the backend's `parseHLSPlaylist` does.
pub fn parse(body: &str) -> Result<Playlist, String> {
    let mut media = MediaPlaylist::default();
    let mut variants = Vec::new();
    let mut pending_variant: Option<u64> = None;
    let mut key: Option<usize> = None;
    let mut duration = 0.0;
    let mut is_master = false;
    for raw in body.lines() {
        let line = raw.trim();
        if line.is_empty() {
            continue;
        }
        if let Some(tag) = line.strip_prefix('#') {
            if let Some(v) = tag.strip_prefix("EXT-X-MEDIA-SEQUENCE:") {
                media.media_sequence = v.trim().parse().map_err(|_| "HLS media sequence is not a number")?;
            } else if tag.starts_with("EXT-X-STREAM-INF:") {
                is_master = true;
                pending_variant = Some(attributes(line).get("BANDWIDTH").and_then(|b| b.parse().ok()).unwrap_or(0));
            } else if tag.starts_with("EXT-X-KEY:") {
                let attrs = attributes(line);
                let method = attrs.get("METHOD").map(|m| m.trim().to_string()).ok_or("HLS key without a METHOD")?;
                if method.eq_ignore_ascii_case("NONE") {
                    key = None;
                } else {
                    let uri = attrs.get("URI").map(|u| u.trim().to_string()).filter(|u| !u.is_empty()).ok_or("HLS key without a URI")?;
                    let iv = match attrs.get("IV") {
                        Some(v) => Some(parse_iv(v.trim())?),
                        None => None,
                    };
                    media.keys.push(Key { method, uri, iv });
                    key = Some(media.keys.len() - 1);
                }
            } else if tag.starts_with("EXT-X-MAP:") {
                if let Some(uri) = attributes(line).get("URI").filter(|u| !u.is_empty()) {
                    media.init = Some((uri.trim().to_string(), key));
                }
            } else if let Some(v) = tag.strip_prefix("EXTINF:") {
                duration = v.split(',').next().and_then(|d| d.trim().parse().ok()).unwrap_or(0.0);
            }
            continue;
        }
        if let Some(bandwidth) = pending_variant.take() {
            variants.push((line.to_string(), bandwidth));
            continue;
        }
        if media.segments.len() == MAX_SEGMENTS {
            return Err(format!("HLS playlist has more than {MAX_SEGMENTS} segments"));
        }
        media.segments.push(Segment { uri: line.to_string(), duration, key });
        duration = 0.0;
    }
    if is_master { Ok(Playlist::Master(variants)) } else { Ok(Playlist::Media(media)) }
}

fn parse_iv(v: &str) -> Result<[u8; 16], String> {
    let hex = v.strip_prefix("0x").or_else(|| v.strip_prefix("0X")).ok_or("HLS key IV is not hex")?;
    if hex.len() != 32 {
        return Err("HLS key IV is not 128 bits".into());
    }
    let mut iv = [0u8; 16];
    for (i, b) in iv.iter_mut().enumerate() {
        *b = u8::from_str_radix(&hex[i * 2..i * 2 + 2], 16).map_err(|_| "HLS key IV is not hex")?;
    }
    Ok(iv)
}

/// A tag's attribute list: quoted values keep their commas and lose their
/// quotes; the first of a repeated name wins.
fn attributes(line: &str) -> HashMap<String, String> {
    let mut attrs = HashMap::new();
    let Some((_, mut rest)) = line.split_once(':') else { return attrs };
    while !rest.is_empty() {
        let Some((name, after)) = rest.split_once('=') else { break };
        let (value, next) = if let Some(quoted) = after.strip_prefix('"') {
            let (value, tail) = quoted.split_once('"').unwrap_or((quoted, ""));
            (value, tail.split_once(',').map_or("", |(_, t)| t))
        } else {
            after.split_once(',').unwrap_or((after, ""))
        };
        attrs.entry(name.trim().to_string()).or_insert_with(|| value.to_string());
        rest = next;
    }
    attrs
}

/// Resolve a playlist URI against the playlist's URL.
pub fn resolve(base: &str, uri: &str) -> String {
    if uri.starts_with("http://") || uri.starts_with("https://") {
        return uri.to_string();
    }
    let scheme_end = base.find("://").map_or(0, |i| i + 3);
    let origin_end = base[scheme_end..].find('/').map_or(base.len(), |i| scheme_end + i);
    if uri.starts_with("//") {
        return format!("{}{}", &base[..scheme_end.saturating_sub(2)], uri);
    }
    if uri.starts_with('/') {
        return format!("{}{}", &base[..origin_end], uri);
    }
    let path = base.split(['?', '#']).next().unwrap_or(base);
    let dir_end = path.rfind('/').filter(|&i| i >= origin_end).map_or(path.len(), |i| i + 1);
    let dir = &path[..dir_end];
    if dir.ends_with('/') { format!("{dir}{uri}") } else { format!("{dir}/{uri}") }
}

/// AES-128-CBC with the HLS default IV (the media sequence number) when
/// the key gives none, and PKCS7 padding removed when it's valid.
#[cfg(test)]
pub fn decrypt(data: &[u8], key: &[u8; 16], iv: Option<[u8; 16]>, sequence: u64) -> Result<Vec<u8>, String> {
    decrypt_in_place(data.to_vec(), key, iv, sequence)
}

/// In-place AES-128-CBC decryption on an owned segment buffer (zero extra copy).
pub fn decrypt_in_place(mut data: Vec<u8>, key: &[u8; 16], iv: Option<[u8; 16]>, sequence: u64) -> Result<Vec<u8>, String> {
    use aes::cipher::{BlockDecryptMut, KeyIvInit, block_padding::NoPadding};
    if !data.len().is_multiple_of(16) {
        return Err(format!("encrypted segment of {} bytes isn't whole blocks", data.len()));
    }
    let iv = iv.unwrap_or_else(|| {
        let mut iv = [0u8; 16];
        iv[8..].copy_from_slice(&sequence.to_be_bytes());
        iv
    });
    let len = cbc::Decryptor::<aes::Aes128>::new(key.into(), &iv.into())
        .decrypt_padded_mut::<NoPadding>(&mut data)
        .map_err(|e| format!("AES: {e}"))?
        .len();
    data.truncate(len);
    if let Some(&pad) = data.last() {
        let pad = pad as usize;
        if (1..=16).contains(&pad) && pad <= data.len() && data[data.len() - pad..].iter().all(|&b| b as usize == pad) {
            data.truncate(data.len() - pad);
        }
    }
    Ok(data)
}

// The init section and audio may need the same key. Serialize requests
// for that URI while allowing a seek to fetch a different key immediately.
type KeySlot = Arc<Mutex<Option<[u8; 16]>>>;

/// A TIDAL stream: its media playlist, its URL, and the keys fetched so far.
#[derive(Clone)]
pub struct HlsStream {
    pub url: String,
    pub playlist: Arc<MediaPlaylist>,
    http: Http,
    voice: Arc<VoiceState>,
    keys: Arc<Mutex<HashMap<String, KeySlot>>>,
    chunks: Arc<Cache>,
}

impl HlsStream {
    /// From the playlist at `url` (already fetched as `body`): descend into
    /// the best variant of a master playlist.
    pub fn open(http: Http, url: &str, body: &str, voice: Arc<VoiceState>) -> Result<HlsStream, String> {
        let mut url = url.to_string();
        let mut parsed = parse(body)?;
        if let Playlist::Master(variants) = &parsed {
            let best = variants.iter().max_by_key(|v| v.1).ok_or("HLS master playlist has no variants")?;
            url = resolve(&url, &best.0);
            let body = http.get(&url, &voice.cancelled)
                .and_then(|r| Http::read_bytes(r, 4 << 20, &voice.cancelled))
                .map_err(|e| format!("HLS playlist: {e}"))?;
            parsed = parse(&String::from_utf8_lossy(&body))?;
        }
        let Playlist::Media(playlist) = parsed else { return Err("HLS variant is itself a master playlist".into()) };
        if playlist.segments.is_empty() {
            return Err("HLS playlist has no segments".into());
        }
        for key in &playlist.keys {
            if !key.method.eq_ignore_ascii_case("AES-128") {
                return Err(format!("HLS key method {} isn't supported", key.method));
            }
        }
        Ok(HlsStream { url, playlist: Arc::new(playlist), http, voice, keys: Default::default(), chunks: Default::default() })
    }

    fn key(&self, index: usize) -> Result<[u8; 16], HttpError> {
        let key = &self.playlist.keys[index];
        let uri = resolve(&self.url, &key.uri);
        let slot = {
            let mut keys = self.keys.lock().unwrap();
            keys.get(&uri).cloned().unwrap_or_else(|| keys.entry(uri.clone()).or_default().clone())
        };
        let mut cached = slot.lock().unwrap();
        if let Some(k) = *cached {
            return Ok(k);
        }
        let bytes = self.get(&uri, 64, None)?;
        let k: [u8; 16] = bytes.as_slice().try_into().map_err(|_| HttpError { status: 0, message: format!("HLS key has {} bytes", bytes.len()) })?;
        *cached = Some(k);
        Ok(k)
    }

    /// GET a part of the stream, through an outage if there is one.
    fn get(&self, url: &str, limit: u64, segment: Option<(usize, &AtomicBool)>) -> Result<Vec<u8>, HttpError> {
        let mut retry = Retry::default();
        let cancel = &self.voice.cancelled;
        loop {
            let response = match self.http.request(url, None, cancel, &mut retry) {
                Ok(response) => response,
                // A refused part (an expired address, say) won't load again.
                Err(e) if (400..500).contains(&e.status) || !retry.again(e.status, cancel) => return Err(e),
                Err(_) => continue,
            };
            match Http::read_bytes(response, limit, cancel) {
                Ok(body) => return Ok(body),
                Err(e) => {
                    // A seek moves the playhead before the new reader is
                    // probed and the old one dropped. Exclude both stale
                    // downloads and prefetch beyond the next retry.
                    let due = segment.is_some_and(|(i, dropped)| {
                        let now = self.voice.position();
                        !dropped.load(Ordering::Relaxed)
                            && i >= self.playlist.segment_at(now).0
                            && i <= self.playlist.segment_at(now + FIRST_PAUSE.as_secs_f64()).0
                    });
                    if !retry.interrupted(&self.voice, due) { return Err(e); }
                }
            }
        }
    }

    /// One segment (or the init section, `None`), fetched and decrypted.
    fn fetch(&self, index: Option<usize>, dropped: &AtomicBool) -> Result<Chunk, String> {
        self.chunks.fetch(index, || self.download(index, dropped))
    }

    fn download(&self, index: Option<usize>, dropped: &AtomicBool) -> Result<Vec<u8>, String> {
        let (uri, key, sequence) = match index {
            None => {
                let (uri, key) = self.playlist.init.clone().ok_or("no init section")?;
                (uri, key, 0)
            }
            Some(i) => {
                let s = &self.playlist.segments[i];
                (s.uri.clone(), s.key, self.playlist.media_sequence + i as u64)
            }
        };
        let url = resolve(&self.url, &uri);
        let what = if index.is_none() { "HLS init section".to_string() } else { format!("HLS segment {}", index.unwrap_or(0) + 1) };
        let body = self.get(&url, 64 << 20, index.map(|i| (i, dropped))).map_err(|e| format!("{what}: {e}"))?;
        match key {
            None => Ok(body),
            Some(k) => {
                let iv = self.playlist.keys[k].iv;
                let key = self.key(k).map_err(|e| format!("HLS key: {e}"))?;
                decrypt_in_place(body, &key, iv, sequence).map_err(|e| format!("{what}: {e}"))
            }
        }
    }

    /// A reader over the init section and the segments from `first` on,
    /// fetched ahead on a thread.
    pub fn reader(&self, first: usize) -> HlsReader {
        // About 20 s ahead (TIDAL cuts segments of ~4 s), as hls.js buffers.
        const AHEAD: usize = 4;
        let (tx, rx) = sync_channel(AHEAD);
        let reader = HlsReader { rx: std::sync::Mutex::new(rx), chunk: Arc::default(), at: 0, pos: 0, done: false, dropped: Arc::default() };
        if self.voice.cancelled.load(Ordering::Relaxed) { return reader; }

        // Send the already buffered prefix directly. A seek near the end
        // often needs neither a fetch nor a worker.
        let mut init = self.playlist.init.is_some();
        let mut next = first;
        for _ in 0..AHEAD {
            if !init && next == self.playlist.segments.len() { return reader; }
            let Some(chunk) = self.chunks.ready((!init).then_some(next)) else { break };
            tx.send(Ok(chunk)).unwrap();
            if init { init = false; } else { next += 1; }
        }
        if !init && next >= self.playlist.segments.len() { return reader; }

        let stream = self.clone();
        let dropped = reader.dropped.clone();
        let _ = std::thread::Builder::new().name("lumen-hls".into()).spawn(move || {
            let stopped = || stream.voice.cancelled.load(Ordering::Relaxed) || dropped.load(Ordering::Relaxed);
            let fetch = |index| stream.fetch(index, &dropped);
            let send = |chunk: Result<Chunk, String>| {
                let success = chunk.is_ok();
                !stopped() && tx.send(chunk).is_ok() && success
            };
            if stopped() { return; }
            // Initialization and the first audio segment are independent HTTP
            // requests. Fetch them together, but deliver init before audio.
            if init && next < stream.playlist.segments.len() {
                let delivered = std::thread::scope(|scope| {
                    let first_audio = scope.spawn(|| fetch(Some(next)));
                    if !send(fetch(None)) { return false; }
                    send(first_audio.join().unwrap_or_else(|_| Err("HLS fetch worker stopped".into())))
                });
                if !delivered { return; }
                next += 1;
            } else if init && !send(fetch(None)) {
                return;
            }
            for i in next..stream.playlist.segments.len() {
                if stopped() || !send(fetch(Some(i))) { return; }
            }
        });
        reader
    }
}

/// The bytes of an HLS stream from a segment on, in order. Seeks only
/// within what's buffered (symphonia reads fMP4 forward).
pub struct HlsReader {
    rx: std::sync::Mutex<Receiver<Result<Chunk, String>>>,
    chunk: Chunk,
    dropped: Arc<AtomicBool>,
    at: usize,
    pos: u64,
    done: bool,
}

impl Drop for HlsReader {
    fn drop(&mut self) {
        self.dropped.store(true, Ordering::Relaxed);
    }
}

impl Read for HlsReader {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        if buf.is_empty() { return Ok(0); }
        while self.at >= self.chunk.len() {
            if self.done {
                return Ok(0);
            }
            let next = self.rx.get_mut().unwrap_or_else(|e| e.into_inner()).recv();
            match next {
                Ok(Ok(chunk)) => {
                    self.chunk = chunk;
                    self.at = 0;
                }
                Ok(Err(e)) => {
                    self.done = true;
                    return Err(io::Error::other(e));
                }
                Err(_) => {
                    self.done = true;
                    return Ok(0);
                }
            }
        }
        let n = buf.len().min(self.chunk.len() - self.at);
        buf[..n].copy_from_slice(&self.chunk[self.at..self.at + n]);
        self.at += n;
        self.pos += n as u64;
        Ok(n)
    }
}

impl Seek for HlsReader {
    fn seek(&mut self, to: SeekFrom) -> io::Result<u64> {
        let target = match to {
            SeekFrom::Start(n) => n as i64,
            SeekFrom::Current(d) => self.pos as i64 + d,
            SeekFrom::End(_) => return Err(io::Error::new(io::ErrorKind::Unsupported, "unknown length")),
        };
        let back = self.pos as i64 - target;
        if back >= 0 && back as usize <= self.at {
            self.at -= back as usize;
            self.pos = target as u64;
            return Ok(self.pos);
        }
        if target > self.pos as i64 {
            let skip = target as u64 - self.pos;
            io::copy(&mut self.take(skip), &mut io::sink())?;
            return Ok(self.pos);
        }
        Err(io::Error::new(io::ErrorKind::Unsupported, "HLS streams read forward"))
    }
}

impl MediaSource for HlsReader {
    fn is_seekable(&self) -> bool {
        false
    }
    fn byte_len(&self) -> Option<u64> {
        None
    }
}

/// Whether to treat `url` (or what it answered) as HLS: `shouldUseHLS`,
/// plus the answer's type, so a library row backed by TIDAL plays too.
pub fn is_hls(url: &str, content_type: &str) -> bool {
    let lower = url.to_ascii_lowercase();
    let ty = content_type.to_ascii_lowercase();
    lower.contains("/api/tracks/tidal%3a") || lower.contains(".m3u8") || ty.contains("mpegurl")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_media_playlists_with_keys_and_a_map() {
        let body = "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MEDIA-SEQUENCE:5\n\
            #EXT-X-KEY:METHOD=AES-128,URI=\"/api/tracks/tidal%3A1/hls?u=k,1\",IV=0x000102030405060708090a0b0c0d0e0f\n\
            #EXT-X-MAP:URI=\"/api/tracks/tidal%3A1/hls?u=init\"\n\
            #EXTINF:4.0,\n/api/tracks/tidal%3A1/hls?u=s1\n#EXT-X-KEY:METHOD=NONE\n#EXTINF:2.5,\n/api/tracks/tidal%3A1/hls?u=s2\n#EXT-X-ENDLIST\n";
        let Playlist::Media(p) = parse(body).unwrap() else { panic!() };
        assert_eq!(p.media_sequence, 5);
        assert_eq!(p.keys.len(), 1);
        assert_eq!(p.keys[0].uri, "/api/tracks/tidal%3A1/hls?u=k,1");
        assert_eq!(p.keys[0].iv.unwrap()[15], 0x0f);
        assert_eq!(p.init, Some(("/api/tracks/tidal%3A1/hls?u=init".into(), Some(0))));
        assert_eq!(p.segments.len(), 2);
        assert_eq!((p.segments[0].key, p.segments[1].key), (Some(0), None));
        assert_eq!(p.duration(), 6.5);
        assert_eq!(p.segment_at(0.0), (0, 0.0));
        assert_eq!(p.segment_at(4.2), (1, 4.0));
        assert_eq!(p.segment_at(99.0), (1, 4.0));
    }

    #[test]
    fn parses_master_playlists() {
        let body = "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=320000,CODECS=\"mp4a.40.2\"\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1411000,CODECS=\"flac\"\nhigh.m3u8\n";
        assert_eq!(parse(body).unwrap(), Playlist::Master(vec![("low.m3u8".into(), 320_000), ("high.m3u8".into(), 1_411_000)]));
        assert!(parse("#EXT-X-KEY:METHOD=AES-128\nseg").is_err());
        assert!(parse("#EXT-X-KEY:METHOD=AES-128,URI=\"k\",IV=0x12\nseg").is_err());
    }

    #[test]
    fn resolves_uris_against_the_playlist() {
        let base = "https://music.example/api/tracks/tidal%3A1/stream?x=1";
        assert_eq!(resolve(base, "/api/tracks/tidal%3A1/hls?u=a"), "https://music.example/api/tracks/tidal%3A1/hls?u=a");
        assert_eq!(resolve(base, "seg1.mp4"), "https://music.example/api/tracks/tidal%3A1/seg1.mp4");
        assert_eq!(resolve(base, "https://cdn/x"), "https://cdn/x");
        assert_eq!(resolve("http://h:1/a/b/list.m3u8", "//cdn/x"), "http://cdn/x");
        assert_eq!(resolve("http://h:1", "x"), "http://h:1/x");
    }

    #[test]
    fn decrypts_aes_128_cbc_with_the_sequence_iv() {
        use aes::cipher::{BlockEncryptMut, KeyIvInit, block_padding::Pkcs7};
        let key = [7u8; 16];
        let plain = b"moof and mdat bytes, thirty-eight long".to_vec();
        let mut iv = [0u8; 16];
        iv[8..].copy_from_slice(&42u64.to_be_bytes());
        let ct = cbc::Encryptor::<aes::Aes128>::new(&key.into(), &iv.into()).encrypt_padded_vec_mut::<Pkcs7>(&plain);
        assert_eq!(decrypt(&ct, &key, None, 42).unwrap(), plain);
        assert_ne!(decrypt(&ct, &key, None, 41).unwrap(), plain);
        assert_eq!(decrypt(&ct, &key, Some(iv), 0).unwrap(), plain);
        assert!(decrypt(&ct[..5], &key, None, 42).is_err());
    }

    #[test]
    fn knows_hls_by_address_or_type() {
        assert!(is_hls("http://h/api/tracks/tidal%3A12/stream", ""));
        assert!(is_hls("http://h/api/tracks/abc/stream", "application/vnd.apple.mpegurl"));
        assert!(!is_hls("http://h/api/tracks/abc/stream", "audio/flac"));
    }
}

#[cfg(test)]
mod startup_tests {
    use super::*;
    use std::io::{BufRead, BufReader, Write};
    use std::sync::atomic::AtomicUsize;
    use std::time::{Duration, Instant};
    use super::super::test_server::Server;

    #[test]
    fn only_a_due_segment_can_use_the_early_attempt() {
        let server = Server::start();
        let voice = Arc::<VoiceState>::default();
        let list = "#EXTM3U\n#EXTINF:4,\na\n#EXTINF:4,\nb\n#EXTINF:4,\nc\n#EXT-X-ENDLIST\n";
        let stream = HlsStream::open(Http::new(None), &server.url("/list.m3u8"), list, voice.clone()).unwrap();

        let dropped = AtomicBool::new(false);
        assert!(stream.fetch(Some(0), &dropped).unwrap_err().contains("404"));
        assert_eq!(server.log.lock().unwrap().len(), 1);
        assert!(!voice.retried_early.load(Ordering::Relaxed));

        // Prefetch may already be fetching the second segment before any
        // decoded samples reach the ring. It can afford the ordinary wait.
        server.route("/b", vec![2; 10], "video/mp4", false);
        server.cut(5, Duration::ZERO);
        assert_eq!(&**stream.fetch(Some(1), &dropped).unwrap(), &[2; 10]);
        assert!(!voice.retried_early.load(Ordering::Relaxed));

        voice.set_position(7.9);
        voice.buffered_until.store(8f64.to_bits(), Ordering::Relaxed);
        server.route("/c", vec![3; 10], "video/mp4", false);
        server.cut(5, Duration::ZERO);
        assert_eq!(&**stream.fetch(Some(2), &dropped).unwrap(), &[3; 10]);
        assert!(voice.retried_early.load(Ordering::Relaxed));
        assert_eq!(server.log.lock().unwrap().len(), 5);
    }

    #[test]
    fn a_seek_reserves_the_early_attempt_for_the_live_reader_at_the_playhead() {
        let server = Server::start();
        let voice = Arc::<VoiceState>::default();
        let list = "#EXTM3U\n#EXTINF:4,\na\n#EXTINF:4,\nb\n#EXTINF:4,\nc\n#EXT-X-ENDLIST\n";
        let stream = HlsStream::open(Http::new(None), &server.url("/list.m3u8"), list, voice.clone()).unwrap();

        // The old reader can still be fetching /a during the new probe,
        // or finishing /b after it was dropped. Only /c is due and live.
        voice.set_position(7.9);
        for (i, path, dropped) in [(0, "/a", false), (1, "/b", true), (2, "/c", false)] {
            server.route(path, vec![1; 10], "video/mp4", false);
            server.cut(5, Duration::ZERO);
            assert_eq!(&**stream.fetch(Some(i), &AtomicBool::new(dropped)).unwrap(), &[1; 10]);
            assert_eq!(voice.retried_early.load(Ordering::Relaxed), i == 2);
        }
    }

    #[test]
    fn a_slow_key_does_not_block_an_unrelated_seek_and_failures_can_retry() {
        use crate::api::testing::{MockServer, Res};
        let (seen_tx, seen_rx) = std::sync::mpsc::channel();
        let (release_tx, release_rx) = std::sync::mpsc::channel();
        let release_rx = Mutex::new(release_rx);
        let first = AtomicBool::new(true);
        let server = MockServer::with_handler(move |r| {
            if r.path == "/old" && first.swap(false, Ordering::Relaxed) {
                seen_tx.send(()).unwrap();
                if release_rx.lock().unwrap().recv_timeout(Duration::from_secs(3)).is_err() {
                    return Res::new(503);
                }
                return Res::new(404);
            }
            if r.path == "/new" { release_tx.send(()).unwrap(); }
            Res::new(200).bytes(vec![7; 16])
        });
        let list = "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"old\"\n#EXTINF:4,\na\n\
                    #EXT-X-KEY:METHOD=AES-128,URI=\"new\"\n#EXTINF:4,\nb\n#EXT-X-ENDLIST\n";
        let stream = HlsStream::open(Http::new(None), &format!("{}/index.m3u8", server.base()), list, Arc::default()).unwrap();
        std::thread::scope(|s| {
            let old = s.spawn(|| stream.key(0));
            seen_rx.recv_timeout(Duration::from_secs(3)).unwrap();
            let new = s.spawn(|| stream.key(1));
            assert_eq!(stream.key(1).unwrap(), [7; 16]);
            assert_eq!(new.join().unwrap().unwrap(), [7; 16]);
            assert_eq!(old.join().unwrap().unwrap_err().status, 404);
        });
        assert_eq!(stream.key(0).unwrap(), [7; 16]);
        assert_eq!(server.requests().len(), 3);
    }

    #[test]
    fn init_and_audio_overlap_and_seeks_reuse_both() {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let base = format!("http://{}/list.m3u8", listener.local_addr().unwrap());
        let (audio_tx, audio_rx) = std::sync::mpsc::channel();
        let audio_rx = Arc::new(std::sync::Mutex::new(audio_rx));
        let inits = Arc::new(AtomicUsize::new(0));
        let count = inits.clone();
        // The second reader is a seek. Both requests must be reused.
        let server = std::thread::spawn(move || {
            let mut workers = Vec::new();
            for socket in listener.incoming().take(2) {
                let (audio_tx, audio_rx, count) = (audio_tx.clone(), audio_rx.clone(), count.clone());
                workers.push(std::thread::spawn(move || {
                    let mut socket = socket.unwrap();
                    socket.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
                    let mut reader = BufReader::new(socket.try_clone().unwrap());
                    let mut line = String::new();
                    reader.read_line(&mut line).unwrap();
                    let init = line.contains("/init ");
                    loop {
                        let mut h = String::new();
                        reader.read_line(&mut h).unwrap();
                        if h.trim().is_empty() { break; }
                    }
                    let (status, bytes) = if init {
                        count.fetch_add(1, Ordering::Relaxed);
                        if audio_rx.lock().unwrap().recv_timeout(Duration::from_secs(2)).is_ok() {
                            (200, "INIT")
                        } else { (409, "audio did not start alongside init") }
                    } else {
                        let _ = audio_tx.send(());
                        (200, "AUDIO")
                    };
                    write!(socket, "HTTP/1.1 {status} X\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{bytes}", bytes.len()).unwrap();
                }));
            }
            for worker in workers { worker.join().unwrap(); }
        });
        let stream = HlsStream::open(Http::new(None), &base,
            "#EXTM3U\n#EXT-X-MAP:URI=\"init\"\n#EXTINF:4,\naudio\n#EXT-X-ENDLIST\n", Arc::default()).unwrap();
        for _ in 0..2 {
            let mut bytes = Vec::new();
            stream.reader(0).read_to_end(&mut bytes).unwrap();
            assert_eq!(bytes, b"INITAUDIO", "init must precede audio even when audio arrives first");
        }
        server.join().unwrap();
        assert_eq!(inits.load(Ordering::Relaxed), 1);
    }

    #[test]
    fn segments_and_their_keys_wait_for_a_server_that_is_away() {
        let list = "#EXTM3U\n#EXTINF:4,\na\n#EXT-X-KEY:METHOD=AES-128,URI=\"key\",IV=0x00000000000000000000000000000000\n\
                    #EXTINF:4,\nb\n#EXT-X-ENDLIST\n";
        // The second segment, under a key and IV of zeros.
        let sealed = {
            use aes::cipher::{BlockEncryptMut, KeyIvInit, block_padding::NoPadding};
            let mut data = vec![200u8; 32];
            cbc::Encryptor::<aes::Aes128>::new(&[0; 16].into(), &[0; 16].into())
                .encrypt_padded_mut::<NoPadding>(&mut data, 32)
                .unwrap()
                .to_vec()
        };
        // The outage starts within a segment, then within a key.
        for (broken, cut) in [("/a", 5), ("/key", 3)] {
            let server = Server::start();
            server.route("/a", vec![1; 10], "video/mp4", false);
            server.route("/key", vec![0; 16], "application/octet-stream", false);
            server.route("/b", sealed.clone(), "video/mp4", false);
            let stream = HlsStream::open(Http::new(None), &server.url("/list.m3u8"), list, Arc::default()).unwrap();
            server.cut(cut, Duration::from_secs(4));
            if broken == "/a" { stream.fetch(Some(0), &AtomicBool::new(false)).unwrap(); } else { stream.key(0).unwrap(); }
            let mut bytes = Vec::new();
            stream.reader(0).read_to_end(&mut bytes).unwrap();
            assert_eq!(bytes, [vec![1; 10], vec![200; 32]].concat(), "broken off in {broken}");
        }
    }

    #[test]
    fn a_skipped_song_drops_the_segment_it_is_loading() {
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let base = format!("http://{}/list.m3u8", listener.local_addr().unwrap());
        // Sends a segment slowly, and tells how much of it the app took.
        let server = std::thread::spawn(move || {
            let (mut socket, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(socket.try_clone().unwrap());
            let mut line = String::new();
            while reader.read_line(&mut line).unwrap() > 2 { line.clear(); }
            write!(socket, "HTTP/1.1 200 X\r\nContent-Length: 10000000\r\n\r\n").unwrap();
            let start = Instant::now();
            while start.elapsed() < Duration::from_secs(5) {
                if socket.write_all(&[0; 1000]).is_err() { return start.elapsed(); }
                std::thread::sleep(Duration::from_millis(10));
            }
            start.elapsed()
        });
        let voice = Arc::<VoiceState>::default();
        let stream = HlsStream::open(Http::new(None), &base, "#EXTM3U\n#EXTINF:4,\na\n#EXT-X-ENDLIST\n", voice.clone()).unwrap();
        let reader = stream.reader(0);
        std::thread::sleep(Duration::from_millis(500));
        voice.cancelled.store(true, Ordering::Relaxed);
        drop(reader);
        let sent_for = server.join().unwrap();
        assert!(sent_for < Duration::from_secs(2), "{sent_for:?}");
    }
}
