//! `PlaylistDetail.tsx`: one playlist at `/playlists/:id`, with its
//! Tracks, Collaborators and Settings tabs. State, loads, the queue of
//! track edits and the page's actions live here; the header, panels and
//! dialogs in their own modules.

use std::cell::OnceCell;
use std::collections::HashSet;
use std::rc::Rc;
use std::sync::Arc;

use rune::{Cx, El, Key, KeyEvent, Tx, col};

use crate::api::{ApiResult, Playlist, PlaylistCover, PlaylistTrackEntry, TrackListItem, Visibility, media};
use crate::app::App;
use crate::pages::cache::Resource;
use crate::theme::Theme;
use crate::ui::kit::{error_banner, loading_state};
use crate::ui::icons as i;

use crate::overlays::confirm::{self, Art, ConfirmSpec, Subject};
use crate::overlays::track_menu::MenuQueue;
use crate::player::Queue;
use super::logic::{self, Details, SortKey, error_message, pluralize};
use crate::api::{Collaborator, PlaylistTracks, PlaylistTracksIfChanged, TidalQualityCheck};
use super::edits::pending;
use super::{add_tracks, collaborators, header, settings, tracks, update_playlists};

/// A revisit starts from what the page showed last time.
#[derive(Clone)]
pub struct Cached {
    pub playlist: Playlist,
    pub tracks: Rc<Vec<PlaylistTrackEntry>>,
    pub collabs: Vec<Collaborator>,
    /// Both belong to exactly this server snapshot, never optimistic edits.
    validation: Option<(String, Download)>,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Tab {
    #[default]
    Tracks,
    Collaborators,
    Settings,
}

/// What the last tracks read said about auto-download.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Download {
    pub queued: Option<u32>,
    pub retry_at: Option<String>,
    pub quality: Option<TidalQualityCheck>,
}

/// Each sort has its own queue cache. An open menu can keep this order
/// and its matching rows even if the page re-sorts or replaces them.
#[derive(Clone, Default)]
struct PlayOrder {
    indices: Vec<usize>,
    items: OnceCell<Arc<Vec<TrackListItem>>>,
}

impl PlayOrder {
    fn queue(&self, rows: &[PlaylistTrackEntry]) -> &Arc<Vec<TrackListItem>> {
        self.items.get_or_init(|| Arc::new(self.indices.iter().map(|&i| rows[i].as_track()).collect()))
    }
}

/// One visit to a playlist (`PlaylistDetailView`, keyed on the id).
pub struct Detail {
    pub id: String,
    pub mount: u64,
    /// Deleted, or access lost: nothing cached or listed stands in for it.
    pub gone: bool,
    pub loaded: Option<Playlist>,
    /// The rows; set through [`Detail::set_tracks`], which keeps what's
    /// worked out from them.
    pub tracks: Option<Rc<Vec<PlaylistTrackEntry>>>,
    /// [`Detail::derive`] compares this revision to detect replacement rows.
    tracks_rev: u64,
    /// From the rows: their total length, the header art's track (the
    /// saved order's, so re-sorting doesn't swap the cover), and up to two
    /// distinct contributors (enough to detect any non-owner).
    pub total_ms: u64,
    pub first_cover: Option<TrackListItem>,
    pub adders: Vec<String>,
    /// The Add tracks dialog alone needs a membership index.
    ids: OnceCell<HashSet<String>>,
    /// None until the server has answered, so cached rows don't count as queued.
    pub download: Option<Download>,
    pub collabs: Vec<Collaborator>,
    pub error: Option<String>,
    pub tab: Tab,
    pub sort: SortKey,
    pub sort_asc: bool,
    pub saving_auto: bool,
    pub saving_cover: bool,
    /// Only the newest load may commit.
    pub(super) load_gen: u64,
    /// Whether a full load has committed since the visit began.
    pub(super) full_load_done: bool,
    pub(super) etag: Option<String>,
    /// The auto-download poll's current timer.
    poll: u64,
    pub table: tracks::State,
    /// Rows in play order, and the subset matching the current search.
    order: Rc<PlayOrder>,
    pub shown_idx: Vec<usize>,
    /// A search never changes playback.
    filtered_items: OnceCell<Arc<Vec<TrackListItem>>>,
    /// Indexed by saved position, independent of the display order.
    search_keys: crate::pages::search_keys::SearchKeys,
    search_input: String,
    /// Bumped when `shown_idx` changes (the virtual rows' version).
    pub shown_rev: u64,
    /// The rows' revision and sort `order` was made from, and the search
    /// `shown_*` were.
    sorted_of: Option<(u64, SortKey, bool)>,
    shown_query: String,
    pub settings: settings::State,
    pub collab: collaborators::State,
    pub add: add_tracks::State,
}

impl Detail {
    /// Every tracks response carries the same download state, including
    /// reads after edits and conditional refreshes.
    pub(super) fn snapshot_rows(&mut self, data: PlaylistTracks) -> Vec<PlaylistTrackEntry> {
        self.download = Some(Download {
            queued: data.tidal_queued,
            retry_at: data.tidal_retry_at,
            quality: data.tidal_quality_check,
        });
        data.tracks
    }

    /// A successful conditional read retains the rows, sort, search and
    /// queue. A replacement invalidates the old validator in set_tracks.
    pub(super) fn apply_snapshot(&mut self, snapshot: PlaylistTracksIfChanged) {
        if let Some(data) = snapshot.data {
            let mut rows = self.snapshot_rows(data);
            rows.shrink_to_fit();
            self.set_tracks(Some(rows.into()));
        }
        self.etag = snapshot.etag;
    }

    pub(super) fn quality_check(&self) -> Option<TidalQualityCheck> {
        self.download.as_ref()?.quality
    }

    fn new(id: &str, mount: u64, cached: Option<Rc<Cached>>, listed: Option<&Playlist>) -> Detail {
        let shown = cached.as_ref().map(|c| &c.playlist).or(listed);
        let settings = settings::State::new(shown);
        let rows = cached.as_ref().map(|c| c.tracks.clone());
        let mut d = Detail {
            id: id.to_string(),
            mount,
            gone: false,
            loaded: cached.as_ref().map(|c| c.playlist.clone()),
            tracks: None,
            tracks_rev: 0,
            total_ms: 0,
            first_cover: None,
            adders: Vec::new(),
            ids: OnceCell::new(),
            download: None,
            collabs: cached.map(|c| c.collabs.clone()).unwrap_or_default(),
            error: None,
            tab: Tab::Tracks,
            sort: SortKey::Custom,
            sort_asc: true,
            saving_auto: false,
            saving_cover: false,
            load_gen: 0,
            full_load_done: false,
            etag: None,
            poll: 0,
            table: tracks::State::default(),
            order: Default::default(),
            shown_idx: Vec::new(),
            filtered_items: OnceCell::new(),
            search_keys: Default::default(),
            search_input: String::new(),
            shown_rev: 0,
            sorted_of: None,
            shown_query: String::new(),
            settings,
            collab: collaborators::State::default(),
            add: add_tracks::State::default(),
        };
        d.set_tracks(rows);
        d
    }

    /// The rows from now on (None: not known yet), and what's worked out
    /// from them once rather than each frame.
    pub(super) fn set_tracks(&mut self, rows: Option<Rc<Vec<PlaylistTrackEntry>>>) {
        self.etag = None;
        let list = rows.as_deref().map_or(&[][..], Vec::as_slice);
        self.total_ms = list.iter().map(|r| r.duration_ms).sum();
        self.first_cover = list.iter().find(|t| t.album_id.is_some()).or(list.first()).map(|e| e.as_track());
        self.adders.clear();
        for by in list.iter().filter_map(|t| t.added_by_id.as_deref()) {
            if !self.adders.iter().any(|a| a == by) {
                self.adders.push(by.to_string());
                if self.adders.len() == 2 { break; }
            }
        }
        self.ids.take();
        self.search_keys = Default::default();
        self.tracks = rows;
        self.tracks_rev += 1;
        // The table's indices point into the rows, so redo them now: a view
        // runs between the handler that removed a row and the next frame's
        // `sync`, and stale indices point past the end.
        self.rederive();
    }

    /// The table's sort from now on, shown from the next view on. Picking
    /// the sort it already has changes nothing.
    pub(super) fn set_sort(&mut self, sort: SortKey, asc: bool) {
        if (sort, asc) == (self.sort, self.sort_asc) {
            return;
        }
        self.sort = sort;
        self.sort_asc = asc;
        self.rederive();
    }

    /// Work out what the table shows again now, for the search it shows
    /// (`sync` applies a new search).
    fn rederive(&mut self) {
        let q = std::mem::take(&mut self.shown_query);
        self.derive(q);
    }

    /// Sort the rows for display when they or the sort changed, then filter
    /// them by `q`. Returns whether what the table shows changed.
    fn derive(&mut self, q: String) -> bool {
        let sorted = (self.tracks_rev, self.sort, self.sort_asc);
        let rows = self.tracks.as_deref().map_or(&[][..], Vec::as_slice);
        let reordered = self.sorted_of != Some(sorted);
        if reordered {
            if self.sort != SortKey::Custom && self.sorted_of == Some((self.tracks_rev, self.sort, !self.sort_asc)) {
                // Descending is exactly the reverse, including tied rows.
                let order = Rc::make_mut(&mut self.order);
                order.indices.reverse();
                order.items.take();
            } else {
                let indices = logic::sort_for_display(rows, self.sort, self.sort_asc);
                self.order = Rc::new(PlayOrder { indices, ..Default::default() });
            }
            self.sorted_of = Some(sorted);
        } else if self.shown_query == q {
            return false;
        }
        self.filtered_items.take();
        if q.is_empty() {
            self.shown_idx.clone_from(&self.order.indices);
        } else if !reordered && !self.shown_query.is_empty() && q.starts_with(&self.shown_query) {
            self.shown_idx.retain(|&i| self.search_keys[i].contains(&q));
        } else {
            self.shown_idx.clear();
            if self.search_keys.is_empty() {
                self.search_keys.build(rows, logic::search_key);
            }
            self.shown_idx.extend(self.order.indices.iter().copied().filter(|&i| self.search_keys[i].contains(&q)));
        }
        self.shown_rev = crate::resource::ticket();
        self.shown_query = q;
        true
    }

    pub(super) fn rows(&self) -> &[PlaylistTrackEntry] {
        self.tracks.as_deref().map_or(&[], Vec::as_slice)
    }

    pub(super) fn ids(&self) -> &HashSet<String> {
        self.ids.get_or_init(|| self.rows().iter().map(|e| e.track_id.clone()).collect())
    }

    fn queue(&self) -> &Arc<Vec<TrackListItem>> {
        self.order.queue(self.rows())
    }

    fn shown_items(&self) -> crate::ui::track_select::TrackRows<'_> {
        let cache = if self.shown_query.is_empty() { &self.order.items } else { &self.filtered_items };
        crate::ui::track_select::TrackRows::playlist(self.rows(), &self.shown_idx, cache).versioned(self.shown_rev)
    }
}

/// The table's track list key (its selection).
pub const TRACKS_LIST: &str = "playlist-tracks";

/// The rows the table shows, as queue items (the selection's `Source`).
pub fn shown_source(app: &App) -> crate::ui::track_select::TrackRows<'_> {
    detail(app).map(Detail::shown_items).unwrap_or_default()
}

/// The whole play queue, sorted as the table is.
pub fn queue_source(app: &App) -> Arc<Vec<TrackListItem>> {
    detail(app).map(|d| d.queue().clone()).unwrap_or_default()
}

/// Snapshot at secondary press, never when rendering a row or later when
/// choosing Play. Once converted, the queue alone is enough to keep.
pub(super) fn menu_queue(app: &App) -> MenuQueue {
    let Some(d) = detail(app) else { return MenuQueue::Empty };
    if let Some(items) = d.order.items.get() {
        return MenuQueue::Ready(Queue::new(items.clone()));
    }
    let Some(rows) = d.tracks.clone() else { return MenuQueue::Empty };
    let order = d.order.clone();
    MenuQueue::Deferred(Rc::new(move || Queue::new(order.queue(&rows).clone())))
}

/// Only a change to the input needs a new lowercase query. Row and sort
/// changes have already refreshed the table in their setters.
pub fn sync(app: &mut App) -> bool {
    let pages = &mut app.pages.playlists;
    let Some(d) = &mut pages.detail else { return false };
    let input = pages.fields.search.text.trim();
    if input == d.search_input {
        return false;
    }
    input.clone_into(&mut d.search_input);
    d.derive(input.to_lowercase())
}

type Then = Box<dyn FnOnce(&mut App) + Send>;

// ── access ────────────────────────────────────────────────────────────────

pub fn detail(app: &App) -> Option<&Detail> {
    app.pages.playlists.detail.as_ref()
}

pub fn detail_mut(app: &mut App) -> Option<&mut Detail> {
    app.pages.playlists.detail.as_mut()
}

/// The visit `mount`, if it's still the one open.
pub(super) fn current(app: &mut App, mount: u64) -> Option<&mut Detail> {
    app.pages.playlists.detail.as_mut().filter(|d| d.mount == mount)
}

/// Whether the visit `mount` is still on screen.
pub(super) fn on_screen(app: &App, mount: u64) -> bool {
    app.pages.playlists.detail.as_ref().is_some_and(|d| {
        d.mount == mount && app.location().segment(0) == Some("playlists") && app.location().segment(1) == Some(d.id.as_str())
    })
}

/// The sidebar's row for the open playlist.
pub fn listed<'a>(app: &'a App, d: &Detail) -> Option<&'a Playlist> {
    if d.gone {
        return None;
    }
    app.playlists.data.as_ref()?.iter().find(|p| p.id == d.id)
}

/// What the page shows: the loaded playlist, else the sidebar's row.
pub fn playlist<'a>(app: &'a App, d: &'a Detail) -> Option<&'a Playlist> {
    d.loaded.as_ref().or_else(|| listed(app, d))
}

/// Whether the collaborator list exists, whatever the viewer's account role.
fn shows_collaborators(p: &Playlist) -> bool {
    logic::permissions(Some(p), None).can_see_collaborators
}

/// The same pick as the header art and the server's list: the first track
/// with an album, else the first.
pub(super) fn cover_for(entries: &[PlaylistTrackEntry]) -> Option<PlaylistCover> {
    let e = entries.iter().find(|t| t.album_id.is_some()).or(entries.first())?;
    Some(PlaylistCover {
        track_id: e.db_track_id.clone().unwrap_or_else(|| e.track_id.clone()),
        album_id: e.album_id.clone(),
        cover_url: e.cover_url.clone(),
    })
}

fn same_listing(row: &Playlist, p: &Playlist, cover: &Option<PlaylistCover>) -> bool {
    row.name == p.name
        && row.description.as_deref().unwrap_or("") == p.description.as_deref().unwrap_or("")
        && row.visibility == p.visibility
        && row.custom_cover == p.custom_cover
        && row.tidal_auto_download.unwrap_or(false) == p.tidal_auto_download.unwrap_or(false)
        && row.cover.as_ref().map(|c| (&c.track_id, &c.album_id, &c.cover_url))
            == cover.as_ref().map(|c| (&c.track_id, &c.album_id, &c.cover_url))
}

pub(super) fn write_cache(app: &mut App) {
    let Some(d) = detail(app) else { return };
    if let (Some(p), Some(t)) = (&d.loaded, &d.tracks) {
        let validation = d.etag.clone().zip(d.download.clone());
        let entry = Cached { playlist: p.clone(), tracks: t.clone(), collabs: d.collabs.clone(), validation };
        app.pages.cache.insert(format!("playlist:{}", d.id), Resource::Playlist(Rc::new(entry)));
    }
}

/// `invalidateLoads`: loads out now no longer commit.
pub(super) fn invalidate_loads(app: &mut App) {
    if let Some(d) = detail_mut(app) {
        d.load_gen += 1;
        d.etag = None;
    }
}

// ── loading ───────────────────────────────────────────────────────────────

/// A fresh visit, seeded from the cache or the sidebar's row.
pub fn enter(app: &mut App, id: &str) {
    // A session change discards every page. Even the first visit by the
    // next account must reject callbacks for the previous account.
    let mount = crate::resource::ticket();
    let cached = match app.pages.cache.get(&format!("playlist:{id}")) {
        Some(Resource::Playlist(p)) => Some(p),
        _ => None,
    };
    let listed = app.playlists.data.as_ref().and_then(|l| l.iter().find(|p| p.id == id));
    let validation = cached.as_ref().and_then(|c| c.validation.clone());
    let d = Detail::new(id, mount, cached, listed);
    let fields = &mut app.pages.playlists.fields;
    *fields = super::Fields::default();
    settings::sync_fields(&d, fields);
    app.pages.playlists.detail = Some(d);
    // A new visit is a new table: nothing selected.
    crate::ui::track_select::clear(app, TRACKS_LIST);
    sync(app);
    load_if_changed(app, None, validation);
}

/// Load the playlist, its rows and (when it has them) its collaborators.
/// `then` runs once it settles, whether or not a newer load overtook it.
pub fn load(app: &mut App, then: Option<Then>) {
    // An edit can finish after navigation. Refresh the sidebar without
    // bringing the closed playlist's entire track list back into memory.
    if detail(app).is_none() {
        if app.me().is_some() {
            app.load_playlists();
        }
        return;
    }
    let validation = detail(app).and_then(|d| d.etag.clone().zip(d.download.clone()));
    load_if_changed(app, then, validation);
}

fn load_if_changed(app: &mut App, then: Option<Then>, validation: Option<(String, Download)>) {
    let (etag, saved_download) = validation.unzip();
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    let Some(d) = detail(app) else { return };
    // Fetch collaborators alongside when the row we have says the tab exists.
    let early = listed(app, d).is_some_and(shows_collaborators);
    let d = detail_mut(app).unwrap();
    // A timer armed against the old snapshot must not race a conditional
    // load and replace the rows its validator belongs to.
    d.poll += 1;
    d.load_gen += 1;
    let (id, mount, seq) = (d.id.clone(), d.mount, d.load_gen);
    app.net.run(
        move || {
            let (p, t, first) = std::thread::scope(|s| {
                let p = s.spawn(|| crate::api::playlists::get_playlist(&client, &id));
                let t = s.spawn(|| crate::api::playlists::list_playlist_tracks_if_changed(&client, &id, etag.as_deref()));
                let c = early.then(|| s.spawn(|| crate::api::playlists::list_collaborators(&client, &id).ok()));
                (
                    p.join().expect("playlist fetch panicked"),
                    t.join().expect("playlist tracks fetch panicked"),
                    c.map(|h| h.join().expect("collaborators fetch panicked")),
                )
            });
            // None: that request failed, so keep what's shown.
            let collabs = match &p {
                Ok(p) if shows_collaborators(p) => first.unwrap_or_else(|| crate::api::playlists::list_collaborators(&client, &id).ok()),
                Ok(_) => Some(Vec::new()),
                Err(_) => None,
            };
            (p.and_then(|p| t.map(|t| (p, t))), collabs)
        },
        move |app, (result, collabs)| {
            loaded(app, mount, seq, result, collabs, saved_download);
            if let Some(f) = then
                && current(app, mount).is_some()
            {
                f(app);
            }
        },
    );
}

fn loaded(
    app: &mut App,
    mount: u64,
    seq: u64,
    result: ApiResult<(Playlist, PlaylistTracksIfChanged)>,
    collabs: Option<Vec<Collaborator>>,
    saved_download: Option<Download>,
) {
    let busy = pending(app, mount) > 0;
    let pages = &mut app.pages.playlists;
    let Some(d) = pages.detail.as_mut().filter(|d| d.mount == mount) else { return };
    if d.load_gen != seq {
        return;
    }
    match result {
        Ok((p, t)) => {
            d.full_load_done = true;
            d.loaded = Some(p.clone());
            if !busy {
                if t.data.is_none() {
                    // A revisit doesn't show cached download progress until
                    // the server confirms the whole snapshot is current.
                    d.download = saved_download;
                }
                d.apply_snapshot(t);
            }
            let cover = cover_for(d.rows());
            if let Some(c) = collabs {
                d.collabs = c;
            }
            d.error = None;
            settings::sync(d, &mut pages.fields);
            // Keep the sidebar's row in step without refetching the list.
            let d = detail(app).unwrap();
            if let Some(row) = listed(app, d)
                && !same_listing(row, &p, &cover)
            {
                let mut fresh = p.clone();
                fresh.owner_name = p.owner_name.clone().or_else(|| row.owner_name.clone());
                fresh.effective_role = p.effective_role.or(row.effective_role);
                fresh.tidal_auto_download = p.tidal_auto_download.or(row.tidal_auto_download);
                fresh.contains_track = p.contains_track.or(row.contains_track);
                fresh.cover = cover;
                update_playlists(app, |rows| {
                    if let Some(r) = rows.iter_mut().find(|r| r.id == fresh.id) {
                        *r = fresh;
                    }
                });
            }
            write_cache(app);
            arm_poll(app);
        }
        Err(e) if e.status == 404 => {
            let id = d.id.clone();
            d.gone = true;
            d.loaded = None;
            d.set_tracks(None);
            d.error = Some("This playlist was deleted, or you no longer have access to it.".into());
            app.pages.cache.remove(&format!("playlist:{id}"));
            // Take it out of the sidebar too.
            app.load_playlists();
        }
        Err(e) => {
            d.error = Some(error_message(&e, "Failed to load playlist."));
            arm_poll(app);
        }
    }
}

/// After a failed action: reload anyway (it may have overtaken a load),
/// then report the action's error, which the reload would otherwise clear.
fn fail_action(app: &mut App, message: String, after: impl FnOnce(&mut Detail) + Send + 'static) {
    load(
        app,
        Some(Box::new(move |app: &mut App| {
            if let Some(d) = detail_mut(app) {
                d.error = Some(message);
                after(d);
            }
        })),
    );
}

// ── auto-download polling ─────────────────────────────────────────────────

/// While auto-download is on, look at the rows again every 20 s while some
/// are queued, or once a failed download's retry is due. Any change to the
/// rows restarts the timer.
pub(super) fn arm_poll(app: &mut App) {
    let Some(d) = detail(app) else { return };
    let auto = playlist(app, d).is_some_and(|p| p.tidal_auto_download == Some(true));
    let delay = match (&d.download, &d.tracks) {
        (Some(dl), Some(rows)) if auto => {
            logic::auto_download_refetch_ms(rows, dl.queued, dl.retry_at.as_deref(), dl.quality, logic::now_ms())
        }
        _ => None,
    };
    let d = detail_mut(app).unwrap();
    d.poll += 1;
    let (mount, token) = (d.mount, d.poll);
    let Some(ms) = delay else { return };
    if app.net.is_sync() {
        return;
    }
    app.net.after(std::time::Duration::from_millis(ms), move |app| refresh(app, mount, token));
}

fn refresh(app: &mut App, mount: u64, token: u64) {
    let busy = pending(app, mount) > 0;
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    if !on_screen(app, mount) {
        return;
    }
    let Some(d) = current(app, mount) else { return };
    if d.poll != token {
        return;
    }
    if busy {
        arm_poll(app);
        return;
    }
    let (id, etag, seq) = (d.id.clone(), d.etag.clone(), d.load_gen);
    app.net.run(
        move || crate::api::playlists::list_playlist_tracks_if_changed(&client, &id, etag.as_deref()),
        move |app, result| {
            let Some(d) = current(app, mount) else { return };
            if d.poll != token {
                return;
            }
            if let Ok(r) = result
                && seq == d.load_gen
            {
                let changed = r.data.is_some() || d.etag != r.etag;
                d.apply_snapshot(r);
                if changed {
                    write_cache(app);
                }
            }
            arm_poll(app);
        },
    );
}

// ── actions ───────────────────────────────────────────────────────────────

pub fn set_tab(app: &mut App, tab: Tab) {
    if let Some(d) = detail_mut(app) {
        d.tab = tab;
    }
}

pub(super) fn set_sort(app: &mut App, value: &str) {
    if let Some(d) = detail_mut(app) {
        let next = logic::parse_sort(value);
        let asc = if next != d.sort { next.default_asc() } else { d.sort_asc };
        d.set_sort(next, asc);
    }
}

/// Admin: save this playlist's TIDAL tracks to the library.
pub fn toggle_auto_download(app: &mut App) {
    let Some(d) = detail(app) else { return };
    if d.saving_auto || d.settings.starting_check() {
        return;
    }
    let mount = d.mount;
    let next = !playlist(app, d).is_some_and(|p| p.tidal_auto_download == Some(true));
    let id = d.id.clone();
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    invalidate_loads(app);
    detail_mut(app).unwrap().saving_auto = true;
    app.net.run(
        move || crate::api::playlists::set_tidal_auto_download(&client, &id, next),
        move |app, result| {
            if !on_screen(app, mount) {
                return;
            }
            match result {
                Ok(()) => {
                    let d = detail_mut(app).unwrap();
                    d.saving_auto = false;
                    if let Some(p) = d.loaded.as_mut() {
                        p.tidal_auto_download = Some(next);
                    }
                    if !next {
                        d.settings.reset_check();
                        d.download = None;
                    }
                    // The load this may have overtaken still has to happen.
                    load(app, None);
                }
                Err(e) => fail_action(app, error_message(&e, "Failed to update TIDAL auto-download."), |d| d.saving_auto = false),
            }
        },
    );
}

/// Save the text details; `done` hears the outcome once the page has
/// reloaded (or the error to show).
pub fn save_details(app: &mut App, details: Details, done: impl FnOnce(&mut App, Result<(), String>) + Send + 'static) {
    let Some(d) = detail(app) else { return };
    let id = d.id.clone();
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    invalidate_loads(app);
    let sent = details.clone();
    app.net.run(
        move || crate::api::playlists::update_playlist(&client, &id, &sent.name, &sent.description, sent.visibility),
        move |app, result| match result {
            Err(e) => {
                load(app, None);
                done(app, Err(error_message(&e, "Failed to save.")));
            }
            Ok(()) => {
                if let Some(p) = detail_mut(app).and_then(|d| d.loaded.as_mut()) {
                    p.name = details.name.clone();
                    p.description = Some(details.description.clone());
                    p.visibility = details.visibility;
                }
                load(app, Some(Box::new(move |app: &mut App| done(app, Ok(())))));
            }
        },
    );
}

/// The file picker for a new cover (from the header art or Settings).
pub fn pick_cover(app: &mut App, tx: &mut Tx) {
    if detail(app).is_none_or(|d| d.saving_cover) {
        return;
    }
    let options = rune::FileDialogOptions { title: "Choose cover image".into(), ..Default::default() }
        .filter("Images", &["jpg", "jpeg", "png", "webp"]);
    tx.open_file(options, |app: &mut App, result, _tx| {
        if let Ok(Some(path)) = result {
            cover_file(app, path);
        }
    });
}

fn cover_file(app: &mut App, path: std::path::PathBuf) {
    let size = std::fs::metadata(&path).ok().map(|m| m.len());
    if let Some(message) = logic::cover_size_error(size) {
        if let Some(d) = detail_mut(app) {
            d.error = Some(message.into());
        }
        return;
    }
    change_cover(app, Some(path), "Couldn't use that image.");
}

pub fn remove_cover(app: &mut App) {
    change_cover(app, None, "Failed to remove the cover.");
}

/// Cover changes apply at once, like the TIDAL switch.
fn change_cover(app: &mut App, image: Option<std::path::PathBuf>, fallback: &'static str) {
    let Some(d) = detail(app) else { return };
    if d.saving_cover {
        return;
    }
    let id = d.id.clone();
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    invalidate_loads(app);
    detail_mut(app).unwrap().saving_cover = true;
    app.net.run(
        move || match &image {
            Some(path) => crate::api::upload::set_playlist_cover(&client, &id, path),
            None => crate::api::playlists::remove_playlist_cover(&client, &id),
        },
        move |app, result| match result {
            Ok(updated) => {
                if let Some(d) = detail_mut(app) {
                    d.saving_cover = false;
                    if let Some(p) = d.loaded.as_mut() {
                        p.custom_cover = updated.custom_cover;
                    }
                }
                // Also brings the sidebar row and cards up to date.
                load(app, None);
            }
            Err(e) => fail_action(app, error_message(&e, fallback), |d| d.saving_cover = false),
        },
    );
}

/// The owner renames from the title: it opens Settings on the name field.
pub fn open_settings_on_name(app: &mut App) {
    if let Some(d) = detail_mut(app) {
        d.tab = Tab::Settings;
        let name = &mut app.pages.playlists.fields.name;
        name.focused = true;
        name.anchor = 0;
        name.focus = name.text.len();
    }
}

/// Gone from the sidebar, the Playlists page and the cache before landing
/// there, rather than whenever a refetch succeeds.
pub fn leave_playlist(app: &mut App) {
    invalidate_loads(app);
    let Some(id) = detail(app).map(|d| d.id.clone()) else { return };
    app.pages.cache.remove(&format!("playlist:{id}"));
    update_playlists(app, |rows| rows.retain(|p| p.id != id));
    app.navigate_replace(crate::route::Location::parse("/playlists"));
}

/// The playlist as the delete and leave confirmations show it.
pub fn subject(app: &App) -> Option<Subject> {
    let d = detail(app)?;
    let p = playlist(app, d)?;
    let cover = match p.custom_cover.as_deref().filter(|v| !v.is_empty()) {
        Some(v) => Some(media::playlist_cover_path(&p.id, v, Some(96))),
        None => d.first_cover.as_ref().map(|t| t.cover_at(Some(96))),
    };
    let detail: Vec<String> =
        d.tracks.as_ref().map(|t| pluralize(t.len(), "track")).into_iter().chain([logic::subtitle(p)]).collect();
    Some(Subject { art: Art::Cover { url: cover, label: p.name.clone() }, name: p.name.clone(), detail: Some(detail.join(" · ")) })
}

pub fn delete(app: &mut App) {
    let Some(d) = detail(app) else { return };
    let Some(p) = playlist(app, d) else { return };
    let message = if p.visibility == Visibility::Collaborative {
        "Its collaborators lose it too. Its tracks stay in your library."
    } else {
        "Its tracks stay in your library."
    };
    let spec = ConfirmSpec::new("Delete this playlist?", message, "Delete").maybe_subject(subject(app)).icon(&i::TRASH_2);
    let id = d.id.clone();
    confirm::ask(app, spec, move |app, yes| {
        if !yes {
            return;
        }
        let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
        app.net.run(
            move || crate::api::playlists::delete_playlist(&client, &id),
            |app, result| match result {
                Ok(()) => leave_playlist(app),
                Err(e) => {
                    if let Some(d) = detail_mut(app) {
                        d.error = Some(error_message(&e, "Failed to delete."));
                    }
                }
            },
        );
    });
}

/// `mod+f`: the Tracks tab with its search focused and selected.
pub fn on_key(app: &mut App, ev: &KeyEvent, _tx: &mut Tx) -> bool {
    let is_f = matches!(&ev.key, Key::Command(c) if c.eq_ignore_ascii_case(&'f'));
    if !is_f || ev.mods.shift || ev.mods.alt {
        return false;
    }
    if !app.history.current().path.starts_with("/playlists/") {
        return false;
    }
    let Some(d) = detail_mut(app) else { return false };
    d.tab = Tab::Tracks;
    let search = &mut app.pages.playlists.fields.search;
    search.focused = true;
    search.anchor = 0;
    search.focus = search.text.len();
    true
}

// ── view ──────────────────────────────────────────────────────────────────

/// The page's content width (inside `.view`'s padding). On the Tracks tab
/// the head is the table's first virtual row, gone once it scrolls out of
/// the rows built, so the page measures it: the scroller's child, there
/// whichever rows are built (`playlist-view` on the other tabs).
pub fn content_width(t: &Theme, cx: &mut Cx<App>) -> f32 {
    cx.layout_size("playlist-page").or_else(|| cx.layout_size("playlist-view")).map_or(956.0, |s| s[0] - 2.0 * t.pad())
}

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    let page = || col().key("playlist-view").w_full().padding(t.pad());
    let Some(d) = detail(app) else { return page().child(loading_state(t, "Loading…")) };
    let shown = playlist(app, d);
    // With nothing to show, the error is the page; otherwise it sits under the header.
    if let Some(e) = &d.error
        && (d.gone || shown.is_none())
    {
        return page().child(error_banner(t, e));
    }
    let Some(p) = shown else { return page().child(loading_state(t, "Loading…")) };
    let perms = logic::permissions(Some(p), app.me());
    let has_settings = perms.can_edit_details || perms.can_toggle_tidal_auto_download;
    let auto = p.tidal_auto_download == Some(true);
    let queued = d.download.as_ref().zip(d.tracks.as_ref()).map(|(dl, rows)| logic::tidal_queued(rows, dl.queued));
    // The page's head; on the Tracks tab the table's rows follow it as the
    // content's virtual rows.
    let mut col_ = col().w_full().gap(18.0).child(header::view(
        app,
        t,
        cx,
        header::Props {
            playlist: p,
            perms,
            tracks: d.tracks.as_deref().map(Vec::as_slice),
            total_ms: d.total_ms,
            first_cover: d.first_cover.as_ref(),
            queued: if auto { queued } else { None },
            saving_cover: d.saving_cover,
        },
    ));
    if let Some(e) = &d.error {
        col_ = col_.child(error_banner(t, e));
    }
    col_ = col_.child(super::toolbar::toolbar(app, t, d, perms.can_see_collaborators, has_settings));
    // Collaborators land with the tracks, so both tabs wait on them.
    if d.tab != Tab::Settings && d.tracks.is_none() && d.error.is_none() {
        col_ = col_.child(loading_state(t, "Loading…"));
    }
    match d.tab {
        Tab::Tracks if d.tracks.is_some() => return tracks::page(app, t, cx, d, p, &perms, col_),
        Tab::Collaborators if d.tracks.is_some() => col_ = col_.child(collaborators::view(app, t, d, &perms)),
        Tab::Settings if has_settings => {
            col_ = col_.child(settings::view(app, t, d, p, &perms, auto, queued.unwrap_or(0)));
        }
        _ => {}
    }
    page().child(col_)
}

#[cfg(test)]
mod tests;

#[cfg(test)]
mod bench;
