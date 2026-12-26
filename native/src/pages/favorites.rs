//! `Favorites.tsx`, at `/favorites`, with the favourites store
//! (`core/src/favorites/favorites-core.tsx`): which tracks are hearted, the
//! list in favourited order, and the heart's optimistic toggle.

use std::collections::{HashMap, HashSet};
use std::sync::{Arc, Weak};

use rune::{Cx, El, col};

use crate::api::{Client, TrackListItem};
use crate::api::favorites::{favorite, list_favorites, unfavorite};
use crate::app::App;
use crate::route::Location;
use crate::theme::Theme;
use crate::ui::blocks::{ListHeader, list_page_header, meta_line};
use crate::ui::kit::{empty_state, error_banner};
use crate::ui::track_list::TrackList;
use crate::ui::track_select::TrackRows;
use crate::ui::icons as i;

/// A validator belongs to exactly one server snapshot. A weak reference
/// neither keeps the list alive nor follows a replacement or Arc::make_mut.
struct Validation {
    rows: Weak<Vec<TrackListItem>>,
    session: Client,
    tag: String,
}

/// A single ordered list serves Home, Favorites and the player. A mutation
/// only copies it if an older snapshot is still playing or open in a menu.
#[derive(Default)]
pub struct State {
    pub tracks: Arc<Vec<TrackListItem>>,
    pub loaded: bool,
    pub loading: bool,
    pub error: Option<String>,
    /// Token and previous heart state, per in-flight toggle.
    pending: HashMap<String, (u64, bool)>,
    /// Removed rows and their positions before optimistic changes. Keep
    /// these in order so overlapping failures can roll back in either order.
    removed: Vec<(usize, TrackListItem)>,
    validation: Option<Validation>,
    /// Stay with pages after an old server, oversized list or slow link.
    paged: bool,
    revision: u64,
    /// Selection can count IDs directly after a deduplicated full read.
    deduplicated: bool,
    serial: u64,
    rows_serial: u64,
    refresh_after_writes: bool,
    rows_after_writes: bool,
}

impl State {
    fn hide(&mut self, id: &str) {
        let Some(index) = self.tracks.iter().position(|t| t.id == id) else { return };
        let row = Arc::make_mut(&mut self.tracks).remove(index);
        self.revision = crate::resource::ticket();
        let mut rank = index;
        let mut at = 0;
        while at < self.removed.len() && self.removed[at].0 <= rank {
            rank += 1;
            at += 1;
        }
        self.removed.insert(at, (rank, row));
    }

    fn restore(&mut self, id: &str) {
        if let Some(at) = self.removed.iter().position(|(_, t)| t.id == id) {
            let (rank, row) = self.removed.remove(at);
            Arc::make_mut(&mut self.tracks).insert(rank - at, row);
            self.revision = crate::resource::ticket();
        }
    }

    /// Keep a refresh from undoing an in-flight toggle. A rows-only
    /// response can also lag behind successful changes to the IDs.
    fn replace(&mut self, mut rows: Vec<TrackListItem>, ids: &HashSet<String>) {
        self.removed.clear();
        let mut rank = 0;
        rows.retain_mut(|row| {
            let shown = ids.contains(&row.id);
            if !shown && self.pending.contains_key(&row.id) {
                self.removed.push((rank, std::mem::take(row)));
                rank += 1;
            } else if shown {
                rank += 1;
            }
            shown
        });
        self.tracks = Arc::new(rows);
        self.deduplicated = true;
        self.revision = crate::resource::ticket();
    }
}

/// `refresh`: reload the list and the hearted ids (at sign-in, on each visit).
pub fn refresh(app: &mut App) {
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    let s = &mut app.pages.favorites;
    let snapshot = Arc::downgrade(&s.tracks);
    let valid = s.validation.as_ref().is_none_or(|v| v.session.session_active() && v.rows.ptr_eq(&snapshot));
    let old = (valid && s.loaded && s.pending.is_empty() && s.tracks.len() == app.pages.favorite_ids.len())
        .then(|| s.tracks.clone());
    let tag = old.as_ref().and(s.validation.as_ref()).map(|v| v.tag.clone());
    let paged = s.paged;
    let serial = crate::resource::ticket();
    s.serial = serial;
    s.rows_serial = serial;
    s.loading = true;
    s.error = None;
    app.net.run(
        move || {
            let read = crate::api::favorites::refresh(&client, old.as_deref().map(Vec::as_slice), tag.as_deref(), paged)?;
            let mut tag = read.etag;
            let rows = read.rows.map(|mut rows| {
                // Inserting a favorite while paging can repeat a row.
                // Deduplicate and build the heart index off the UI thread.
                let mut ids = HashSet::with_capacity(rows.len());
                let count = rows.len();
                rows.retain(|t| ids.insert(t.id.clone()));
                if rows.len() != count { tag = None; }
                (rows, ids)
            });
            Ok::<_, crate::api::ApiError>((rows, tag, client))
        },
        move |app, result| {
            let s = &mut app.pages.favorites;
            if s.serial != serial { return; }
            s.loading = false;
            let Ok((rows, tag, session)) = result else {
                s.error = Some("Could not load favorites.".into());
                return;
            };
            // A completed write may already have left pending while
            // another is still out. The last write will re-read both.
            if !session.session_active() || s.refresh_after_writes { return; }
            s.paged = tag.is_none();
            s.validation = None;
            let validated = match rows {
                None => snapshot,
                Some((rows, mut ids)) => {
                    if s.pending.is_empty() {
                        s.tracks = Arc::new(rows);
                        s.deduplicated = true;
                        s.revision = crate::resource::ticket();
                        s.removed.clear();
                    } else {
                        for (id, &(_, had)) in &s.pending {
                            if had { ids.remove(id); } else { ids.insert(id.clone()); }
                        }
                        s.replace(rows, &ids);
                    }
                    app.pages.favorite_ids = ids;
                    s.loaded = true;
                    Arc::downgrade(&s.tracks)
                }
            };
            if s.pending.is_empty() {
                s.validation = tag.map(|tag| Validation { rows: validated, session, tag });
            }
        },
    );
}

enum Update {
    Newest(Box<TrackListItem>),
    All(Vec<TrackListItem>),
}

/// A single new heart normally needs only the new first row. Fall back to
/// the complete list for overlapping changes, a missing row or a different
/// server order (including a favorite just added on another device).
fn sync_rows(app: &mut App, added: Option<String>, click_revision: u64) {
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    let s = &mut app.pages.favorites;
    let single = s.loaded && !s.loading && s.pending.is_empty() && s.tracks.len() + 1 == app.pages.favorite_ids.len();
    let serial = crate::resource::ticket();
    s.rows_serial = serial;
    app.net.run(
        move || {
            if let Some(id) = added.filter(|_| single) {
                let mut first = crate::api::favorites::newest(&client)?;
                if first.len() == 1 && first[0].id == id {
                    return Ok(Update::Newest(Box::new(first.remove(0))));
                }
            }
            let mut rows = list_favorites(&client)?;
            let mut seen = HashSet::with_capacity(rows.len());
            rows.retain(|t| seen.insert(t.id.clone()));
            Ok::<_, crate::api::ApiError>(Update::All(rows))
        },
        move |app, result| {
            let s = &mut app.pages.favorites;
            if s.rows_serial != serial { return; }
            let ids = &app.pages.favorite_ids;
            match result {
                Ok(Update::Newest(row)) if ids.contains(&row.id) || s.pending.get(&row.id).is_some_and(|&(_, had)| had) => {
                    // A new heart was absent at the click. Only changed rows
                    // can already contain it. Also check rows held for rollback.
                    if s.deduplicated {
                        let repeated = s.revision != click_revision && s.tracks.iter().any(|t| t.id == row.id);
                        s.deduplicated = !repeated && !s.removed.iter().any(|(_, t)| t.id == row.id);
                    }
                    // A second click can unheart the track while this read
                    // is out. Keep the row for rollback until that write lands.
                    for (rank, _) in &mut s.removed { *rank += 1; }
                    if ids.contains(&row.id) {
                        Arc::make_mut(&mut s.tracks).insert(0, *row);
                        s.revision = crate::resource::ticket();
                    } else {
                        s.removed.insert(0, (0, *row));
                    }
                }
                Ok(Update::All(rows)) => s.replace(rows, ids),
                _ => {} // A failed background read waits for the next refresh.
            }
        },
    );
}

/// `toggle(id)`: flip the heart at once, then tell the server; a failure
/// puts it back. A late reply cannot mutate a new session.
pub fn toggle(app: &mut App, id: &str) {
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    let s = &mut app.pages.favorites;
    if s.pending.contains_key(id) { return; }
    // This write and any subsequent rows-only repair are local changes,
    // even if the heart index and list happen to end up the same size.
    s.validation = None;
    let had = app.pages.favorite_ids.remove(id);
    let click_revision = s.revision;
    let token = crate::resource::ticket();
    s.pending.insert(id.to_string(), (token, had));
    if had {
        s.hide(id);
    } else {
        app.pages.favorite_ids.insert(id.to_string());
    }
    let id = id.to_string();
    let track = id.clone();
    app.net.run(
        move || if had { unfavorite(&client, &track) } else { favorite(&client, &track) },
        move |app, result| {
            let s = &mut app.pages.favorites;
            if s.pending.get(&id) != Some(&(token, had)) { return; }
            s.pending.remove(&id);
            if result.is_err() {
                if had {
                    app.pages.favorite_ids.insert(id.clone());
                    s.restore(&id);
                } else {
                    app.pages.favorite_ids.remove(&id);
                    s.hide(&id);
                }
            }
            // Coalesce overlapping writes. A refresh started before a write
            // could land last, in which case the heart IDs need refreshing too.
            s.refresh_after_writes |= s.loading;
            s.rows_after_writes |= result.is_ok() && !had;
            if !s.pending.is_empty() { return; }
            s.removed.clear();
            let rows = std::mem::take(&mut s.rows_after_writes);
            if std::mem::take(&mut s.refresh_after_writes) {
                refresh(app);
            } else if rows {
                sync_rows(app, (!had && result.is_ok()).then_some(id), click_revision);
            }
        },
    );
}

pub(super) fn queue(app: &App) -> Arc<Vec<TrackListItem>> {
    crate::player::Queue::new(app.pages.favorites.tracks.clone()).into_playable()
}

/// Runs on each navigation to the page: refresh behind the list it has.
pub fn enter(app: &mut App, loc: &Location) {
    let _ = loc;
    refresh(app);
}

pub(crate) fn selection_rows(app: &App) -> TrackRows<'_> {
    let s = &app.pages.favorites;
    let rows = TrackRows::new(&s.tracks).versioned(s.revision);
    if s.deduplicated { rows.unique_ids() } else { rows }
}

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    let _ = cx;
    let s = &app.pages.favorites;
    // Empty while loading or after a failed load means not known yet.
    let known = !((s.loading || s.error.is_some()) && s.tracks.is_empty()) && (s.loaded || !s.tracks.is_empty());
    let count = if known { crate::format::pluralize(s.tracks.len() as u64, "track") } else { "—".into() };
    let playable = known && s.tracks.iter().any(|t| t.unavailable != Some(true));
    let header = list_page_header(
        app,
        t,
        "favorites-header",
        ListHeader {
            kind: "Collection",
            title: "Favorites",
            hero: if known { s.tracks.first() } else { None },
            fallback_icon: Some(&i::HEART),
            meta: Some(meta_line(t, &[&count, "most recently favorited first"])),
            actions: Some(crate::ui::blocks::list_play_actions(t, "favorites", crate::ui::track_row::PlaySource::Shared(queue), !playable)),
            ..Default::default()
        },
    );
    let mut head = col().w_full().gap(18.0).child(header);
    if let Some(e) = &s.error {
        head = head.child(error_banner(t, e));
    }
    if !known {
        return col().w_full().padding(t.pad()).child(head);
    }
    TrackList::new("favorites", selection_rows)
        .queue(queue)
        .view_gap(18.0)
        .empty(empty_state(t, None, "No favorites yet.", Some("Click the heart next to any track to add it here."), None))
        .page(app, t, head, None)
}

#[cfg(test)]
mod tests;
