//! The playback session's socket: a thread that keeps a websocket to
//! `/api/activity/ws` open (reconnecting with backoff, as the web client
//! does), sends what the session queues and hands back what arrives.

use std::io::{self, Read, Write};
use std::net::{TcpStream, ToSocketAddrs};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{Receiver, RecvTimeoutError, Sender, SyncSender, TryRecvError, sync_channel};
use std::sync::{Arc, OnceLock};
use std::time::{Duration, Instant};

use crate::net::LateWaker;

use super::PLAYBACK_SOCKET_MAX_BYTES;

pub(crate) enum Out {
    Send(String),
    Close,
}

#[derive(Debug)]
pub enum SocketEvent {
    Open,
    Closed,
    Message(String),
}

pub(super) struct SocketHandle {
    pub out: SyncSender<Out>,
    pub stop: Arc<AtomicBool>,
    pub poller: Option<Arc<polling::Poller>>,
}

/// At most 2 MiB of playback messages can wait behind a blocked worker.
/// Publications fall back to REST when the channel is full.
pub(super) fn outgoing() -> (SyncSender<Out>, Receiver<Out>) {
    sync_channel(32)
}

impl SocketHandle {
    pub fn send(&self, msg: Out) -> bool {
        let ok = self.out.try_send(msg).is_ok();
        if let Some(p) = &self.poller {
            let _ = p.notify();
        }
        ok
    }
}

impl Drop for SocketHandle {
    fn drop(&mut self) {
        self.stop.store(true, Ordering::Release);
        if let Some(p) = &self.poller {
            let _ = p.notify();
        }
    }
}

/// `ws(s)://host/api/activity/ws?device_id=…` for the server at `base`.
pub fn socket_url(base: &str, device_id: &str) -> Option<String> {
    endpoint(base, &format!("/api/activity/ws?device_id={}", urlencoding::encode(device_id)))
}

/// Both authenticated sockets use the same origin and TLS policy.
pub(crate) fn endpoint(base: &str, path: &str) -> Option<String> {
    let (scheme, rest) = base.split_once("://")?;
    let ws = match scheme.to_ascii_lowercase().as_str() {
        "https" => "wss",
        "http" => "ws",
        _ => return None,
    };
    let base = rest.trim_end_matches('/');
    Some(format!("{ws}://{base}{path}"))
}

/// A TCP or TLS stream whose read timeouts read as "would block", so the
/// socket loop can interleave its writes.
enum Stream {
    Plain(TcpStream),
    Tls(Box<rustls::StreamOwned<rustls::ClientConnection, TcpStream>>),
}

impl Stream {
    fn tcp(&self) -> &TcpStream {
        match self {
            Stream::Plain(s) => s,
            Stream::Tls(s) => &s.sock,
        }
    }
}

impl Read for Stream {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        let r = match self {
            Stream::Plain(s) => s.read(buf),
            Stream::Tls(s) => s.read(buf),
        };
        r.map_err(|e| if e.kind() == io::ErrorKind::TimedOut { io::ErrorKind::WouldBlock.into() } else { e })
    }
}

impl Write for Stream {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        match self {
            Stream::Plain(s) => s.write(buf),
            Stream::Tls(s) => s.write(buf),
        }
    }
    fn flush(&mut self) -> io::Result<()> {
        match self {
            Stream::Plain(s) => s.flush(),
            Stream::Tls(s) => s.flush(),
        }
    }
}

fn tls_config() -> Arc<rustls::ClientConfig> {
    static CONFIG: OnceLock<Arc<rustls::ClientConfig>> = OnceLock::new();
    CONFIG
        .get_or_init(|| {
            let mut roots = rustls::RootCertStore::empty();
            roots.extend(webpki_roots::TLS_SERVER_ROOTS.iter().cloned());
            let config = rustls::ClientConfig::builder_with_provider(Arc::new(rustls::crypto::ring::default_provider()))
                .with_safe_default_protocol_versions()
                .expect("TLS versions")
                .with_root_certificates(roots)
                .with_no_client_auth();
            Arc::new(config)
        })
        .clone()
}

type Socket = tungstenite::WebSocket<Stream>;

const WRITE_TIMEOUT: Duration = Duration::from_secs(15);

/// Paused heartbeats are 30 s apart. Wake the poller for a stuck flush
/// even if there's no more traffic. Only a successful flush resets it.
fn write_wait(deadline: &mut Option<Instant>, pending: bool, now: Instant) -> Option<Duration> {
    if !pending {
        *deadline = None;
        return None;
    }
    Some(deadline.get_or_insert(now + WRITE_TIMEOUT).saturating_duration_since(now))
}

fn socket_config() -> tungstenite::protocol::WebSocketConfig {
    // On WouldBlock tungstenite retains the frame and accepts more on
    // every wake, including paused heartbeats. Leave room for a maximum
    // frame and headers past the normal flush threshold. WriteBufferFull
    // ends the connection so the next open republishes current state.
    tungstenite::protocol::WebSocketConfig::default()
        .max_write_buffer_size(4 * PLAYBACK_SOCKET_MAX_BYTES)
}

fn connect(url: &str, cookie: Option<&str>) -> Result<Socket, String> {
    use tungstenite::client::IntoClientRequest;
    let (scheme, rest) = url.split_once("://").ok_or("bad url")?;
    let authority = rest.split('/').next().unwrap_or(rest);
    let tls = scheme == "wss";
    let (host, port) = match authority.rsplit_once(':') {
        Some((h, p)) if !h.ends_with(']') || authority.starts_with('[') => (h.to_string(), p.parse().map_err(|_| "bad port")?),
        _ => (authority.to_string(), if tls { 443 } else { 80 }),
    };
    let host = host.trim_start_matches('[').trim_end_matches(']').to_string();
    let addr = (host.as_str(), port).to_socket_addrs().map_err(|e| e.to_string())?.next().ok_or("no address")?;
    let tcp = TcpStream::connect_timeout(&addr, Duration::from_secs(10)).map_err(|e| e.to_string())?;
    tcp.set_read_timeout(Some(Duration::from_secs(15))).map_err(|e| e.to_string())?;
    tcp.set_write_timeout(Some(WRITE_TIMEOUT)).map_err(|e| e.to_string())?;
    tcp.set_nodelay(true).ok();
    let stream = if tls {
        let name = rustls::pki_types::ServerName::try_from(host.clone()).map_err(|e| e.to_string())?;
        let conn = rustls::ClientConnection::new(tls_config(), name).map_err(|e| e.to_string())?;
        Stream::Tls(Box::new(rustls::StreamOwned::new(conn, tcp)))
    } else {
        Stream::Plain(tcp)
    };
    let mut request = url.into_client_request().map_err(|e| e.to_string())?;
    let headers = request.headers_mut();
    if let Some(cookie) = cookie.and_then(|c| c.parse().ok()) {
        headers.insert("Cookie", cookie);
    }
    if let Ok(ua) = crate::net::USER_AGENT.parse() {
        headers.insert("User-Agent", ua);
    }
    let mut attempt = tungstenite::client::client_with_config(request, stream, Some(socket_config()));
    let started = Instant::now();
    let socket = loop {
        match attempt {
            Ok((socket, _)) => break socket,
            Err(tungstenite::HandshakeError::Interrupted(mid)) if started.elapsed() < Duration::from_secs(15) => attempt = mid.handshake(),
            Err(e) => return Err(e.to_string()),
        }
    };
    Ok(socket)
}

const RECONNECT_BASE_MS: f64 = 500.0;
const RECONNECT_MAX_MS: f64 = 15_000.0;

fn is_would_block(err: &tungstenite::Error) -> bool {
    matches!(err, tungstenite::Error::Io(e) if matches!(e.kind(), io::ErrorKind::WouldBlock | io::ErrorKind::TimedOut))
}

pub(super) fn run_socket(
    url: String,
    cookie: Option<String>,
    out: Receiver<Out>,
    events: Sender<SocketEvent>,
    waker: LateWaker,
    stop: Arc<AtomicBool>,
    poller: Option<Arc<polling::Poller>>,
) {
    run_transport((url, cookie), out, events, waker, stop, poller, true)
}

/// Rooms manage retries in the UI session, so each attempt gets its own
/// channels and one handshake. Close via Out::Close to drain queued writes.
pub(crate) fn run_once(
    url: String,
    cookie: Option<String>,
    out: Receiver<Out>,
    events: Sender<SocketEvent>,
    waker: LateWaker,
    poller: Option<Arc<polling::Poller>>,
) {
    run_transport((url, cookie), out, events, waker, Arc::default(), poller, false)
}

fn run_transport(
    server: (String, Option<String>),
    out: Receiver<Out>,
    events: Sender<SocketEvent>,
    waker: LateWaker,
    stop: Arc<AtomicBool>,
    poller: Option<Arc<polling::Poller>>,
    reconnect: bool,
) {
    let (url, cookie) = server;
    let notify = |e: SocketEvent| {
        let _ = events.send(e);
        waker.wake();
    };
    let mut attempt = 0i32;
    let mut poll_events = polling::Events::new();
    while !stop.load(Ordering::Acquire) {
        if let Ok(mut socket) = connect(&url, cookie.as_deref()) {
            attempt = 0;
            let event_driven = poller.as_ref().is_some_and(|p| {
                let tcp = socket.get_ref().tcp();
                tcp.set_read_timeout(None).is_ok()
                    && tcp.set_nonblocking(true).is_ok()
                    && unsafe { p.add(tcp, polling::Event::readable(1)) }.is_ok()
            });
            if !event_driven {
                let tcp = socket.get_ref().tcp();
                // Undo nonblocking if `p.add` failed so the 50 ms read timeout blocks instead of spinning.
                let _ = tcp.set_nonblocking(false);
                let _ = tcp.set_read_timeout(Some(Duration::from_millis(50)));
            }
            notify(SocketEvent::Open);
            let mut want_write = false;
            let mut write_deadline = None;
            'live: loop {
                if stop.load(Ordering::Acquire) {
                    let _ = socket.close(None);
                    let _ = socket.flush();
                    break 'live;
                }
                loop {
                    match out.try_recv() {
                        Ok(Out::Send(text)) => match socket.write(tungstenite::Message::text(text)) {
                            Ok(()) => want_write = true,
                            // On a blocking socket this is already a write timeout.
                            Err(ref e) if event_driven && is_would_block(e) => {
                                want_write = true;
                                break;
                            }
                            Err(_) => break 'live,
                        },
                        Ok(Out::Close) | Err(TryRecvError::Disconnected) => {
                            let _ = socket.close(None);
                            let _ = socket.flush();
                            if event_driven && let Some(p) = &poller {
                                let _ = p.delete(socket.get_ref().tcp());
                            }
                            notify(SocketEvent::Closed);
                            return;
                        }
                        Err(TryRecvError::Empty) => break,
                    }
                }
                if want_write {
                    match socket.flush() {
                        Ok(()) => want_write = false,
                        Err(ref e) if event_driven && is_would_block(e) => {}
                        Err(_) => break 'live,
                    }
                }
                loop {
                    match socket.read() {
                        Ok(tungstenite::Message::Text(text)) => notify(SocketEvent::Message(text.to_string())),
                        Ok(tungstenite::Message::Close(_)) => break 'live,
                        Ok(_) => {
                            // Answer pings / control frames queued by tungstenite.
                            match socket.flush() {
                                Ok(()) => want_write = false,
                                Err(ref e) if event_driven && is_would_block(e) => want_write = true,
                                Err(_) => break 'live,
                            }
                        }
                        Err(ref e) if is_would_block(e) => {
                            match socket.flush() {
                                Ok(()) => want_write = false,
                                Err(ref e) if event_driven && is_would_block(e) => want_write = true,
                                Err(_) => break 'live,
                            }
                            break;
                        }
                        Err(_) => break 'live,
                    }
                    if !event_driven {
                        break;
                    }
                }
                if event_driven && let Some(p) = &poller {
                    let timeout = write_wait(&mut write_deadline, want_write, Instant::now());
                    if timeout == Some(Duration::ZERO) {
                        break 'live;
                    }
                    // Re-check outbound queue before blocking so a concurrent send can't be missed.
                    if stop.load(Ordering::Acquire) {
                        let _ = socket.close(None);
                        let _ = socket.flush();
                        break 'live;
                    }
                    let interest = if want_write { polling::Event::all(1) } else { polling::Event::readable(1) };
                    if p.modify(socket.get_ref().tcp(), interest).is_err() {
                        break 'live;
                    }
                    poll_events.clear();
                    if let Err(e) = p.wait(&mut poll_events, timeout)
                        && e.kind() != io::ErrorKind::Interrupted
                    {
                        break 'live;
                    }
                }
            }
            if event_driven && let Some(p) = &poller {
                let _ = p.delete(socket.get_ref().tcp());
            }
            notify(SocketEvent::Closed);
        } else if !reconnect {
            notify(SocketEvent::Closed);
        }
        if !reconnect || stop.load(Ordering::Acquire) {
            return;
        }
        // Back off, with jitter; what's sent meanwhile is dropped (REST covers it).
        let delay = RECONNECT_MAX_MS.min(RECONNECT_BASE_MS * 2f64.powi(attempt.min(10))) * (0.75 + fastrand::f64() * 0.5);
        attempt += 1;
        let until = Instant::now() + Duration::from_millis(delay as u64);
        loop {
            if stop.load(Ordering::Acquire) {
                return;
            }
            let remaining = until.saturating_duration_since(Instant::now());
            if remaining.is_zero() {
                break;
            }
            match out.recv_timeout(remaining) {
                Ok(Out::Close) | Err(RecvTimeoutError::Disconnected) => return,
                Ok(Out::Send(_)) => {}
                Err(RecvTimeoutError::Timeout) => break,
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::net::TcpListener;
    use std::sync::mpsc::channel;

    #[test]
    fn incoming_wakes_cannot_extend_a_stalled_write() {
        let mut deadline = None;
        let start = Instant::now();
        assert_eq!(write_wait(&mut deadline, false, start), None);
        assert_eq!(write_wait(&mut deadline, true, start), Some(WRITE_TIMEOUT));
        assert_eq!(write_wait(&mut deadline, true, start + WRITE_TIMEOUT / 2), Some(WRITE_TIMEOUT / 2));
        assert_eq!(write_wait(&mut deadline, true, start + WRITE_TIMEOUT), Some(Duration::ZERO));
        assert_eq!(write_wait(&mut deadline, false, start + WRITE_TIMEOUT), None);
        assert_eq!(write_wait(&mut deadline, true, start + WRITE_TIMEOUT), Some(WRITE_TIMEOUT));
    }

    #[test]
    fn stalled_writes_cannot_accumulate_heartbeats_indefinitely() {
        struct Stalled;
        impl Read for Stalled {
            fn read(&mut self, _: &mut [u8]) -> io::Result<usize> {
                Err(io::ErrorKind::WouldBlock.into())
            }
        }
        impl Write for Stalled {
            fn write(&mut self, _: &[u8]) -> io::Result<usize> {
                Err(io::ErrorKind::WouldBlock.into())
            }
            fn flush(&mut self) -> io::Result<()> {
                Ok(())
            }
        }

        let mut ws = tungstenite::WebSocket::from_raw_socket(Stalled, tungstenite::protocol::Role::Client, Some(socket_config()));
        for i in 0..4 {
            let err = ws.send(tungstenite::Message::text("x".repeat(PLAYBACK_SOCKET_MAX_BYTES))).unwrap_err();
            match err {
                tungstenite::Error::WriteBufferFull(_) if i > 0 => return,
                e if is_would_block(&e) => {}
                e => panic!("unexpected write error: {e}"),
            }
        }
        panic!("stalled socket kept accepting maximum-size frames");
    }

    fn run_round_trip(use_poller: bool) {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let server = std::thread::spawn(move || {
            let (tcp, _) = listener.accept().unwrap();
            let mut ws = tungstenite::accept(tcp).unwrap();
            while let Ok(msg) = ws.read() {
                match msg {
                    tungstenite::Message::Text(text) => {
                        let _ = ws.send(tungstenite::Message::text(format!("echo:{text}")));
                    }
                    tungstenite::Message::Close(_) => break,
                    _ => {}
                }
            }
        });

        let (out_tx, out_rx) = outgoing();
        let (ev_tx, ev_rx) = channel();
        let stop = Arc::new(AtomicBool::new(false));
        let poller = use_poller.then(|| Arc::new(polling::Poller::new().unwrap()));
        let handle = SocketHandle { out: out_tx, stop: stop.clone(), poller: poller.clone() };
        let url = format!("ws://{addr}/api/activity/ws?device_id=test");
        let client = std::thread::spawn(move || {
            run_socket(url, None, out_rx, ev_tx, LateWaker::default(), stop, poller);
        });

        assert!(matches!(ev_rx.recv_timeout(Duration::from_secs(5)), Ok(SocketEvent::Open)));
        assert!(handle.send(Out::Send("hello".into())));
        assert!(matches!(
            ev_rx.recv_timeout(Duration::from_secs(5)),
            Ok(SocketEvent::Message(ref m)) if m == "echo:hello"
        ));
        assert!(handle.send(Out::Close));
        assert!(matches!(ev_rx.recv_timeout(Duration::from_secs(5)), Ok(SocketEvent::Closed)));
        drop(handle);
        client.join().unwrap();
        server.join().unwrap();
    }

    #[test]
    fn event_driven_poller_loop_round_trips_and_closes() {
        run_round_trip(true);
    }

    #[test]
    fn blocking_fallback_loop_round_trips_and_closes() {
        run_round_trip(false);
    }
}
