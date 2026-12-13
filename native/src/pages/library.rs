//! `Library.tsx` at `/library`: the Tracks / Albums / Artists browse page
//! with its search, and the album and artist pages its query params open
//! (`?album=`, `?artist=`, `?tidalAlbum=` with `tidalArtist`,
//! `?tidalArtist=` with `artistName`). Styles: `library.css`, `detail.css`,
//! `artist.css`, `segmented.css`, `cards.css`.
//!
//! - [`browse`]: `LibraryBrowse`, `TracksView`, `GridView`, `TracksGrid`
//! - [`toolbar`]: `BrowseToolbar`
//! - [`search`]: `SearchResults`
//! - [`cards`]: `EntityCards`, the release and track cards
//! - [`sleeve`] + [`album`]: `AlbumSleeve`, `LibraryDetail`, the version
//!   picker and `AlbumDownloadControl`
//! - [`artist`]: `ArtistDetail`
//! - [`logic`]: the page's own helpers over `crate::core`

pub mod album;
pub mod artist;
pub mod browse;
pub mod cards;
pub mod logic;
pub mod paging;
pub mod search;
pub mod sleeve;
pub mod toolbar;

use std::cell::OnceCell;
use std::rc::Rc;
use std::sync::Arc;

use rune::{Cx, El, KeyEvent, TextEdit};

use crate::api::{Album, ApiResult, Artist, Client, TrackListItem, error_message};
use crate::app::App;
use crate::route::Location;
use crate::theme::Theme;

use logic::{AlbumCredit, AlbumFact, ArtistRelease, CreditFields, EntityKind, EntityTarget, ReleaseFilter};
use paging::Paged;
use crate::api::search::{SearchResult as SearchItem, SearchType};
use crate::api::tidal::{TidalAlbum, TidalArtist};

/// The browse tab (`?view=`).
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum View {
    #[default]
    Tracks,
    Albums,
    Artists,
}

impl View {
    fn parse(s: &str) -> Option<View> {
        match s {
            "tracks" => Some(View::Tracks),
            "albums" => Some(View::Albums),
            "artists" => Some(View::Artists),
            _ => None,
        }
    }
    fn param(self) -> &'static str {
        match self {
            View::Tracks => "tracks",
            View::Albums => "albums",
            View::Artists => "artists",
        }
    }
    pub fn label(self) -> &'static str {
        match self {
            View::Tracks => "Tracks",
            View::Albums => "Albums",
            View::Artists => "Artists",
        }
    }
    /// `SEARCH_TYPE_FOR_VIEW`.
    fn search_type(self) -> SearchType {
        match self {
            View::Tracks => SearchType::Track,
            View::Albums => SearchType::Album,
            View::Artists => SearchType::Artist,
        }
    }
    /// `VIEW_FOR_SEARCH_TYPE`.
    fn of_search_type(t: SearchType) -> Option<View> {
        match t {
            SearchType::All => None,
            SearchType::Track => Some(View::Tracks),
            SearchType::Album => Some(View::Albums),
            SearchType::Artist => Some(View::Artists),
        }
    }
}

/// The track view's list or grid.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Display {
    #[default]
    List,
    Grid,
}

/// The track view's sort.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Sort {
    #[default]
    Recent,
    Title,
    Artist,
    Album,
    Duration,
}

impl Sort {
    pub fn param(self) -> &'static str {
        match self {
            Sort::Recent => "recent",
            Sort::Title => "title",
            Sort::Artist => "artist",
            Sort::Album => "album",
            Sort::Duration => "duration",
        }
    }
    /// The API's `sort` for it.
    pub fn list_sort(self) -> crate::api::ListSort {
        use crate::api::ListSort;
        match self {
            Sort::Recent => ListSort::Recent,
            Sort::Title => ListSort::Title,
            Sort::Artist => ListSort::Artist,
            Sort::Album => ListSort::Album,
            Sort::Duration => ListSort::Duration,
        }
    }
    pub fn parse(s: &str) -> Sort {
        match s {
            "title" => Sort::Title,
            "artist" => Sort::Artist,
            "album" => Sort::Album,
            "duration" => Sort::Duration,
            _ => Sort::Recent,
        }
    }
}

/// An album or artist page's state, reset when another one opens (the web
/// app keys these views on their id).
#[derive(Default)]
pub struct Detail {
    /// `album:<id>`, `tidal-album:<id>`, `artist:<id>` or `tidal-artist:<id>`.
    pub key: String,
    pub id: String,
    /// The page's track search (`useDetailTrackSearch`).
    pub search: TextEdit,
    pub album: Option<Rc<Album>>,
    pub artist: Option<Rc<Artist>>,
    pub tracks: Option<Arc<Vec<TrackListItem>>>,
    /// Lazy normalized search keys and indices into the loaded tracks.
    track_filter: logic::TrackFilter,
    /// Filtering only changes the view. The complete playable list is
    /// immutable until the next response.
    playable: OnceCell<Arc<Vec<TrackListItem>>>,
    pub tidal_album: Option<Rc<TidalAlbum>>,
    pub tidal_artist: Option<Rc<TidalArtist>>,
    /// Worked out by [`landed`] when the data lands rather than each frame:
    /// the artist's releases (grouped from the library's tracks, or TIDAL's
    /// folded into their versions), and the album's credits and facts.
    pub releases: Vec<ArtistRelease>,
    pub credits: Vec<AlbumCredit>,
    pub facts: Vec<AlbumFact>,
    /// The TIDAL album's versions for its picker, and the artist whose
    /// releases they came from (`album::sync_versions`).
    pub versions: Option<(String, Option<Vec<ArtistRelease>>)>,
    pub not_found: bool,
    pub error: Option<String>,
    /// A download or cancel that failed (kept apart from the load error).
    pub action_error: Option<String>,
    /// Only the newest read may commit.
    pub seq: u64,
    /// A download or cancel is out.
    pub busy: bool,
    /// Bumped when the album is saved, so its cover reloads.
    pub cover_nonce: u64,
    /// The retry count (the TIDAL artist page's Retry) and the one whose
    /// read last finished.
    pub attempt: u32,
    pub completed: Option<u32>,
    pub popular_expanded: bool,
    pub filter: ReleaseFilter,
    pub show_all: bool,
    /// The download refresh timer's generation.
    pub refresh_gen: u64,
}

/// What this page keeps between visits.
pub struct State {
    pub display: Display,
    pub sort: Sort,
    pub tracks: Paged<TrackListItem, Arc<Vec<TrackListItem>>>,
    pub albums: Paged<Album>,
    pub artists: Paged<Artist>,
    pub search: Paged<SearchItem, search::Results>,
    /// The search box's draft (`LibrarySearchInput`).
    pub query_edit: TextEdit,
    pub query_gen: u64,
    /// The URL's query the draft last took.
    pub query_value: String,
    pub detail: Detail,
    /// TIDAL artists being fetched for an album's version picker.
    fetching: std::collections::HashSet<String>,
}

impl Default for State {
    fn default() -> Self {
        State {
            display: Display::List,
            sort: Sort::Recent,
            tracks: Paged::new(100),
            albums: Paged::new(60),
            artists: Paged::new(60),
            search: Paged::new(25),
            query_edit: TextEdit::new(""),
            query_gen: 0,
            query_value: String::new(),
            detail: Detail::default(),
            fetching: Default::default(),
        }
    }
}

/// What the URL opens.
#[derive(Clone, Debug, PartialEq)]
enum Route {
    Album(String),
    TidalAlbum { id: String, artist: Option<String> },
    TidalArtist { id: String, name: String },
    Artist(String),
    Browse { view: View, query: String, search_type: SearchType },
}

fn param(loc: &Location, key: &str) -> Option<String> {
    loc.get(key).filter(|v| !v.is_empty()).map(str::to_string)
}

fn route(loc: &Location) -> Route {
    if let Some(id) = param(loc, "album") {
        return Route::Album(id);
    }
    if let Some(id) = param(loc, "tidalAlbum") {
        return Route::TidalAlbum { id, artist: param(loc, "tidalArtist") };
    }
    if let Some(id) = param(loc, "tidalArtist") {
        return Route::TidalArtist { id, name: loc.get("artistName").unwrap_or("TIDAL artist").to_string() };
    }
    if let Some(id) = param(loc, "artist") {
        return Route::Artist(id);
    }
    let type_param = loc.get("type").and_then(SearchType::parse);
    let view = loc
        .get("view")
        .and_then(View::parse)
        .or_else(|| type_param.and_then(View::of_search_type))
        .unwrap_or(View::Tracks);
    let search_type = type_param.unwrap_or(view.search_type());
    Route::Browse { view, query: loc.get("q").unwrap_or("").to_string(), search_type }
}

/// `usePaginatedList`'s `pollIntervalMs` for the browse lists.
const POLL_INTERVAL: std::time::Duration = std::time::Duration::from_secs(15 * 60);

/// One timer for the app's life: every 15 minutes the browse list on
/// screen reads its rows again.
fn start_poll(app: &mut App) {
    static STARTED: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(false);
    if app.net.is_sync() || STARTED.swap(true, std::sync::atomic::Ordering::Relaxed) {
        return;
    }
    let tx = app.net.sender();
    let _ = std::thread::Builder::new().name("lumen-library-poll".into()).spawn(move || {
        loop {
            std::thread::sleep(POLL_INTERVAL / 3);
            tx.send(poll);
        }
    });
}

fn poll(app: &mut App) {
    if !app.location().is("/library") {
        return;
    }
    let Route::Browse { view, query, .. } = route(app.location()) else { return };
    if !query.trim().is_empty() {
        return;
    }
    let s = &app.pages.library;
    let loaded_at = match view {
        View::Tracks => s.tracks.loaded_at,
        View::Albums => s.albums.loaded_at,
        View::Artists => s.artists.loaded_at,
    };
    if loaded_at.is_some_and(|t| t.elapsed() >= POLL_INTERVAL) {
        revalidate_list(app, view);
    }
}

/// The browse list of `view` reads its rows again in place.
fn revalidate_list(app: &mut App, view: View) -> bool {
    match view {
        View::Tracks => paging::revalidate(app, |a| &mut a.pages.library.tracks),
        View::Albums => paging::revalidate(app, |a| &mut a.pages.library.albums),
        View::Artists => paging::revalidate(app, |a| &mut a.pages.library.artists),
    }
}

/// `libraryChanged` (see `pages::library_changed`): the open list, or the
/// album or artist page, reads its rows again.
pub fn library_changed(app: &mut App) {
    if app.location().is("/library") {
        let loc = app.location().clone();
        enter(app, &loc);
    }
}

/// [`library_changed`] in place (see `pages::library_settled`): the open
/// browse list or search reads again the rows it shows, keeping its
/// place; an album or artist page reads again as on any change (in place
/// too).
pub fn library_settled(app: &mut App) {
    settle(app, 0);
}

/// How many times, a second apart, [`library_settled`] waits out a load
/// already running (the reload a cancel started, a page more) before
/// giving up to the next poll.
const SETTLE_TRIES: u32 = 10;

fn settle(app: &mut App, tries: u32) {
    if !app.location().is("/library") {
        return;
    }
    let started = match route(app.location()) {
        Route::Browse { query, .. } if !query.trim().is_empty() => paging::revalidate(app, |a| &mut a.pages.library.search),
        Route::Browse { view, .. } => revalidate_list(app, view),
        _ => {
            library_changed(app);
            true
        }
    };
    if !started && tries + 1 < SETTLE_TRIES {
        app.net.after(std::time::Duration::from_secs(1), move |app| settle(app, tries + 1));
    }
}

/// Runs on each navigation to the page: start its requests.
pub fn enter(app: &mut App, loc: &Location) {
    start_poll(app);
    match route(loc) {
        Route::Album(id) => album::enter_library(app, &id),
        Route::TidalAlbum { id, artist } => album::enter_tidal(app, &id, artist.as_deref()),
        Route::TidalArtist { id, .. } => artist::enter_tidal(app, &id),
        Route::Artist(id) => artist::enter_library(app, &id),
        Route::Browse { view, query, search_type } => {
            // Back/forward and links replace the draft (`setDraft(value)`).
            let s = &mut app.pages.library;
            if s.query_value != query {
                s.query_value = query.clone();
                if s.query_edit.text != query {
                    s.query_edit.replace_text(query.clone());
                }
            }
            leave_detail(app);
            if query.trim().is_empty() {
                browse::load(app, view);
            } else {
                search::load(app, &query, search_type);
            }
        }
    }
}

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    let loc = app.location().clone();
    let page = match route(&loc) {
        Route::Album(_) => album::view_library(app, t, cx),
        Route::TidalAlbum { id, artist } => album::view_tidal(app, t, cx, &id, artist.as_deref()),
        Route::TidalArtist { name, .. } => artist::view_tidal(app, t, cx, &name),
        Route::Artist(_) => artist::view_library(app, t, cx),
        Route::Browse { view, query, search_type } => browse::view(app, t, cx, view, &query, search_type),
    };
    page.on_key(|app: &mut App, ev: &KeyEvent, _tx: &mut rune::Tx| on_key(app, ev))
}

/// `mod+F` on an album or artist page focuses its search
/// (`useDetailTrackSearch`). The window's key handler should call this too,
/// for when nothing inside the page has focus.
pub fn on_key(app: &mut App, ev: &KeyEvent) -> bool {
    if !app.location().is("/library") || app.pages.library.detail.key.is_empty() {
        return false;
    }
    let tidal_artist = app.pages.library.detail.key.starts_with("tidal-artist:");
    if ev.is_command('f') && !ev.mods.shift && !ev.mods.alt && !tidal_artist {
        let s = &mut app.pages.library.detail.search;
        s.focused = true;
        let len = s.text.len();
        s.set_selection(0, len);
        return true;
    }
    false
}

// ---------------------------------------------------------------- text boxes


/// How many lines `s` takes in `style` at `width` (wrapping anywhere).
pub fn line_count(s: &str, style: rune::TextStyle, width: f32) -> usize {
    crate::ui::css_lines(s, &[], style, Some(width), rune::text::RichLayoutOptions::new().wrap_anywhere())
}

// ---------------------------------------------------------------- navigation

fn library_loc(app: &App) -> Location {
    let loc = app.location();
    if loc.is("/library") { loc.clone() } else { Location::parse("/library") }
}

/// `applyView`: tracks is the default and leaves no param.
fn apply_view(loc: Location, v: View) -> Location {
    loc.with("view", (v != View::Tracks).then_some(v.param()))
}

/// `setView`: a tab replaces the URL and drops the type and drill params.
pub fn set_view(app: &mut App, v: View) {
    let next = apply_view(library_loc(app), v).with("type", None).with("album", None).with("artist", None);
    app.navigate_replace(next);
}

/// `setSearchType`: picking a type also moves to its tab.
pub fn set_search_type(app: &mut App, ty: SearchType) {
    let loc = library_loc(app);
    let Route::Browse { view, .. } = route(&loc) else { return };
    let next = apply_view(loc.with("type", Some(ty.as_str())), View::of_search_type(ty).unwrap_or(view));
    app.navigate_replace(next);
}

/// `setQuery`.
pub fn set_query(app: &mut App, q: &str) {
    let loc = library_loc(app);
    let Route::Browse { view, .. } = route(&loc) else { return };
    let next = if q.is_empty() { apply_view(loc.with("q", None), view).with("type", None) } else { loc.with("q", Some(q)) };
    app.navigate_replace(next);
}

/// The search box changed: apply it after a pause.
pub fn query_edited(app: &mut App) {
    if app.pages.library.query_edit.text != app.pages.library.query_value {
        toolbar::arm_debounce(app);
    }
}

/// Apply the draft now, if it differs from the URL's query.
pub fn apply_draft(app: &mut App) {
    let draft = app.pages.library.query_edit.text.clone();
    if draft != app.pages.library.query_value {
        app.pages.library.query_value = draft.clone();
        set_query(app, &draft);
    }
}

pub fn set_sort(app: &mut App, sort: Sort) {
    if app.pages.library.sort != sort {
        app.pages.library.sort = sort;
        browse::load(app, View::Tracks);
    }
}

pub fn set_display(app: &mut App, d: Display) {
    app.pages.library.display = d;
    // The table unmounts, and its selection with it.
    crate::ui::track_select::clear(app, browse::TRACKS_LIST);
}

/// `openAlbum`: one album param at a time. A TIDAL album keeps the TIDAL
/// artist it was opened from, whose releases list its other versions.
pub fn open_album(app: &mut App, target: EntityTarget) {
    let loc = library_loc(app);
    let id = target.id;
    let next = match target.kind {
        EntityKind::Tidal => loc.with("album", None).with("tidalAlbum", Some(&id)),
        EntityKind::Local => loc.with("tidalArtist", None).with("tidalAlbum", None).with("album", Some(&id)),
    };
    app.navigate(next);
}

/// `openVersion`: swaps the page in place, with the artist listing the versions.
pub fn open_version(app: &mut App, id: &str, artist_id: &str) {
    let next = library_loc(app).with("tidalAlbum", Some(id)).with("tidalArtist", Some(artist_id));
    app.navigate_replace(next);
}

/// `openArtist`.
pub fn open_artist(app: &mut App, target: EntityTarget, name: Option<&str>) {
    let loc = library_loc(app);
    let id = target.id;
    let next = match target.kind {
        EntityKind::Tidal => {
            let l = loc.with("tidalArtist", Some(&id));
            match name {
                Some(n) if !n.is_empty() => l.with("artistName", Some(n)),
                _ => l,
            }
        }
        EntityKind::Local => loc.with("artist", Some(&id)),
    };
    app.navigate(next);
}

/// `clearDrill`: back to the browse page the drill-down came from.
pub fn clear_drill(app: &mut App) {
    let next = super::library_drill::without_drill(&library_loc(app));
    app.navigate_replace(next);
}

/// A library artist link that keeps the rest of the library's state
/// (`AlbumCredits`).
pub fn artist_link(app: &mut App, artist_id: &str) {
    let next = super::library_drill::without_drill(&library_loc(app)).with("artist", Some(artist_id));
    app.navigate(next);
}

/// `AlbumCredits`' link for a credit with no library page: the TIDAL
/// artist's page when known, else an artist search. The rest of the
/// library's state stays, so the Library crumb returns there.
pub fn credit_link(app: &mut App, name: &str, tidal_artist: Option<&str>) {
    let next = super::library_drill::without_drill(&library_loc(app));
    let next = match tidal_artist {
        Some(id) => next.with("tidalArtist", Some(id)).with("artistName", Some(name)),
        None => next.with("view", Some("artists")).with("q", Some(name)),
    };
    app.navigate(next);
}

/// The open album's or artist's tracks (a TIDAL album's from its payload).
pub fn detail_tracks(app: &App) -> &[TrackListItem] {
    let d = &app.pages.library.detail;
    match (&d.tracks, &d.tidal_album, &d.tidal_artist) {
        (Some(t), _, _) => t,
        (None, Some(a), _) => &a.tracks,
        (None, None, Some(a)) => &a.tracks,
        _ => &[],
    }
}

pub fn detail_queue(app: &App) -> Arc<Vec<TrackListItem>> {
    let d = &app.pages.library.detail;
    d.playable.get_or_init(|| match &d.tracks {
        Some(tracks) => crate::player::Queue::new(tracks.clone()).into_playable(),
        None => crate::player::playable_tracks(detail_tracks(app)).into(),
    }).clone()
}

/// Filtering changes the displayed order without copying any metadata.
pub fn detail_rows(app: &App) -> crate::ui::track_select::TrackRows<'_> {
    app.pages.library.detail.track_filter.rows(detail_tracks(app))
}

/// The page's search query, if it has one.
pub fn detail_query(app: &App) -> Option<String> {
    let q = &app.pages.library.detail.search.text;
    (!q.trim().is_empty()).then(|| q.clone())
}

/// The page's data landed (or came from the cache): work out what the view
/// lists from it, then [`refilter`] the rows.
fn landed(app: &mut App) {
    let d = &mut app.pages.library.detail;
    d.playable.take();
    d.track_filter = Default::default();
    d.releases = match (&d.tidal_artist, &d.artist, &d.tracks) {
        (Some(a), _, _) => logic::fold_release_versions(&logic::tidal_artist_releases(&a.albums)),
        (None, Some(_), Some(tracks)) => logic::library_artist_releases(tracks),
        _ => Vec::new(),
    };
    (d.credits, d.facts) = match (d.album.as_deref(), &d.tracks, d.tidal_album.as_deref()) {
        (Some(a), Some(tracks), _) => {
            (logic::album_credits(CreditFields::from(a)), crate::core::entity_labels::library_album_facts(a, &logic::durations(tracks)))
        }
        (_, _, Some(a)) => {
            (logic::album_credits(CreditFields::from(a)), crate::core::entity_labels::tidal_album_facts(a, &logic::durations(&a.tracks)))
        }
        _ => (Vec::new(), Vec::new()),
    };
    refilter(app);
}

/// A drill-down page's read (`useApiResource` on the album or artist): only
/// the newest lands, and only on the page it was for. Data clears the last
/// error and goes to `ok`. On failure a `quiet` refresh keeps the page as it
/// was; a 404 goes to `gone` (true when the error shows as well); anything
/// else shows the error, `fallback` when the server gives no message.
fn load_detail<T: Send + 'static>(
    app: &mut App,
    quiet: bool,
    fetch: impl FnOnce(&Client, &str) -> ApiResult<T> + Send + 'static,
    fallback: &'static str,
    ok: impl FnOnce(&mut App, T) + Send + 'static,
    gone: impl FnOnce(&mut App) -> bool + Send + 'static,
) {
    let Some(client) = app.client.clone() else { return };
    let d = &mut app.pages.library.detail;
    d.seq += 1;
    let (seq, key, id, attempt) = (d.seq, d.key.clone(), d.id.clone(), d.attempt);
    app.net.run(
        move || fetch(&client, &id),
        move |app, result| {
            let d = &mut app.pages.library.detail;
            if d.seq != seq || d.key != key {
                return;
            }
            d.completed = Some(attempt);
            match result {
                Ok(data) => {
                    d.error = None;
                    ok(app, data);
                }
                Err(_) if quiet => {}
                Err(e) => {
                    if e.status != 404 || gone(app) {
                        app.pages.library.detail.error = Some(error_message(&e, fallback));
                    }
                }
            }
        },
    );
}

/// Recompute the visible subset after a load or an edit of the search.
pub fn refilter(app: &mut App) {
    let mut filter = std::mem::take(&mut app.pages.library.detail.track_filter);
    filter.update(&app.pages.library.detail.search.text, detail_tracks(app));
    app.pages.library.detail.track_filter = filter;
}

/// The drill-down pages' track lists (their selections reset with the page).
pub const DETAIL_LISTS: [&str; 3] = [album::TRACKS_LIST, artist::TRACKS_LIST, artist::POPULAR_LIST];

/// Release the page and its filtered rows, advancing request generations
/// so a late reply cannot reach a revisit.
pub(super) fn leave_detail(app: &mut App) {
    mount(app, String::new(), "");
}

/// Mount a drill-down page: a new key resets its state, a revisit of the
/// same one keeps it (and reloads behind it).
fn mount(app: &mut App, key: String, id: &str) -> bool {
    let d = &mut app.pages.library.detail;
    if d.key == key {
        return false;
    }
    let refresh_gen = d.refresh_gen + 1;
    let seq = d.seq + 1;
    *d = Detail { key, id: id.to_string(), refresh_gen, seq, ..Detail::default() };
    // A new page is a new table: nothing selected.
    for list in DETAIL_LISTS {
        crate::ui::track_select::clear(app, list);
    }
    true
}

// ---------------------------------------------------------------- scenes

/// Headless scenes: the Library's interactive states.
pub mod scenes {
    use super::*;

    pub fn grid(app: &mut App) {
        set_display(app, Display::Grid);
    }

    pub fn select(app: &mut App) {
        crate::ui::track_select::toggle_mode(app, browse::TRACKS_LIST);
    }

    pub fn sort_open(app: &mut App) {
        let value = app.pages.library.sort.param().to_string();
        app.select = Some(crate::ui::forms::OpenSelect::new(
            "lib-sort",
            toolbar::sort_options(),
            value,
            crate::ui::forms::SelectVariant::Toolbar,
            |app, v| set_sort(app, Sort::parse(v)),
        ));
    }
}

#[cfg(test)]
mod tests;
