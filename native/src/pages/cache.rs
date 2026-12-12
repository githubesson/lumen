//! Detail pages revalidate on every visit. Keep recent responses for the
//! first paint, with one LRU across local, TIDAL and playlist pages. The
//! open page owns its own handle, so eviction cannot change what's on screen.

use std::collections::VecDeque;
use std::rc::Rc;
use std::sync::Arc;

use crate::api::tidal::{TidalAlbum, TidalArtist};
use crate::api::{Album, Artist, TrackListItem};

/// Match resourceCache.ts for small pages. Also limit the number of row
/// slots, since a single artist or playlist can have thousands of them.
/// This bounds retained rows, not the lengths of individual metadata fields.
const MAX_PAGES: usize = 100;
const MAX_ROWS: usize = 16_384;

#[derive(Clone)]
pub(super) enum Resource {
    Album(Rc<Album>, Arc<Vec<TrackListItem>>),
    Artist(Rc<Artist>, Arc<Vec<TrackListItem>>),
    TidalAlbum(Rc<TidalAlbum>),
    TidalArtist(Rc<TidalArtist>),
    Playlist(Rc<super::playlists::Cached>),
}

impl Resource {
    fn rows(&self) -> usize {
        match self {
            Self::Album(_, tracks) | Self::Artist(_, tracks) => tracks.capacity(),
            Self::TidalAlbum(album) => album.tracks.capacity(),
            Self::TidalArtist(artist) => artist.tracks.capacity() + artist.albums.capacity(),
            Self::Playlist(p) => p.tracks.capacity() + p.collabs.capacity(),
        }
    }
}

#[derive(Default)]
pub(super) struct Cache {
    // At most 100 entries and only touched on navigation or load, so a
    // short deque suffices without a second copy of the keys.
    entries: VecDeque<(String, Resource)>,
    rows: usize,
}

impl Cache {
    pub fn peek(&self, key: &str) -> Option<&Resource> {
        self.entries.iter().rev().find(|(k, _)| k == key).map(|(_, v)| v)
    }

    pub fn get(&mut self, key: &str) -> Option<Resource> {
        let i = self.entries.iter().rposition(|(k, _)| k == key)?;
        let entry = self.entries.remove(i)?;
        let value = entry.1.clone();
        self.entries.push_back(entry);
        Some(value)
    }

    pub fn remove(&mut self, key: &str) {
        if let Some(i) = self.entries.iter().position(|(k, _)| k == key)
            && let Some((_, value)) = self.entries.remove(i)
        {
            self.rows -= value.rows();
        }
    }

    pub fn insert(&mut self, key: String, value: Resource) {
        self.remove(&key);
        let rows = value.rows();
        // An oversized replacement invalidates the previous answer without
        // flushing other pages or keeping a second owner after navigation.
        if rows > MAX_ROWS {
            return;
        }
        while self.entries.len() >= MAX_PAGES || self.rows + rows > MAX_ROWS {
            let Some((_, old)) = self.entries.pop_front() else { break };
            self.rows -= old.rows();
        }
        self.rows += rows;
        self.entries.push_back((key, value));
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::app::App;
    use crate::pages::library;
    use crate::player::core::track;
    use crate::route::Location;

    fn album(slots: usize) -> Resource {
        Resource::Album(Rc::default(), Arc::new(Vec::with_capacity(slots)))
    }

    #[test]
    fn revisiting_a_page_protects_it_from_both_eviction_limits() {
        let mut cache = Cache::default();
        for n in 0..MAX_PAGES {
            cache.insert(n.to_string(), album(1));
        }
        assert!(cache.get("0").is_some());
        cache.insert("extra".into(), album(1));
        assert!(cache.peek("1").is_none());
        assert_eq!(cache.entries.len(), MAX_PAGES);
        cache.insert("big".into(), album(MAX_ROWS - 2));
        assert_eq!(cache.entries.len(), 3);
        assert!(cache.peek("0").is_some());
        assert!(cache.peek("extra").is_some());
        assert_eq!(cache.rows, MAX_ROWS);
        cache.insert("big".into(), album(5));
        assert_eq!(cache.rows, 7);
        cache.insert("big".into(), album(MAX_ROWS + 1));
        assert!(cache.peek("big").is_none());
        assert_eq!(cache.rows, 2);
    }

    #[test]
    fn the_page_shares_tracks_and_survives_eviction_then_releases_them_on_browse() {
        let mut app = App::for_tests(None);
        let tracks = Arc::new(vec![track("one"), track("two")]);
        app.pages.cache.insert("artist:a".into(), Resource::Artist(Rc::default(), tracks.clone()));
        library::artist::enter_library(&mut app, "a");
        assert!(library::detail_rows(&app).iter().eq(tracks.iter()));
        assert!(std::ptr::eq(&library::detail_rows(&app)[0], &tracks[0]));
        app.pages.library.detail.search.text = "one".into();
        library::refilter(&mut app);
        assert!(library::detail_rows(&app).iter().eq(tracks[..1].iter()));
        assert!(std::ptr::eq(&library::detail_rows(&app)[0], &tracks[0]));
        app.pages.cache.insert("album:b".into(), album(MAX_ROWS));
        assert!(app.pages.cache.peek("artist:a").is_none());
        assert_eq!(library::detail_tracks(&app), tracks.as_slice());
        app.pages.library.detail.search.text.clear();
        library::refilter(&mut app);
        assert!(library::detail_rows(&app).iter().eq(tracks.iter()));
        assert!(std::ptr::eq(&library::detail_rows(&app)[0], &tracks[0]));
        library::enter(&mut app, &Location::parse("/library"));
        assert_eq!(Arc::strong_count(&tracks), 1);
    }
}
