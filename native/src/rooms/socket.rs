//! `listening-room.ts` socket lifetime. Use the same cookie jar, TLS and
//! event-driven reads as the playback session. One attempt per worker.

use std::sync::Arc;
use std::sync::mpsc::{Receiver, Sender, channel};

use crate::api::Client;
use crate::net::LateWaker;
use crate::player::activity::socket::{Out, SocketEvent, endpoint, run_once};

pub(super) struct Connection {
    pub events: Receiver<SocketEvent>,
    out: Sender<Out>,
    poller: Option<Arc<polling::Poller>>,
}

impl Connection {
    pub fn start(client: &Client, waker: LateWaker) -> Option<Self> {
        let url = endpoint(client.base(), "/api/rooms/ws")?;
        let cookie = client.cookie_header();
        let (send, events) = channel();
        let (out, recv) = channel();
        let poller = polling::Poller::new().ok().map(Arc::new);
        let poll = poller.clone();
        std::thread::Builder::new().name("lumen-room".into()).spawn(move || run_once(url, cookie, recv, send, waker, poll)).ok()?;
        Some(Self { events, out, poller })
    }

    fn enqueue(&self, out: Out) {
        let _ = self.out.send(out);
        if let Some(p) = &self.poller {
            let _ = p.notify();
        }
    }

    pub fn send(&self, data: serde_json::Value) {
        self.enqueue(Out::Send(data.to_string()));
    }
}

impl Drop for Connection {
    fn drop(&mut self) {
        self.enqueue(Out::Close);
    }
}
