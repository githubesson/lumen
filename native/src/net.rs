//! Background work: blocking requests run on a small worker pool, and their
//! results come back to the UI thread as closures over the app state, run in
//! `poll` ([`Net::drain`]). This is what `useEffect` + `fetch` + `setState` are
//! for the web app.
//!
//! Headless scenes switch the runner to [`Net::set_sync`]: work runs inline
//! on the calling thread, so a scene can load its data before the first
//! frame and snapshots are deterministic.

use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::mpsc::{Receiver, RecvTimeoutError, Sender, channel};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use rune::Waker;

use crate::app::App;

type Job = Box<dyn FnOnce() + Send>;
type Apply = Box<dyn FnOnce(&mut App) + Send>;

/// What every request says it is: `Lumen-Desktop/<release version>`.
pub const USER_AGENT: &str = concat!("Lumen-Desktop/", env!("LUMEN_VERSION"));

/// How long an idle connection is kept for the next request. ureq's 15 s is
/// often over before the next click, and connecting again costs several round
/// trips. Below the idle limits of the servers it talks to (load balancers
/// 60 s, nginx 65-75 s, the backend 2 min), so this side normally closes first.
const MAX_IDLE_AGE: Duration = Duration::from_secs(55);

/// An HTTP agent's settings as every one of the app's starts: a non-2xx
/// status is an answer to read, not an error, the app's user agent, and how
/// long idle connections last. Callers add their timeouts and redirect rules.
pub fn agent_config() -> ureq::config::ConfigBuilder<ureq::typestate::AgentScope> {
    ureq::Agent::config_builder().http_status_as_error(false).user_agent(USER_AGENT).max_idle_age(MAX_IDLE_AGE)
}

/// Whether the server closed the connection instead of answering. It may do
/// that to a kept connection just as it's used again, so a read that hits this
/// is worth repeating once, on a new one (`max_idle_age` zero).
pub fn hung_up(e: &ureq::Error) -> bool {
    use std::io::ErrorKind::{BrokenPipe, ConnectionAborted, ConnectionReset, UnexpectedEof};
    matches!(e, ureq::Error::Io(io) if matches!(io.kind(), BrokenPipe | ConnectionAborted | ConnectionReset | UnexpectedEof))
}

/// A waker that can be installed after the fact: the app is built before
/// rune hands over its waker in `setup`.
#[derive(Clone, Default)]
pub struct LateWaker(Arc<Mutex<Option<Waker>>>);

impl LateWaker {
    pub fn set(&self, waker: Waker) {
        *self.0.lock().unwrap() = Some(waker);
    }
    pub fn wake(&self) {
        if let Some(w) = self.0.lock().unwrap().as_ref() {
            w();
        }
    }
    pub fn as_waker(&self) -> Waker {
        let me = self.clone();
        Arc::new(move || me.wake())
    }
}

/// Grow up to the configured parallelism only as requests overlap.
/// The Welcome screen and synchronous headless scenes need no workers.
#[derive(Clone)]
pub struct Pool {
    tx: Sender<Job>,
    workers: Arc<Workers>,
}

struct Workers {
    name: &'static str,
    limit: usize,
    rx: Mutex<Receiver<Job>>,
    pending: AtomicUsize,
    started: AtomicUsize,
}

impl Pool {
    pub fn new(name: &'static str, limit: usize) -> Pool {
        let (tx, rx) = channel();
        let workers = Arc::new(Workers {
            name, limit, rx: Mutex::new(rx), pending: AtomicUsize::new(0), started: AtomicUsize::new(0),
        });
        Pool { tx, workers }
    }

    pub fn spawn(&self, job: impl FnOnce() + Send + 'static) {
        let workers = &self.workers;
        let pending = workers.pending.fetch_add(1, Ordering::Relaxed) + 1;
        // These counters size the pool only. The channel synchronizes the
        // jobs themselves, and disconnects once the last Pool is dropped.
        self.tx.send(Box::new(job)).expect("pool holds a receiver");
        let target = pending.min(workers.limit);
        let Ok(i) = workers.started.try_update(Ordering::Relaxed, Ordering::Relaxed, |n| (n < target).then_some(n + 1)) else {
            return;
        };
        let workers = workers.clone();
        std::thread::Builder::new()
            .name(format!("{}-{i}", workers.name))
            .spawn(move || {
                loop {
                    // Release the receiver lock before running the job.
                    let next = workers.rx.lock().unwrap().recv();
                    let Ok(job) = next else { break };
                    job();
                    workers.pending.fetch_sub(1, Ordering::Relaxed);
                }
            })
            .expect("spawn worker");
    }
}

pub struct Net {
    pool: Pool,
    tx: Sender<Apply>,
    rx: Receiver<Apply>,
    waker: LateWaker,
    sync: Arc<AtomicBool>,
    /// The timer thread [`Net::after`] hands its changes to, started on first use.
    timers: OnceLock<Sender<(Instant, Apply)>>,
}

impl Net {
    pub fn new(waker: LateWaker) -> Net {
        let (tx, rx) = channel();
        Net {
            pool: Pool::new("lumen-net", 6),
            tx,
            rx,
            waker,
            sync: Arc::new(AtomicBool::new(false)),
            timers: OnceLock::new(),
        }
    }

    /// Run `done` on the UI thread once `delay` has passed (a debounce, a
    /// "Copied" flag going back), without holding a request worker while it
    /// waits. Headless scenes run it on the next drain, as their requests.
    pub fn after(&self, delay: Duration, done: impl FnOnce(&mut App) + Send + 'static) {
        if self.is_sync() {
            let _ = self.tx.send(Box::new(done));
            return;
        }
        let timers = self.timers.get_or_init(|| start_timers(self.tx.clone(), self.waker.clone()));
        let _ = timers.send((Instant::now() + delay, Box::new(done)));
    }

    /// Run `work` off the UI thread and hand its result to `done` on it.
    pub fn run<T: Send + 'static>(
        &self,
        work: impl FnOnce() -> T + Send + 'static,
        done: impl FnOnce(&mut App, T) + Send + 'static,
    ) {
        let tx = self.tx.clone();
        let waker = self.waker.clone();
        let job = move || {
            let result = work();
            let _ = tx.send(Box::new(move |app: &mut App| done(app, result)));
            waker.wake();
        };
        if self.sync.load(Ordering::Relaxed) {
            job();
        } else {
            self.pool.spawn(job);
        }
    }

    /// Queue a change to the state for the next `poll`, from any thread.
    pub fn sender(&self) -> NetSender {
        NetSender { tx: self.tx.clone(), waker: self.waker.clone() }
    }

    /// Run inline (headless scenes).
    pub fn set_sync(&self, sync: bool) {
        self.sync.store(sync, Ordering::Relaxed);
    }

    pub fn is_sync(&self) -> bool {
        self.sync.load(Ordering::Relaxed)
    }

    /// Apply every finished result; true when any ran.
    pub fn drain(app: &mut App) -> bool {
        let mut any = false;
        // Results can start more work; in sync mode that lands at once, so
        // keep going until the queue is empty.
        loop {
            let next = app.net.rx.try_recv();
            match next {
                Ok(apply) => {
                    apply(app);
                    any = true;
                }
                Err(_) => break,
            }
        }
        any
    }
}

/// The thread behind [`Net::after`]: holds each change until its time, then
/// queues it for the UI thread (in the order they fall due).
fn start_timers(apply: Sender<Apply>, waker: LateWaker) -> Sender<(Instant, Apply)> {
    let (tx, rx) = channel::<(Instant, Apply)>();
    std::thread::Builder::new()
        .name("lumen-timers".into())
        .spawn(move || {
            let mut pending: Vec<(Instant, Apply)> = Vec::new();
            loop {
                let next = pending.iter().map(|(at, _)| *at).min();
                let got = match next {
                    Some(at) => rx.recv_timeout(at.saturating_duration_since(Instant::now())),
                    None => rx.recv().map_err(|_| RecvTimeoutError::Disconnected),
                };
                match got {
                    Ok(timer) => pending.push(timer),
                    Err(RecvTimeoutError::Timeout) => {}
                    Err(RecvTimeoutError::Disconnected) => break,
                }
                let now = Instant::now();
                let (due, later): (Vec<_>, Vec<_>) = pending.drain(..).partition(|(at, _)| *at <= now);
                pending = later;
                if !due.is_empty() {
                    for (_, done) in due {
                        let _ = apply.send(done);
                    }
                    waker.wake();
                }
            }
        })
        .expect("spawn timers");
    tx
}

/// A handle background threads (the audio engine, sockets) use to change
/// state on the UI thread.
#[derive(Clone)]
pub struct NetSender {
    tx: Sender<Apply>,
    waker: LateWaker,
}

impl NetSender {
    pub fn send(&self, f: impl FnOnce(&mut App) + Send + 'static) {
        let _ = self.tx.send(Box::new(f));
        self.waker.wake();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn workers_start_on_demand_and_drain_the_queue_on_drop() {
        let pool = Pool::new("test", 2);
        let (started, ready) = channel();
        let (done, finished) = channel();
        assert_eq!(pool.workers.started.load(Ordering::Relaxed), 0);
        let mut release = Vec::new();
        for n in 0..2 {
            let (send, wait) = channel();
            release.push(send);
            let started = started.clone();
            pool.spawn(move || {
                started.send(n).unwrap();
                wait.recv().unwrap();
            });
            assert_eq!(ready.recv_timeout(Duration::from_secs(5)).unwrap(), n);
            assert_eq!(pool.workers.started.load(Ordering::Relaxed), n + 1);
        }
        for n in 0..32 {
            let done = done.clone();
            pool.spawn(move || done.send(n).unwrap());
        }
        assert_eq!(pool.workers.started.load(Ordering::Relaxed), 2);
        assert!(finished.try_recv().is_err());
        drop(pool);
        drop(done);
        for send in release { send.send(()).unwrap(); }
        let mut received: Vec<_> = finished.iter().collect();
        received.sort_unstable();
        assert_eq!(received, (0..32).collect::<Vec<_>>());
    }
}
