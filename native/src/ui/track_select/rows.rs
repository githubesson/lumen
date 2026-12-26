//! Rows in display order. A filtered list borrows indices. Playlist
//! selection can read the original entries without building a play queue.
use std::cell::OnceCell;
use std::sync::Arc;

use crate::api::{PlaylistTrackEntry, TrackListItem};
use crate::core::track::is_local_track;

#[derive(Clone, Copy)]
enum Rows<'a> {
    Tracks(&'a [TrackListItem], Option<&'a [usize]>),
    Playlist(&'a [PlaylistTrackEntry], &'a [usize], &'a OnceCell<Arc<Vec<TrackListItem>>>),
}

#[derive(Clone, Copy)]
pub struct TrackRows<'a> {
    rows: Rows<'a>,
    /// A unique ticket for this exact set and order. A source that cannot
    /// guarantee that leaves it unset and selection rechecks the IDs.
    pub revision: Option<u64>,
    pub(super) unique_ids: bool,
}

impl Default for TrackRows<'_> {
    fn default() -> Self {
        Self::new(&[])
    }
}

/// All the selection toolbar and file picker need, even for an export.
pub(super) struct Row<'a> {
    pub id: &'a str,
    pub local: bool,
    pub title: &'a str,
    pub artist: Option<&'a str>,
}

impl<'a> TrackRows<'a> {
    pub fn new(rows: &'a [TrackListItem]) -> Self {
        Self { rows: Rows::Tracks(rows, None), revision: None, unique_ids: false }
    }

    pub fn indexed(rows: &'a [TrackListItem], indices: &'a [usize]) -> Self {
        Self { rows: Rows::Tracks(rows, Some(indices)), revision: None, unique_ids: false }
    }

    pub fn playlist(rows: &'a [PlaylistTrackEntry], order: &'a [usize], cache: &'a OnceCell<Arc<Vec<TrackListItem>>>) -> Self {
        Self { rows: Rows::Playlist(rows, order, cache), revision: None, unique_ids: false }
    }

    pub fn versioned(mut self, revision: u64) -> Self {
        self.revision = (revision != 0).then_some(revision);
        self
    }

    /// Only for sources that have already deduplicated the displayed rows by ID.
    pub fn unique_ids(mut self) -> Self {
        self.unique_ids = true;
        self
    }

    pub fn len(self) -> usize {
        match self.rows {
            Rows::Tracks(rows, None) => rows.len(),
            Rows::Tracks(_, Some(indices)) | Rows::Playlist(_, indices, _) => indices.len(),
        }
    }

    pub fn is_empty(self) -> bool {
        self.len() == 0
    }

    pub(super) fn row(self, index: usize) -> Option<Row<'a>> {
        match self.rows {
            Rows::Playlist(entries, order, _) => {
                let t = entries.get(*order.get(index)?)?;
                Some(Row { id: &t.track_id, local: is_local_track(t), title: &t.title, artist: t.artist.as_deref() })
            }
            Rows::Tracks(..) => {
                let t = self.get(index)?;
                Some(Row { id: &t.id, local: is_local_track(t), title: &t.title, artist: t.artist.as_deref() })
            }
        }
    }

    pub(super) fn rows(self) -> impl ExactSizeIterator<Item = Row<'a>> {
        (0..self.len()).map(move |i| self.row(i).expect("row index out of bounds"))
    }

    /// A menu needs owned copies of just the selected rows, in display
    /// order, including duplicates. Avoid warming a whole playlist cache.
    pub(super) fn selected(self, selection: &super::Selection) -> Vec<TrackListItem> {
        let ids = &selection.ids;
        if let Rows::Playlist(entries, order, cache) = self.rows && cache.get().is_none() {
            let mut saved = selection.menu_rows.borrow_mut();
            let (revision, indices) = &mut *saved;
            if self.revision.is_none() || *revision != self.revision {
                *indices = order.iter().copied().filter(|&i| ids.contains(&entries[i].track_id)).collect();
                *revision = self.revision;
            }
            return indices.iter().map(|&i| entries[i].as_track()).collect();
        }
        let mut tracks = Vec::with_capacity(ids.len().min(self.len()));
        tracks.extend(self.iter().filter(|t| ids.contains(&t.id)).cloned());
        tracks
    }

    pub fn get(self, index: usize) -> Option<&'a TrackListItem> {
        match self.rows {
            Rows::Tracks(rows, None) => rows.get(index),
            Rows::Tracks(rows, Some(indices)) => rows.get(*indices.get(index)?),
            Rows::Playlist(entries, order, cache) => {
                let items = cache.get_or_init(|| Arc::new(order.iter().map(|&i| entries[i].as_track()).collect()));
                items.get(index)
            }
        }
    }

    pub fn first(self) -> Option<&'a TrackListItem> {
        self.get(0)
    }

    pub fn last(self) -> Option<&'a TrackListItem> {
        self.get(self.len().checked_sub(1)?)
    }

    pub fn iter(self) -> impl ExactSizeIterator<Item = &'a TrackListItem> {
        (0..self.len()).map(move |i| self.get(i).expect("row index out of bounds"))
    }
}

impl std::ops::Index<usize> for TrackRows<'_> {
    type Output = TrackListItem;

    fn index(&self, index: usize) -> &Self::Output {
        self.get(index).expect("row index out of bounds")
    }
}
