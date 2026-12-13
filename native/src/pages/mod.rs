//! The routed pages (`App.tsx`'s `<Routes>`), each with its own state in
//! [`Pages`] and an `enter` hook that loads what it shows.
pub mod admin;
pub mod auth;
mod cache;
pub mod discover;
pub mod favorites;
pub mod home;
pub mod invites;
pub mod library;
pub mod library_drill;
#[cfg(test)]
mod memory;
#[cfg(test)]
mod workloads;
pub mod playlists;
pub mod recent;
pub mod replay;
mod search_keys;
pub mod share_preview;

use rune::{Cx, El, col, text};

use crate::app::App;
use crate::route::Location;
use crate::theme::Theme;
use crate::ui::font;

/// Per-page state that outlives a visit (the web app's resource cache).
#[derive(Default)]
pub struct Pages {
    cache: cache::Cache,
    pub favorite_ids: std::collections::HashSet<String>,
    pub home: home::State,
    pub discover: discover::State,
    pub library: library::State,
    pub favorites: favorites::State,
    pub recent: recent::State,
    pub replay: replay::State,
    pub playlists: playlists::State,
    pub invites: invites::State,
    pub admin: admin::State,
    pub auth: auth::State,
    pub share_preview: share_preview::State,
}

impl Pages {
    pub fn favorites_has(&self, id: &str) -> bool {
        self.favorite_ids.contains(id)
    }
}

/// Runs when the location changes: start the page's requests.
pub fn enter(app: &mut App, loc: &Location) {
    crate::overlays::collection_play::close(app);
    let p = loc.path.as_str();
    // A playlist mounts anew on every visit. Library details can stay
    // mounted across query changes within the same album or artist.
    playlists::leave_detail(app);
    if p != "/library" {
        library::leave_detail(app);
    }
    if matches!(p, "/admin" | "/admin/invites" | "/admin/users" | "/admin/library") {
        return admin::enter(app, loc);
    }
    app.pages.admin.leave();
    match p {
        "/" => home::enter(app, loc),
        "/discover" => discover::enter(app, loc),
        "/library" => library::enter(app, loc),
        "/favorites" => favorites::enter(app, loc),
        "/recent" => recent::enter(app, loc),
        "/replay" => replay::enter(app, loc),
        "/invites" => invites::enter(app, loc),
        "/login" | "/register" | "/reset-password" => auth::enter(app, loc),
        _ if p.starts_with("/playlists") => playlists::enter(app, loc),
        _ if p.starts_with("/shared/") => share_preview::enter(app, loc),
        _ => {}
    }
}

/// `libraryChanged.emit()`: an upload, an edit, a delete or a rescan may
/// have changed the library, so the lists on screen read their rows again
/// (the web's paginated lists listen; the album, artist and playlist pages
/// show the edit).
pub fn library_changed(app: &mut App) {
    library::library_changed(app);
    library_changed_beyond_library(app);
}

/// [`library_changed`] for a change that shows up a while after the action
/// behind it (a cancelled upload, once the server has undone the request in
/// flight): the same pages read again, but the Library's lists in place, as
/// the web's `libraryChanged` reads them, so a list the user has since
/// scrolled past its first page keeps its place. Home, Favorites, Recent
/// and a playlist already read again in place, keeping their rows up.
pub fn library_settled(app: &mut App) {
    library::library_settled(app);
    library_changed_beyond_library(app);
}

/// The pages other than the Library that show what's in it.
fn library_changed_beyond_library(app: &mut App) {
    admin::library_changed(app);
    playlists::library_changed(app);
    home::library_changed(app);
    let loc = app.location().clone();
    if loc.is("/favorites") || loc.is("/recent") || loc.is("/discover") {
        enter(app, &loc);
    }
}

/// The routed content inside `.content`.
pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    let loc = app.location();
    let p = loc.path.as_str();
    match p {
        "/" => home::view(app, t, cx),
        "/discover" => discover::view(app, t, cx),
        "/library" => library::view(app, t, cx),
        "/favorites" => favorites::view(app, t, cx),
        "/recent" => recent::view(app, t, cx),
        "/replay" => replay::view(app, t, cx),
        "/invites" => invites::view(app, t, cx),
        "/admin" => admin::view(app, t, cx),
        "/reset-password" => auth::view(app, t, cx),
        _ if p.starts_with("/playlists") => playlists::view(app, t, cx),
        _ => home::view(app, t, cx),
    }
}

/// `PageFallback`: "Loading..." centred in the content.
pub fn fallback(_app: &App, t: &Theme) -> El {
    col()
        .w_full()
        .h_full()
        .min_h(400.0)
        .center()
        .child(text("Loading...").font(font(12.0, 400.0)).color(t.c.muted_foreground))
}

/// Outside the shell: Welcome, the startup connection screen, Login,
/// Register and the public share page.
pub fn signed_out(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    auth::signed_out(app, t, cx)
}
