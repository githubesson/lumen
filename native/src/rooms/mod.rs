//! `core/src/player/listening-room.ts`. Only the host publishes transport
//! changes. Guests resolve every song with their own session and follow the
//! host's clock, keeping local volume and interruptions local.

mod socket;
mod view;

use std::time::{Duration, Instant};

use rune::{TextEdit, Tx};
use serde::Deserialize;
use serde_json::{Value, json};

use crate::api::{TrackDetail, TrackListItem, library};
use crate::app::App;
use crate::player::Player;
use crate::player::activity::socket::SocketEvent;
use crate::ui::flash::Flag;

use self::socket::Connection;
pub use view::{button, button_title, view};

const HEARTBEAT: Duration = Duration::from_secs(3);
const TIMEOUT: Duration = Duration::from_secs(15);
const SEEK_INTERVAL: Duration = Duration::from_millis(80);
const CONNECTION_ERROR: &str = "Could not connect to the room.";
const UNAVAILABLE: &str = "This track is unavailable. Try catching up or wait for the next one.";

#[derive(Default)]
pub struct Rooms {
    pub open: bool,
    input: TextEdit,
    copied: Flag,
    error: Option<&'static str>,
    session: Option<Session>,
    /// Switches rooms, reconnects and changes of track all retire outstanding reads.
    generation: u64,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Role {
    Host,
    Guest,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Status {
    Connecting,
    Connected,
    Reconnecting,
}

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase")]
struct Snapshot {
    code: String,
    secret: Option<String>,
    host_online: bool,
    count: usize,
    track_id: String,
    position: f64,
    playing: bool,
}

struct Session {
    role: Role,
    status: Status,
    state: Snapshot,
    received: Instant,
    connection: Option<Connection>,
    retry: Option<Instant>,
    attempts: u32,
    published: Option<Publication>,
    loaded: Option<TrackListItem>,
    paused_locally: bool,
    was_playing: bool,
}

struct Publication {
    track_id: String,
    position: f64,
    playing: bool,
    at: Instant,
}

impl Session {
    fn new(role: Role, code: String, now: Instant) -> Self {
        Self {
            role,
            status: Status::Connecting,
            state: Snapshot { code, ..Default::default() },
            received: now,
            connection: None,
            retry: None,
            attempts: 0,
            published: None,
            loaded: None,
            paused_locally: false,
            was_playing: false,
        }
    }

    fn hello(&self) -> Value {
        match (self.role, &self.state.secret) {
            (Role::Guest, _) => json!({"type": "join", "code": self.state.code}),
            (Role::Host, Some(secret)) => json!({"type": "restore", "code": self.state.code, "secret": secret}),
            (Role::Host, None) => json!({"type": "create"}),
        }
    }

    fn send(&self, data: Value) {
        if let Some(connection) = &self.connection {
            connection.send(data);
        }
    }

    /// The engine clock (not the rounded time shown in the player bar) also
    /// catches seeks from media keys and other playback devices.
    fn publish(&mut self, player: &Player, now: Instant) -> Instant {
        let id = player.current().filter(|t| t.owned != Some(true)).map_or("", |t| t.id.as_str());
        let playing = !id.is_empty() && player.playing;
        let position = if id.is_empty() { 0.0 } else { player.room_position().max(0.0) };
        if let Some(last) = &self.published
            && last.track_id == id
            && last.playing == playing
        {
            let elapsed = now.saturating_duration_since(last.at);
            let expected = last.position + if playing { elapsed.as_secs_f64() } else { 0.0 };
            if (position - expected).abs() < 0.12 && elapsed < HEARTBEAT {
                return last.at + HEARTBEAT;
            }
            if elapsed < SEEK_INTERVAL {
                return last.at + SEEK_INTERVAL;
            }
        }
        self.send(json!({"type": "update", "trackId": id, "playing": playing, "position": position}));
        self.published = Some(Publication { track_id: id.into(), position, playing, at: now });
        now + HEARTBEAT
    }
}

pub fn open(app: &mut App) {
    app.rooms.open = true;
}

pub fn close(app: &mut App) {
    app.rooms.open = false;
    app.rooms.input = TextEdit::default();
    app.rooms.copied.clear();
}

pub fn reset(app: &mut App) {
    leave(app);
    close(app);
}

fn leave(app: &mut App) {
    let interrupted = app.rooms.session.as_ref().is_some_and(|s| s.role == Role::Host && s.status == Status::Reconnecting);
    stop(app, interrupted.then_some("The room closes 45 seconds after the server detects the disconnect."));
}

fn stop(app: &mut App, error: Option<&'static str>) {
    if let Some(room) = app.rooms.session.take() {
        if room.role == Role::Guest {
            app.player.set_following_room(false);
        }
        if room.status == Status::Connected {
            room.send(json!({"type":"leave"}));
            if room.role == Role::Guest && app.player.target_device().is_none() {
                app.player.pause();
            }
        }
        app.rooms.input = TextEdit::default();
    }
    app.rooms.generation += 1;
    app.rooms.copied.clear();
    app.rooms.error = error;
}

fn normalize(raw: &str) -> Option<String> {
    let code: String = raw.chars().filter(|&c| !c.is_whitespace() && c != '-').collect::<String>().to_uppercase();
    (code.len() == 8 && code.bytes().all(|c| c.is_ascii_uppercase() || (b'2'..=b'7').contains(&c))).then_some(code)
}

fn start(app: &mut App, role: Role) {
    if app.rooms.session.is_some() {
        return;
    }
    if app.player.target_device().is_some() {
        app.rooms.error = Some("Switch playback to this device first.");
        return;
    }
    let code = match role {
        Role::Host => String::new(),
        Role::Guest => match normalize(&app.rooms.input.text) {
            Some(code) => code,
            None => {
                app.rooms.error = Some("Enter the 8-character room code.");
                return;
            }
        },
    };
    let now = Instant::now();
    app.rooms.error = None;
    app.rooms.session = Some(Session::new(role, code, now));
    connect(app, now);
}

fn connect(app: &mut App, now: Instant) {
    let Some(room) = app.rooms.session.as_mut() else { return };
    room.received = now;
    room.retry = None;
    room.connection = app.client.as_ref().and_then(|c| Connection::start(c, app.waker.clone()));
    if room.connection.is_none() {
        stop(app, Some(CONNECTION_ERROR));
    }
}

fn disconnected(app: &mut App, now: Instant) {
    let Some(room) = app.rooms.session.as_mut() else { return };
    room.connection = None;
    if room.status == Status::Connecting || room.attempts >= 8 {
        stop(app, Some(CONNECTION_ERROR));
        return;
    }
    app.rooms.generation += 1;
    room.status = Status::Reconnecting;
    room.state.host_online = false;
    room.state.track_id.clear();
    room.loaded = None;
    room.published = None;
    room.was_playing = false;
    if room.role == Role::Guest && app.player.target_device().is_none() {
        app.player.pause();
    }
    room.retry = Some(now + Duration::from_millis((500 << room.attempts).min(8000)));
    room.attempts += 1;
}

fn receive(app: &mut App, message: &str, now: Instant) {
    let Ok(data) = serde_json::from_str::<Value>(message) else {
        return stop(app, Some("Unexpected room response."));
    };
    match data["type"].as_str() {
        Some("ended") => return stop(app, Some("The host ended the room.")),
        Some("unauthorized") => return stop(app, Some("Sign in again to listen together.")),
        Some("state") => {}
        Some("unavailable") => {
            let message = match app
                .rooms
                .session
                .as_ref()
                .map(|room| (room.role, room.state.secret.is_some()))
            {
                Some((Role::Host, true)) => {
                    "Couldn’t reconnect to your room. Start a new room to keep listening together."
                }
                Some((Role::Host, false)) => {
                    "Couldn’t start a room. End another room or try again later."
                }
                _ => "Room unavailable. Check the code or ask the host for a new one.",
            };
            return stop(app, Some(message));
        }
        _ => return stop(app, Some("Unexpected room response.")),
    }
    let Ok(state) = serde_json::from_value::<Snapshot>(data) else {
        return stop(app, Some("Unexpected room response."));
    };
    let Some(room) = app.rooms.session.as_mut() else { return };
    let changed = room.status != Status::Connected || room.state.track_id != state.track_id;
    room.received = now;
    room.attempts = 0;
    room.status = Status::Connected;
    room.state = state;
    if room.role == Role::Guest {
        app.player.set_following_room(true);
        if changed {
            room.loaded = None;
            room.was_playing = false;
            app.rooms.error = None;
            app.player.pause();
            load(app);
        } else {
            align(app, now, false);
        }
    }
}

fn list_item(detail: TrackDetail) -> TrackListItem {
    TrackListItem {
        artist: Some(crate::core::track::display_artists(&detail.artists)),
        id: detail.id,
        title: detail.title,
        db_track_id: detail.db_track_id,
        source: Some(detail.source),
        source_id: detail.source_id,
        source_album_id: detail.source_album_id,
        album_id: detail.album_id,
        album_title: detail.album_title,
        track_no: detail.track_no,
        duration_ms: detail.duration_ms,
        favorited: Some(detail.favorited),
        has_cover: Some(detail.has_cover),
        cover_url: detail.cover_url,
        owned: detail.owned,
        unavailable: detail.unavailable,
        aka: None,
    }
}

/// A host only supplies a reference. Resolve it as this guest, including
/// the local copy of a TIDAL track where this server has one.
fn load(app: &mut App) {
    app.rooms.generation += 1;
    let generation = app.rooms.generation;
    let Some(room) = app.rooms.session.as_ref() else { return };
    if room.state.track_id.is_empty() {
        return;
    }
    let Some(client) = app.client.clone() else { return };
    let id = room.state.track_id.clone();
    app.net.run(
        move || library::get_track(&client, &id),
        move |app, result| {
            if generation != app.rooms.generation || app.player.target_device().is_some() {
                return;
            }
            let Some(room) = app.rooms.session.as_mut() else { return };
            let Some(detail) = result.ok().filter(|t| t.unavailable != Some(true)) else {
                app.rooms.error = Some(UNAVAILABLE);
                return;
            };
            room.loaded = Some(list_item(detail));
            align(app, Instant::now(), false);
        },
    );
}

fn align(app: &mut App, now: Instant, force: bool) {
    let Some(room) = &mut app.rooms.session else { return };
    let Some(track) = &room.loaded else { return };
    let player = &mut app.player;
    if room.paused_locally || player.target_device().is_some() {
        return;
    }
    let replace = player.current().is_none_or(|t| t.id != track.id) || player.queue.len() != 1;
    if (replace || (force && player.error.is_some())) && !player.load_room_track(track) {
        app.rooms.error = Some("This track cannot be played here.");
        return;
    }
    app.rooms.error = None;
    let position = room.state.position + if room.state.playing { now.saturating_duration_since(room.received).as_secs_f64() } else { 0.0 };
    let playing = room.state.playing && !player.duration.is_some_and(|d| d > 0.0 && position >= d);
    if force || (player.room_position() - position).abs() > if playing { 0.6 } else { 0.1 } {
        player.seek(position.max(0.0));
    }
    if !playing && player.playing {
        player.pause();
    } else if playing && !player.playing {
        if !force && player.error.is_some() {
            app.rooms.error = Some("Playback failed. Try catching up.");
        } else {
            player.resume();
        }
    }
    room.was_playing = player.playing;
}

fn resync(app: &mut App) {
    let Some(room) = &mut app.rooms.session else { return };
    if room.role != Role::Guest || room.state.track_id.is_empty() {
        return;
    }
    room.paused_locally = false;
    app.rooms.error = None;
    if room.loaded.is_some() {
        align(app, Instant::now(), true);
    } else {
        load(app);
    }
}

/// Called after player::poll. A local pause (including a headphone
/// disconnect) holds across host updates until the user chooses to resume.
fn observe_guest(app: &mut App) -> bool {
    let Some(room) = &mut app.rooms.session else { return false };
    if room.role != Role::Guest || room.status != Status::Connected || room.loaded.is_none() {
        return false;
    }
    let player = &app.player;
    let before = std::mem::replace(&mut room.was_playing, player.playing);
    if before
        && !player.playing
        && room.state.playing
        && player.error.is_none()
        && !player.local_queue_ended()
        && player.duration.is_none_or(|d| player.position < d - 0.1)
    {
        room.paused_locally = true;
        return true;
    }
    if !before && player.playing && room.paused_locally {
        resync(app);
        return true;
    }
    false
}

fn step(app: &mut App, now: Instant) -> (bool, Option<Instant>) {
    if app.rooms.session.is_none() {
        return (false, None);
    }
    if app.player.target_device().is_some() || app.me().is_none_or(|me| me.must_reset_password) {
        leave(app);
        return (true, None);
    }
    let mut dirty = observe_guest(app);
    while let Some(room) = &app.rooms.session {
        let Some(connection) = &room.connection else { break };
        match connection.events.try_recv() {
            Ok(SocketEvent::Open) => room.send(room.hello()),
            Ok(SocketEvent::Message(data)) => receive(app, &data, now),
            Ok(SocketEvent::Closed) | Err(std::sync::mpsc::TryRecvError::Disconnected) => disconnected(app, now),
            Err(std::sync::mpsc::TryRecvError::Empty) => break,
        }
        dirty = true;
    }
    let Some(room) = &mut app.rooms.session else { return (true, None) };
    if let Some(at) = room.retry {
        if now < at {
            return (dirty, Some(at));
        }
        connect(app, now);
        return (true, Some(now + TIMEOUT));
    }
    let deadline = room.received + TIMEOUT;
    if now >= deadline && (room.status != Status::Connected || room.state.host_online) {
        disconnected(app, now);
        return (true, app.rooms.session.as_ref().and_then(|r| r.retry));
    }
    if room.status == Status::Connected && room.role == Role::Host {
        return (dirty, Some(room.publish(&app.player, now).min(deadline)));
    }
    (dirty, (deadline > now).then_some(deadline))
}

pub fn poll(app: &mut App, tx: &mut Tx) -> bool {
    let now = Instant::now();
    let (dirty, next) = step(app, now);
    if let Some(next) = next {
        tx.wake_after(next.saturating_duration_since(now));
    }
    dirty
}

#[cfg(test)]
mod tests;
