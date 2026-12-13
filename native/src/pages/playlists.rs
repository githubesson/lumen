//! The playlist pages: `/playlists` (`Playlists.tsx`), `/playlists/new`
//! (`PlaylistNew.tsx`) and `/playlists/:id` (`PlaylistDetail.tsx` with
//! `pages/playlist/*`), and the sidebar's list (`context/Playlists.tsx`,
//! kept in `app.playlists`; [`update_playlists`] is its `update`).
//!
//! Wiring for the merge: [`overlay`] draws this page's dialogs (Add tracks,
//! the confirmations) and is mounted from `crate::overlays::view`; [`on_key`]
//! takes the page's `mod+f` and belongs in `crate::keys::on_key`.
mod add_tracks;
mod collaborators;
mod detail;
mod edits;
mod header;
mod import;
mod list;
mod logic;
mod new;
mod settings;
mod toolbar;
mod tracks;

pub(super) use detail::Cached;

use rune::{Cx, El, KeyEvent, TextEdit, Tx};

use crate::api::Playlist;
use crate::app::App;
use crate::route::Location;
use crate::theme::Theme;


/// What the playlist pages keep between visits.
#[derive(Default)]
pub struct State {
    pub(super) new: new::State,
    pub(super) import: import::State,
    /// The open playlist (`PlaylistDetailView`, remounted per visit).
    pub(super) detail: Option<detail::Detail>,
    /// Track edits in flight, which outlive the page that made them.
    pub(super) mutations: edits::Mutations,
    /// The page's text fields, outside the visit so a field's binding never
    /// finds it gone; a new visit starts them over.
    pub(super) fields: Fields,
}

/// The text fields of the playlist page and its dialog.
pub(super) struct Fields {
    /// "Search this playlist".
    pub search: TextEdit,
    /// Settings: the name and description.
    pub name: TextEdit,
    pub description: TextEdit,
    /// Collaborators: "Invite by username".
    pub invite: TextEdit,
    /// Add tracks: "Search local + TIDAL".
    pub add_query: TextEdit,
}

impl Default for Fields {
    fn default() -> Self {
        Fields {
            search: TextEdit::new(""),
            name: TextEdit::new(""),
            description: TextEdit::new(""),
            invite: TextEdit::new(""),
            add_query: TextEdit::new(""),
        }
    }
}

/// Only the bounded page cache and any playing queue need the rows after
/// navigation. Pending edits live separately and finish against their mount.
pub(super) fn leave(app: &mut App, next: &Location) {
    // Following the import command twice should keep the existing review.
    if !next.is("/playlists/import") {
        import::leave(app);
    }
    if app.pages.playlists.detail.take().is_some() {
        crate::ui::track_select::clear(app, detail::TRACKS_LIST);
    }
}

/// Runs on each navigation to a `/playlists` route.
pub fn enter(app: &mut App, loc: &Location) {
    match (loc.segment(1), loc.segment(2)) {
        (None, _) => list::enter(app),
        (Some("new"), None) => new::enter(app),
        (Some("import"), None) => import::enter(app),
        (Some(id), None) => detail::enter(app, id),
        _ => {}
    }
}

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    let loc = app.location();
    match (loc.segment(1), loc.segment(2)) {
        (None, _) => list::view(app, t, cx),
        (Some("new"), None) => new::view(app, t, cx),
        (Some("import"), None) => import::view(app, t),
        (Some(_), None) => detail::view(app, t, cx),
        _ => super::fallback(app, t),
    }
}

/// The page's dialogs, drawn above the shell.
pub fn overlay(app: &App, t: &Theme, cx: &mut Cx<App>) -> Option<El> {
    let window = crate::shell::window_size(cx);
    add_tracks::view(app, t, cx, window)
}

/// Before each frame: what the open playlist's table shows (see
/// `detail::sync`). Returns whether it changed.
pub fn sync(app: &mut App) -> bool {
    detail::sync(app)
}

/// `libraryChanged`: an open playlist reads its rows again (an edited
/// track's title, a removed one).
pub fn library_changed(app: &mut App) {
    if detail::detail(app).is_some() && app.location().segment(0) == Some("playlists") {
        detail::load(app, None);
    }
}

/// The page's own shortcuts (`useKey("mod+f")` on a playlist).
pub fn on_key(app: &mut App, ev: &KeyEvent, tx: &mut Tx) -> bool {
    detail::on_key(app, ev, tx)
}

/// Headless scenes: put the page in the state its reference shot shows.
pub fn scene(app: &mut App, act: &str) {
    match act {
        "collaborators" => detail::set_tab(app, detail::Tab::Collaborators),
        "settings" => detail::set_tab(app, detail::Tab::Settings),
        "add" => {
            add_tracks::open(app);
            app.settle_sync();
            // The shot blurs the search field the dialog focuses.
            app.pages.playlists.fields.add_query.focused = false;
        }
        // Row 2 picked up and held over the gap above row 5.
        "drag" => {
            if let Some(d) = detail::detail_mut(app) {
                d.table.drag = Some(tracks::DragState { from: 1, slot: Some(4), active: true });
            }
        }
        _ => {}
    }
}

/// `usePlaylists().update`: apply a change already made, ahead of any
/// refetch; reads in flight no longer land.
pub fn update_playlists(app: &mut App, f: impl FnOnce(&mut Vec<Playlist>)) {
    app.playlists.update(f);
}
