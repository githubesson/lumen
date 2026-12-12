//! An immutable list and its play order. The page, local player and UI can
//! share the tracks. Shuffling only allocates an index per track and never
//! moves metadata. A new list or order leaves existing snapshots valid.

use std::ops::Index;
use std::rc::Rc;
use std::sync::Arc;

use super::core::random_below;
use crate::api::TrackListItem;

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Queue {
    source: Arc<Vec<TrackListItem>>,
    order: Option<Rc<Vec<usize>>>,
}

impl From<Vec<TrackListItem>> for Queue {
    fn from(tracks: Vec<TrackListItem>) -> Self {
        Self::new(Arc::new(tracks))
    }
}

impl Queue {
    pub fn new(source: Arc<Vec<TrackListItem>>) -> Self {
        Self { source, order: None }
    }

    pub fn len(&self) -> usize {
        self.source.len()
    }

    pub fn is_empty(&self) -> bool {
        self.source.is_empty()
    }

    pub fn get(&self, index: usize) -> Option<&TrackListItem> {
        match &self.order {
            Some(order) => self.source.get(*order.get(index)?),
            None => self.source.get(index),
        }
    }

    pub fn iter(&self) -> impl ExactSizeIterator<Item = &TrackListItem> {
        (0..self.len()).map(|i| &self[i])
    }

    /// Playing from a context menu makes the displayed order the new
    /// source order. The common case can keep the list exactly as it is.
    pub fn into_playable(self) -> Arc<Vec<TrackListItem>> {
        if self.order.is_none() && self.source.iter().all(super::core::can_start_track) {
            return self.source;
        }
        Arc::new(self.iter().filter(|t| super::core::can_start_track(t)).cloned().collect())
    }

    /// Extend both orders without reshuffling the already buffered tracks.
    pub(super) fn extend(&mut self, tracks: Vec<TrackListItem>) {
        let start = self.len();
        if let Some(order) = &mut self.order {
            Rc::make_mut(order).extend(start..start + tracks.len());
        }
        Arc::make_mut(&mut self.source).extend(tracks);
    }

    pub fn original(&self) -> Self {
        Self::new(self.source.clone())
    }

    /// Start a fresh pass in shuffled order, optionally pinning the first
    /// occurrence of the current id. Always start from the saved list.
    pub fn shuffled(&self, anchor: Option<&str>) -> Self {
        let order = shuffle_order(&self.source, anchor, random_below);
        Self { source: self.source.clone(), order: Some(Rc::new(order)) }
    }
}

impl Index<usize> for Queue {
    type Output = TrackListItem;

    fn index(&self, index: usize) -> &Self::Output {
        self.get(index).expect("queue index out of bounds")
    }
}

/// Fisher-Yates with the pinned item excluded. Rotate the prefix to
/// preserve the order of the remaining entries before the first draw.
pub(super) fn shuffle_order(
    tracks: &[TrackListItem],
    anchor: Option<&str>,
    mut below: impl FnMut(usize) -> usize,
) -> Vec<usize> {
    let mut order: Vec<_> = (0..tracks.len()).collect();
    let mut rest = &mut order[..];
    if let Some(i) = anchor.and_then(|id| tracks.iter().position(|t| t.id == id)) {
        rest[..=i].rotate_right(1);
        rest = &mut rest[1..];
    }
    for i in (1..rest.len()).rev() {
        let j = below(i + 1).min(i);
        rest.swap(i, j);
    }
    order
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::player::core::track;

    #[test]
    fn menu_play_preserves_display_order_without_unavailable_tracks() {
        let mut tracks = ["a", "b", "c", "d"].map(track).to_vec();
        tracks[1].unavailable = Some(true);
        let shuffled = Queue::from(tracks).shuffled(Some("d"));
        let playable = shuffled.clone().into_playable();
        assert_eq!(playable[0].id, "d");
        assert_eq!(playable.len(), 3);
        assert!(playable.iter().eq(shuffled.iter().filter(|t| t.id != "b")));
        assert!(Arc::ptr_eq(&playable, &Queue::new(playable.clone()).into_playable()));
    }

    #[test]
    fn shuffle_pins_the_anchor_and_keeps_every_track() {
        let tracks = Arc::new(["a", "b", "c", "d", "e"].map(track).to_vec());
        let list = Queue::new(tracks.clone());
        for _ in 0..20 {
            let out = list.shuffled(Some("c"));
            assert!(std::ptr::eq(&out[0], &tracks[2]));
            let mut sorted: Vec<_> = out.iter().map(|t| t.id.as_str()).collect();
            sorted.sort();
            assert_eq!(sorted, ["a", "b", "c", "d", "e"]);
            assert!(std::ptr::eq(&out.original()[0], &tracks[0]));
            assert!(out.get(5).is_none());
        }
        assert_eq!(shuffle_order(&tracks, Some("c"), |n| n - 1), [2, 0, 1, 3, 4]);
        assert_eq!(shuffle_order(&tracks, Some("zz"), |n| n - 1), [0, 1, 2, 3, 4]);
        assert_eq!(shuffle_order(&tracks, None, |_| 0), [1, 2, 3, 4, 0]);
    }
}
