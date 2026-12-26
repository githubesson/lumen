//! Streams over HTTP with the session cookie: [`Http`] for whole bodies
//! (playlists, keys, segments) and [`HttpSource`], a seekable byte source
//! for symphonia that follows the read position with range requests, as a
//! browser's media cache does for `GET /api/tracks/:id/stream`.

use std::collections::VecDeque;
use std::io::{self, Read, Seek, SeekFrom};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::{Duration, Instant};

use symphonia::core::io::MediaSource;

/// A failed request: the status (0 when there was no answer) and why.
#[derive(Clone, Debug, PartialEq)]
pub struct HttpError {
    pub status: u16,
    pub message: String,
}

impl std::fmt::Display for HttpError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        if self.status == 0 {
            write!(f, "{}", self.message)
        } else if self.message.is_empty() {
            write!(f, "HTTP {}", self.status)
        } else {
            write!(f, "HTTP {}: {}", self.status, self.message)
        }
    }
}

type Response = ureq::http::Response<ureq::Body>;

/// The media requests' HTTP stack: its own agent (no cookie jar; the
/// session's cookie goes in by hand) with read timeouts, so a stalled
/// connection fails instead of hanging the decoder.
#[derive(Clone)]
pub struct Http {
    agent: ureq::Agent,
    cookie: Option<String>,
}

impl Http {
    pub fn new(cookie: Option<String>) -> Http {
        let agent: ureq::Agent = crate::net::agent_config()
            .timeout_connect(Some(Duration::from_secs(10)))
            .timeout_recv_response(Some(Duration::from_secs(30)))
            .timeout_per_read(Some(Duration::from_secs(20)))
            .build()
            .into();
        Http { agent, cookie }
    }

    /// Reuse the connection pool while taking a fresh authentication snapshot
    /// for this voice. Existing decoders keep their own cookie.
    pub fn with_cookie(&self, cookie: Option<String>) -> Http {
        Http { agent: self.agent.clone(), cookie }
    }

    /// GET `url`, from byte `from` when given. Non-2xx answers are errors
    /// carrying the server's text.
    pub fn get(&self, url: &str, from: Option<u64>) -> Result<Response, HttpError> {
        let send = |new_connection: bool| {
            let mut req = self.agent.get(url).header("Accept", "*/*").header("Accept-Encoding", "identity");
            if let Some(cookie) = &self.cookie {
                req = req.header("Cookie", cookie);
            }
            if let Some(from) = from {
                req = req.header("Range", format!("bytes={from}-"));
            }
            if new_connection {
                req = req.config().max_idle_age(Duration::ZERO).build();
            }
            req.call()
        };
        let mut response = send(false)
            .or_else(|e| if crate::net::hung_up(&e) { send(true) } else { Err(e) })
            .map_err(|e| HttpError { status: 0, message: transport_message(&e) })?;
        let status = response.status().as_u16();
        if (200..300).contains(&status) {
            return Ok(response);
        }
        let mut text = Vec::new();
        let _ = response.body_mut().as_reader().take(4096).read_to_end(&mut text);
        let text = String::from_utf8_lossy(&text).trim().to_string();
        let readable = text.chars().count() <= 300 && !text.starts_with('<') && !text.contains('\n');
        Err(HttpError { status, message: if readable { text } else { String::new() } })
    }

    /// GET a whole body and its content type. Setting `cancel` ends it with
    /// an error, and the rest isn't loaded.
    pub fn get_bytes(&self, url: &str, limit: u64, cancel: &AtomicBool) -> Result<(Vec<u8>, String), HttpError> {
        let mut response = self.get(url, None)?;
        let ty = content_type(&response);
        let cap = header(&response, "content-length")
            .and_then(|v| v.trim().parse::<u64>().ok())
            .map(|n| n.min(limit).min(64 << 20) as usize)
            .unwrap_or(0);
        let mut body = Vec::with_capacity(cap);
        Cancellable { inner: response.body_mut().as_reader(), cancel }
            .take(limit)
            .read_to_end(&mut body)
            .map_err(|e| HttpError { status: 0, message: e.to_string() })?;
        Ok((body, ty))
    }
}

struct Cancellable<'a, R> {
    inner: R,
    cancel: &'a AtomicBool,
}

impl<R: Read> Read for Cancellable<'_, R> {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        check(self.cancel)?;
        self.inner.read(buf)
    }
}

/// An error once `cancel` is set. Not `Interrupted`: read_exact and copy
/// retry that indefinitely.
fn check(cancel: &AtomicBool) -> io::Result<()> {
    if cancel.load(Ordering::Relaxed) { Err(io::Error::other("cancelled")) } else { Ok(()) }
}

pub fn content_type(response: &Response) -> String {
    header(response, "content-type").unwrap_or_default()
}

fn header(response: &Response, name: &str) -> Option<String> {
    response.headers().get(name).and_then(|v| v.to_str().ok()).map(str::to_string)
}

fn transport_message(e: &ureq::Error) -> String {
    match e {
        ureq::Error::Timeout(_) => "The request timed out.".into(),
        ureq::Error::HostNotFound => "Couldn't find the server.".into(),
        ureq::Error::ConnectionFailed => "Couldn't reach the server.".into(),
        ureq::Error::Io(io) => io.to_string(),
        other => other.to_string(),
    }
}

/// The total length an answer gives: `Content-Range: bytes a-b/total` for a
/// 206, `Content-Length` for a 200.
fn total_length(response: &Response) -> Option<u64> {
    if response.status().as_u16() == 206 {
        return header(response, "content-range")?.rsplit('/').next()?.trim().parse().ok();
    }
    header(response, "content-length")?.trim().parse().ok()
}

/// A forward seek shorter than this reads through instead of a new request.
const SKIP_READ_LIMIT: u64 = 256 * 1024;
/// Keep the same distance behind the response cursor for container probes
/// and short backwards scrubs. The window belongs to just this voice.
const HISTORY: usize = SKIP_READ_LIMIT as usize;
/// How long a song waits for a server that can't be reached before it fails,
/// as an `<audio>` element does.
const OUTAGE: Duration = Duration::from_secs(30);
/// How often it asks again when the server does answer, with an error.
const REFUSALS: u32 = 3;

/// Decides whether one read tries again, and waits before it does.
#[derive(Default)]
pub struct Retry {
    since: Option<Instant>,
    tries: u32,
    refusals: u32,
}

impl Retry {
    /// After a failure with `status` (0 without an answer): whether to try
    /// again now. `cancel` ends the wait, so a skipped song doesn't linger.
    pub fn again(&mut self, status: u16, cancel: &AtomicBool) -> bool {
        let since = *self.since.get_or_insert_with(Instant::now);
        self.tries += 1;
        self.refusals += u32::from(status != 0);
        let pause = Duration::from_millis(300 * u64::from(self.tries.min(5)));
        if self.refusals > REFUSALS || since.elapsed() + pause > OUTAGE {
            return false;
        }
        let until = Instant::now() + pause;
        while !cancel.load(Ordering::Relaxed) {
            let left = until.saturating_duration_since(Instant::now());
            if left.is_zero() {
                return true;
            }
            std::thread::sleep(left.min(Duration::from_millis(50)));
        }
        false
    }
}

/// A seekable stream over HTTP. Reads continue one response; a seek far
/// from the read position starts a range request there (or, when the server
/// ignores ranges, reads up to it from the start).
pub struct HttpSource {
    http: Http,
    url: String,
    pos: u64,
    // The response is at pos + replay. Only live reads advance that cursor.
    history: VecDeque<u8>,
    replay: usize,
    len: Option<u64>,
    ranges: bool,
    body: Option<std::sync::Mutex<ureq::BodyReader<'static>>>,
    cancel: Arc<AtomicBool>,
}

impl HttpSource {
    /// A source over an answer already in hand for `url` (from byte 0).
    pub fn from_response(http: Http, url: &str, response: Response, cancel: Arc<AtomicBool>) -> HttpSource {
        let ranges = response.status().as_u16() == 206
            || header(&response, "accept-ranges").is_some_and(|v| v.to_ascii_lowercase().contains("bytes"));
        let len = total_length(&response);
        HttpSource {
            http,
            url: url.to_string(),
            pos: 0,
            history: VecDeque::with_capacity(HISTORY),
            replay: 0,
            len,
            ranges,
            body: Some(std::sync::Mutex::new(response.into_body().into_reader())),
            cancel,
        }
    }

    pub fn len(&self) -> Option<u64> {
        self.len
    }

    fn remember(&mut self, data: &[u8]) {
        let data = &data[data.len().saturating_sub(HISTORY)..];
        let discard = (self.history.len() + data.len()).saturating_sub(HISTORY);
        self.history.drain(..discard);
        self.history.extend(data);
    }

    /// Open the body at `self.pos`.
    fn open(&mut self) -> Result<(), HttpError> {
        let from = (self.ranges && self.pos > 0).then_some(self.pos);
        let response = match self.http.get(&self.url, from) {
            Ok(r) => r,
            // Past the end: nothing more to read.
            Err(e) if e.status == 416 => {
                self.body = None;
                return Ok(());
            }
            Err(e) => return Err(e),
        };
        let partial = response.status().as_u16() == 206;
        if self.len.is_none() {
            self.len = total_length(&response);
        }
        let mut reader = response.into_body().into_reader();
        if !partial && self.pos > 0 {
            // The server sent the whole file: read up to where we are.
            self.ranges = false;
            io::copy(&mut (&mut reader).take(self.pos), &mut io::sink())
                .map_err(|e| HttpError { status: 0, message: e.to_string() })?;
        }
        self.body = Some(std::sync::Mutex::new(reader));
        Ok(())
    }
}

impl Read for HttpSource {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        if buf.is_empty() || self.len.is_some_and(|len| self.pos >= len) {
            return Ok(0);
        }
        let mut retry = Retry::default();
        loop {
            check(&self.cancel)?;
            if self.replay > 0 {
                let offset = self.history.len() - self.replay;
                let (a, b) = self.history.as_slices();
                let mut part = if offset < a.len() { &a[offset..] } else { &b[offset - a.len()..] };
                let n = part.read(buf)?;
                self.pos += n as u64;
                self.replay -= n;
                return Ok(n);
            }
            if self.body.is_none() {
                match self.open() {
                    Ok(()) if self.body.is_none() => return Ok(0),
                    Ok(()) => {}
                    Err(e) if retry.again(e.status, &self.cancel) => continue,
                    Err(e) => return Err(io::Error::other(e.to_string())),
                }
            }
            let result = self.body.as_mut().map(|b| b.get_mut().unwrap_or_else(|e| e.into_inner()).read(buf));
            match result {
                // Cut short: pick up where it stopped.
                Some(Ok(0)) if self.len.is_some_and(|len| self.pos < len) && retry.again(0, &self.cancel) => {
                    self.body = None;
                }
                Some(Ok(n)) => {
                    check(&self.cancel)?;
                    self.remember(&buf[..n]);
                    self.pos += n as u64;
                    return Ok(n);
                }
                Some(Err(_)) if self.ranges && retry.again(0, &self.cancel) => {
                    self.body = None;
                }
                Some(Err(e)) => return Err(e),
                None => return Ok(0),
            }
        }
    }
}

impl Seek for HttpSource {
    fn seek(&mut self, to: SeekFrom) -> io::Result<u64> {
        let target = match to {
            SeekFrom::Start(n) => Some(n),
            SeekFrom::Current(d) => self.pos.checked_add_signed(d),
            SeekFrom::End(d) => {
                let len = self.len.ok_or_else(|| io::Error::new(io::ErrorKind::Unsupported, "unknown length"))?;
                len.checked_add_signed(d)
            }
        }.ok_or_else(|| io::Error::new(io::ErrorKind::InvalidInput, "seek outside the addressable range"))?;
        let cursor = self.pos + self.replay as u64;
        if target <= cursor && cursor - target <= self.history.len() as u64 {
            self.replay = (cursor - target) as usize;
            self.pos = target;
            return Ok(target);
        }
        // Skip any bytes already in memory before considering a network seek.
        self.pos = cursor;
        self.replay = 0;
        if self.body.is_some() && target > cursor && (!self.ranges || target - cursor <= SKIP_READ_LIMIT) {
            let skip = target - cursor;
            let mut limited = (&mut *self).take(skip);
            let skipped = io::copy(&mut limited, &mut io::sink())?;
            if skipped == skip {
                return Ok(target);
            }
        }
        // A fresh request at the target (from the start when there are no ranges).
        self.body = None;
        self.history.clear();
        self.pos = if self.ranges { target } else { 0 };
        if !self.ranges && target > 0 {
            self.open().map_err(|e| io::Error::other(e.to_string()))?;
            let skip = target;
            let mut limited = (&mut *self).take(skip);
            if io::copy(&mut limited, &mut io::sink())? < skip {
                // A seek past EOF creates a gap, not cached bytes.
                self.history.clear();
            }
        }
        self.pos = target;
        Ok(target)
    }
}

impl MediaSource for HttpSource {
    fn is_seekable(&self) -> bool {
        self.len.is_some()
    }
    fn byte_len(&self) -> Option<u64> {
        self.len
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use super::super::test_server::Server;

    fn stream(ranges: bool) -> (Server, Vec<u8>, HttpSource) {
        let server = Server::start();
        let data: Vec<u8> = (0..HISTORY * 4 + 97).map(|i| (i % 251) as u8).collect();
        server.route("/test", data.clone(), "audio/wav", ranges);
        let url = server.url("/test");
        let http = Http::new(None);
        let response = http.get(&url, None).unwrap();
        let source = HttpSource::from_response(http, &url, response, Arc::default());
        (server, data, source)
    }

    #[test]
    fn short_seeks_cross_the_wrapped_window_and_resume_the_live_response() {
        for ranges in [true, false] {
            let (server, data, mut source) = stream(ranges);
            let mut buf = vec![0; HISTORY + 12345];
            source.read_exact(&mut buf).unwrap();
            assert_eq!(buf, data[..buf.len()]);
            assert_eq!(source.seek(SeekFrom::Current(-(HISTORY as i64))).unwrap(), 12345);
            source.read_exact(&mut buf).unwrap();
            assert_eq!(buf, data[12345..12345 + buf.len()]);
            source.seek(SeekFrom::Current(-1000)).unwrap();
            source.seek(SeekFrom::Current(500)).unwrap();
            // The forward skip beyond the cached end is only 32 bytes.
            let start = 12345 + buf.len() + 32;
            source.seek(SeekFrom::Start(start as u64)).unwrap();
            source.read_exact(&mut buf).unwrap();
            assert_eq!(buf, data[start..start + buf.len()]);
            assert_eq!(server.log.lock().unwrap().len(), 1);
            assert!(source.history.capacity() <= HISTORY);
        }
    }

    #[test]
    fn distant_seeks_reset_the_window_and_eof_can_be_replayed() {
        let (server, data, mut source) = stream(true);
        let mut buf = [0; 97];
        source.read_exact(&mut buf).unwrap();
        source.seek(SeekFrom::End(-97)).unwrap();
        source.read_exact(&mut buf).unwrap();
        assert_eq!(buf, data[data.len() - 97..]);
        assert_eq!(source.read(&mut buf).unwrap(), 0);
        source.seek(SeekFrom::End(-97)).unwrap();
        source.read_exact(&mut buf).unwrap();
        assert_eq!(buf, data[data.len() - 97..]);
        assert_eq!(server.log.lock().unwrap().len(), 2);
        // Old bytes must never be treated as adjacent to the new response.
        source.seek(SeekFrom::End(-100)).unwrap();
        source.read_exact(&mut buf).unwrap();
        assert_eq!(buf, data[data.len() - 100..data.len() - 3]);
        assert_eq!(server.log.lock().unwrap().len(), 3);
    }

    #[test]
    fn a_song_waits_for_a_server_that_is_away() {
        let (server, data, _) = stream(true);
        server.log.lock().unwrap().clear();
        // Longer than a restart of the server's container.
        server.cut(HISTORY + 1000, Duration::from_secs(4));
        let (http, url) = (Http::new(None), server.url("/test"));
        let response = http.get(&url, None).unwrap();
        let mut source = HttpSource::from_response(http, &url, response, Arc::default());
        let mut heard = Vec::new();
        source.read_to_end(&mut heard).unwrap();
        assert!(heard == data, "{} of {} bytes, or not the same", heard.len(), data.len());
        assert_eq!(server.log.lock().unwrap().len(), 2, "the rest comes in one piece");
    }

    #[test]
    fn a_skipped_song_stops_waiting_for_the_server() {
        let (server, _, _) = stream(true);
        server.cut(1000, Duration::from_secs(20));
        let (http, url, cancel) = (Http::new(None), server.url("/test"), Arc::<AtomicBool>::default());
        let response = http.get(&url, None).unwrap();
        let mut source = HttpSource::from_response(http, &url, response, cancel.clone());
        let reading = std::thread::spawn(move || source.read_to_end(&mut Vec::new()));
        std::thread::sleep(Duration::from_millis(1000));
        assert!(!reading.is_finished());
        let skipped = Instant::now();
        cancel.store(true, Ordering::Relaxed);
        assert!(reading.join().unwrap().is_err());
        assert!(skipped.elapsed() < Duration::from_millis(500), "{:?}", skipped.elapsed());
    }

    #[test]
    fn an_error_answer_is_not_waited_out() {
        let (server, _, mut source) = stream(true);
        server.routes.lock().unwrap().get_mut("/test").unwrap().status = 502;
        source.seek(SeekFrom::End(-10)).unwrap();
        let asked = Instant::now();
        assert!(source.read(&mut [0; 10]).unwrap_err().to_string().contains("502"));
        assert!(asked.elapsed() < Duration::from_secs(5), "{:?}", asked.elapsed());
        assert_eq!(server.log.lock().unwrap().len(), 2 + REFUSALS as usize);
    }

    #[test]
    fn cancellation_and_invalid_offsets_apply_even_to_cached_bytes() {
        let (_, _, mut source) = stream(true);
        let mut buf = [0; 2048];
        source.read_exact(&mut buf).unwrap();
        assert!(source.seek(SeekFrom::Current(-2049)).is_err());
        assert_eq!(source.seek(SeekFrom::Current(-2048)).unwrap(), 0);
        source.cancel.store(true, Ordering::Relaxed);
        assert!(source.read_exact(&mut buf).is_err());
        source.seek(SeekFrom::Start(u64::MAX)).unwrap();
        assert!(source.seek(SeekFrom::Current(1)).is_err());
    }
}
