//! The Library pages' helpers: `@music-library/core`'s entity labels,
//! artist releases, entity targets and album downloads (ported in
//! [`crate::core`]), and the two the pages keep for themselves.

use crate::api::{TrackListItem, TrackSource};

pub use crate::core::artist_releases::{
    ARTIST_POPULAR_PREVIEW_COUNT, ArtistRelease, RELEASE_FILTER_OPTIONS, ReleaseFilter, release_indices, fold_release_versions,
    has_release_filters, library_artist_releases, release_subtitle, release_target, release_version_labels, release_versions_of,
    tidal_artist_releases,
};
pub use crate::core::entity_labels::{
    AlbumCredit, AlbumFact, AlbumFactKey as FactKey, CreditsInput as CreditFields, album_credits, artist_meta_parts, artist_subtitle,
    tidal_artist_meta_parts,
};
pub use crate::core::entity_target::{EntityKind, EntityTarget, search_entity_target};
pub use crate::core::track::{ALBUM_DOWNLOAD_REFRESH_MS, AlbumDownloadState, album_download_state};

/// `albumSubtitle`: "Artist · 12 tracks · TIDAL".
pub fn album_subtitle(album: &crate::api::Album, source: Option<TrackSource>) -> String {
    crate::core::entity_labels::album_subtitle(album.artist_name.as_deref(), album.is_compilation, album.track_count, source, true)
}

/// The durations an album's facts add up.
pub fn durations(tracks: &[TrackListItem]) -> Vec<u64> {
    tracks.iter().map(|t| t.duration_ms).collect()
}

/// A compact index built only on the first search of an album or artist.
/// Store the lowercased strings together to avoid a heap allocation per
/// track on every keystroke. A new response gets a fresh index.
#[derive(Default)]
pub(super) struct TrackFilter {
    keys: crate::pages::search_keys::SearchKeys,
    query: String,
    matches: Vec<usize>,
    revision: u64,
}

impl TrackFilter {
    pub fn rows<'a>(&'a self, tracks: &'a [TrackListItem]) -> crate::ui::track_select::TrackRows<'a> {
        use crate::ui::track_select::TrackRows;
        let rows = if self.query.is_empty() { TrackRows::new(tracks) } else { TrackRows::indexed(tracks, &self.matches) };
        rows.versioned(self.revision)
    }

    pub fn update(&mut self, input: &str, tracks: &[TrackListItem]) {
        let q = input.trim().to_lowercase();
        if self.revision != 0 && q == self.query { return; }
        self.revision = crate::resource::ticket();
        if !q.is_empty() && self.keys.is_empty() {
            self.keys.build(tracks, track_search_key);
        }
        let matches = |i: usize| self.keys[i].contains(&q);
        if q.is_empty() {
            self.matches.clear();
        } else if !self.query.is_empty() && q.starts_with(&self.query) {
            self.matches.retain(|&i| matches(i));
        } else {
            self.matches.clear();
            self.matches.extend((0..tracks.len()).filter(|&i| matches(i)));
        }
        self.query = q;
    }
}

/// `trackSearchKey`: what an album or artist page's search matches.
fn track_search_key(t: &TrackListItem, key: &mut String) {
    let source = t.source.and_then(|s| match s {
        TrackSource::Local => Some("local"),
        TrackSource::Tidal => Some("tidal"),
        TrackSource::Other => None,
    });
    let start = key.len();
    let parts = [Some(t.title.as_str()), t.artist.as_deref(), t.album_title.as_deref(), t.aka.as_deref(), source];
    for part in parts.into_iter().flatten().filter(|s| !s.is_empty()) {
        if key.len() != start { key.push(' '); }
        key.push_str(part);
    }
}
