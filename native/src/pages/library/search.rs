//! `SearchResults.tsx`: a search over the library and TIDAL, a page at a
//! time across both streams, as artist and album cards and a song list,
//! with the streams' warnings and a retry.

use std::sync::Arc;

use rune::{El, col, text};

use crate::api::{SearchAlbum, SearchArtist, TrackListItem};
use crate::app::App;
use crate::theme::Theme;
use crate::ui::kit::{empty_state, error_banner, loading_state};
use crate::ui::{Btn, font};

use crate::ui::track_list::TrackList;

use super::browse::refreshable;
use super::cards;
use super::paging::{self, PageResult, Paged, Rows};
use crate::api::search::{self, SearchParams, SearchResult as SearchItem, SearchType};
use crate::api::PageParams;

/// Retain the original mixed-list positions for the cards' stable keys.
/// Songs live only in their contiguous track list, including across pages.
#[derive(Default)]
pub struct Results {
    artists: Vec<(usize, SearchArtist)>,
    albums: Vec<(usize, SearchAlbum)>,
    tracks: Arc<Vec<TrackListItem>>,
}

impl Rows<SearchItem> for Results {
    fn len(&self) -> usize {
        self.artists.len() + self.albums.len() + self.tracks.len()
    }

    fn append_page(&mut self, items: Vec<SearchItem>) {
        let start = self.len();
        for (i, item) in items.into_iter().enumerate() {
            match item {
                SearchItem::Artist(a) => self.artists.push((start + i, a)),
                SearchItem::Album(a) => self.albums.push((start + i, a)),
                SearchItem::Track(t) => Arc::make_mut(&mut self.tracks).push(t),
            }
        }
    }
}

fn slot(app: &mut App) -> &mut Paged<SearchItem, Results> {
    &mut app.pages.library.search
}

fn search_key(q: &str, ty: SearchType) -> String {
    format!("{}\u{0}{}", ty.as_str(), q.trim())
}

/// The track list's key.
pub const TRACKS_LIST: &str = "search-tracks";

/// The results' songs (the list's rows and its queue).
fn tracks_source(app: &App) -> crate::ui::track_select::TrackRows<'_> {
    let page = &app.pages.library.search;
    crate::ui::track_select::TrackRows::new(page.items.as_ref().map_or(&[], |items| &items.tracks)).versioned(page.revision)
}

fn tracks_queue(app: &App) -> Arc<Vec<TrackListItem>> {
    let tracks = app.pages.library.search.items.as_ref().map(|r| r.tracks.clone()).unwrap_or_default();
    crate::player::Queue::new(tracks).into_playable()
}

/// Start the search for `q` (kept up while the next query loads).
pub fn load(app: &mut App, q: &str, ty: SearchType) {
    let query = q.trim().to_string();
    let fetch: paging::Fetch<SearchItem> = Arc::new(move |c, limit, offset, offsets| {
        if query.is_empty() {
            return Ok(PageResult { items: Vec::new(), total: 0, next_offsets: Some(Default::default()), warnings: Vec::new() });
        }
        let page = PageParams {
            q: Some(query.clone()),
            search_offsets: offsets.cloned(),
            ..PageParams::new(limit as u32, offset as u64)
        };
        search::search_page(c, &SearchParams { page, kind: Some(ty), sources: None })
    });
    paging::reload(app, slot, search_key(q, ty), fetch, true);
}

/// A section heading (`<h2>`, which the base styles leave at body size).
fn heading(t: &Theme, s: &str) -> El {
    text(s.to_string()).font(font(14.0, 400.0)).color(t.c.foreground)
}

/// The results under the browse page's `head`: the whole page, whose songs
/// are a virtualised track list when there are any.
pub fn view(app: &App, t: &Theme, head: El, query: &str, ty: SearchType, width: f32) -> El {
    let p = &app.pages.library.search;
    let key = search_key(query, ty);
    let warning = (p.loaded_key.as_ref() == Some(&key) && !p.warnings.is_empty()).then(|| p.warnings.join(" "));
    let empty = Results::default();
    let items = p.items.as_ref().unwrap_or(&empty);
    // A blank debounced query and a stale empty page both read as loading.
    let searching = p.items.is_none() || query.trim().is_empty() || (p.stale() && items.len() == 0);
    let mut v = refreshable("lib-search", p.stale() && !searching).mt(18.0).gap(18.0);
    if let Some(e) = &p.error {
        v = v.child(error_banner(t, e));
    }
    if let Some(w) = &warning {
        v = v.child(error_banner(t, w));
    }
    if p.error.is_some() || warning.is_some() {
        let (q, kind) = (query.to_string(), ty);
        v = v.child(rune::row().child(Btn::new("lib-search-retry", "Retry search").build(t).on_press(move |app: &mut App| load(app, &q, kind))));
    }
    if searching {
        v = v.child(loading_state(t, "Searching…"));
    } else if items.len() == 0 && p.error.is_none() && warning.is_none() {
        v = v.child(empty_state(t, None, "No matching results.", Some("Try another search or type."), None));
    }
    if !items.artists.is_empty() {
        let grid = cards::grid(app, t, "search-artists", width, items.artists.len(), |app, t, i, w| {
            let Some((n, a)) = app.pages.library.search.items.as_ref().and_then(|r| r.artists.get(i)) else { return rune::el() };
            cards::artist_card(app, t, &format!("search-artist-{n}"), &a.artist, Some(a.source), Some(a), w)
        });
        v = v.child(col().w_full().label("Artists").child(heading(t, "Artists")).child(grid));
    }
    if !items.albums.is_empty() {
        let grid = cards::grid(app, t, "search-albums", width, items.albums.len(), |app, t, i, w| {
            let Some((n, a)) = app.pages.library.search.items.as_ref().and_then(|r| r.albums.get(i)) else { return rune::el() };
            cards::search_album_card(app, t, &format!("search-album-{n}"), a, w)
        });
        v = v.child(col().w_full().label("Albums").child(heading(t, "Albums")).child(grid));
    }
    let stale = p.stale() && !searching;
    if !items.tracks.is_empty() {
        v = v.child(rune::row().child(crate::ui::blocks::shuffle_list_button(t, "search-shuffle", crate::ui::track_row::PlaySource::Shared(tracks_queue), stale)
            .help("Shuffle the loaded song results")));
        // `<section aria-label="Songs">`: its heading ends the list's head.
        v = v.child(crate::ui::exact(heading(t, "Songs"), 20.3).label("Songs"));
        let tail = col().key("lib-search-tail").w_full().children(paging::sentinel(t, "lib-search", p, slot));
        return TrackList::new(TRACKS_LIST, tracks_source).queue(tracks_queue).stale(stale).head_gap(0.0).page(app, t, head.child(v), Some(tail));
    }
    super::browse::padded(t, head.child(v.children(paging::sentinel(t, "lib-search", p, slot))))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res};

    #[test]
    fn pages_keep_mixed_offsets_card_keys_and_track_order_without_duplicate_warnings() {
        let server = MockServer::start(vec![
            Res::json(r#"{"artists":[{"id":"a","name":"A"}],"tracks":[{"id":"first","title":"1"}],"warnings":["w"],"next_offsets":{"local":5}}"#),
            Res::json(r#"{"albums":[{"id":"b","title":"B"}],"tracks":[{"id":"second","title":"2"}],"warnings":["w","x"]}"#),
            Res::json(r#"{"tracks":[{"id":"third","title":"3"}]}"#),
        ]);
        let mut app = App::for_tests(Some(server.client()));
        load(&mut app, "q", SearchType::All);
        app.settle_sync();
        let playing = tracks_queue(&app);
        assert!(Arc::ptr_eq(&playing, &app.pages.library.search.items.as_ref().unwrap().tracks));
        paging::load_more(&mut app, slot);
        app.settle_sync();
        assert_eq!(playing.len(), 1);
        assert_eq!(playing[0].id, "first");
        let p = slot(&mut app);
        assert_eq!(p.len(), Some(4));
        assert!(!p.has_more);
        assert_eq!(p.warnings, ["w", "x"]);
        let items = p.items.as_ref().unwrap();
        assert_eq!((items.artists[0].0, items.albums[0].0), (0, 2));
        assert_eq!(tracks_source(&app).iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["first", "second"]);
        assert!(server.requests()[1].path.contains("offset=2"));
        assert!(server.requests()[1].path.contains("local_offset=5"));
        load(&mut app, "new", SearchType::Track);
        assert!(slot(&mut app).stale());
        app.settle_sync();
        assert_eq!(slot(&mut app).len(), Some(1));
        assert!(slot(&mut app).warnings.is_empty());
        assert_eq!(tracks_source(&app)[0].id, "third");
    }
}
