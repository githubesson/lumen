//! `core/src/playlist-tracks.ts`: optimistic track-list edits for the
//! playlist page, and the auto-download polling it derives from the list.
//!
//! Removal is addressed by `position`, so an optimistic list carries the
//! positions the server will have given the remaining rows. Positions can
//! have gaps: the server numbers rows it leaves out of what it sends
//! (other users' personal uploads, deleted tracks).

use crate::api::{PlaylistTrackEntry, TidalQualityCheck, TrackSource};
use crate::core::dates;

/// While TIDAL tracks are queued, refetch so rows flip to their library copies.
pub const PLAYLIST_AUTO_DOWNLOAD_REFRESH_MS: u64 = 20_000;

/// A row with a playlist position.
pub trait Positioned: Clone {
    fn position(&self) -> u32;
    fn set_position(&mut self, position: u32);
}

impl Positioned for PlaylistTrackEntry {
    fn position(&self) -> u32 {
        self.position
    }
    fn set_position(&mut self, position: u32) {
        self.position = position;
    }
}

/// `playlistTidalQueued`: entries auto-download is saving, as the server
/// counts them (failed downloads waiting out a backoff left out); servers
/// without `tidal_queued` fall back to the rows still on TIDAL.
pub fn playlist_tidal_queued(tracks: &[PlaylistTrackEntry], tidal_queued: Option<u32>) -> u32 {
    tidal_queued.unwrap_or_else(|| tracks.iter().filter(|t| t.source == Some(TrackSource::Tidal)).count() as u32)
}

/// `tidalQualitySummary` in the playlist's Downloads settings.
pub fn tidal_quality_summary(check: TidalQualityCheck) -> String {
    let TidalQualityCheck { total, pending, upgraded, failed } = check;
    if total == 0 {
        return "No saved TIDAL downloads to check.".into();
    }
    if pending > 0 {
        return format!("Checking quality… {} of {total} checked.", total.saturating_sub(pending));
    }
    let tracks = crate::format::pluralize(total.into(), "track");
    let mut result = format!("Last check · {tracks} · {upgraded} upgraded");
    if failed > 0 {
        result.push_str(&format!(" · {failed} failed. Try again."));
    }
    result
}

/// `playlistAutoDownloadRefetchMs`: every 20 s during downloads or checks,
/// otherwise once the next failed download's retry is due (never sooner
/// than 20 s), otherwise not at all (`None`).
pub fn playlist_auto_download_refetch_ms(
    tracks: &[PlaylistTrackEntry],
    tidal_queued: Option<u32>,
    tidal_retry_at: Option<&str>,
    quality: Option<TidalQualityCheck>,
    now_ms: i64,
) -> Option<u64> {
    if playlist_tidal_queued(tracks, tidal_queued) > 0 || quality.is_some_and(|q| q.pending > 0) {
        return Some(PLAYLIST_AUTO_DOWNLOAD_REFRESH_MS);
    }
    let retry_at = dates::parse(tidal_retry_at?)?;
    Some(((retry_at - now_ms).max(0) as u64).max(PLAYLIST_AUTO_DOWNLOAD_REFRESH_MS))
}

/// `removePlaylistEntry`: the list after removing the row at `position`;
/// every later row moves up one, like the server. Unchanged when no row has
/// that position (the server answers 404).
pub fn remove_playlist_entry<T: Positioned>(entries: &[T], position: u32) -> Vec<T> {
    if !entries.iter().any(|e| e.position() == position) {
        return entries.to_vec();
    }
    entries
        .iter()
        .filter(|e| e.position() != position)
        .map(|e| {
            let mut e = e.clone();
            if e.position() > position {
                e.set_position(e.position() - 1);
            }
            e
        })
        .collect()
}

/// `movePlaylistEntry`: the list after dragging the row at index `from` to
/// index `to`; the rows go back into the same set of slots.
pub fn move_playlist_entry<T: Positioned>(entries: &[T], from: usize, to: usize) -> Vec<T> {
    if from == to || from >= entries.len() || to >= entries.len() {
        return entries.to_vec();
    }
    let mut moved = entries.to_vec();
    let entry = moved.remove(from);
    moved.insert(to, entry);
    let mut slots: Vec<u32> = entries.iter().map(Positioned::position).collect();
    slots.sort_unstable();
    for (e, slot) in moved.iter_mut().zip(slots) {
        e.set_position(slot);
    }
    moved
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::PlaylistTracks;

    #[derive(Clone, Debug, PartialEq)]
    struct Row {
        position: u32,
        id: String,
    }
    impl Positioned for Row {
        fn position(&self) -> u32 {
            self.position
        }
        fn set_position(&mut self, p: u32) {
            self.position = p;
        }
    }

    fn rows(positions: &[u32]) -> Vec<Row> {
        positions.iter().map(|&p| Row { position: p, id: format!("p{p}") }).collect()
    }

    fn pairs(rows: &[Row]) -> Vec<(&str, u32)> {
        rows.iter().map(|r| (r.id.as_str(), r.position)).collect()
    }

    #[test]
    fn removal_moves_later_rows_up() {
        assert_eq!(pairs(&remove_playlist_entry(&rows(&[0, 1, 2, 3]), 1)), [("p0", 0), ("p2", 1), ("p3", 2)]);
    }

    #[test]
    fn removal_keeps_hidden_gaps() {
        let next = remove_playlist_entry(&rows(&[0, 2, 3]), 0);
        assert_eq!(pairs(&next), [("p2", 1), ("p3", 2)]);
        assert_eq!(pairs(&remove_playlist_entry(&next, 1)), [("p3", 1)]);
        let before = rows(&[0, 1, 2]);
        let after = remove_playlist_entry(&before, 2);
        assert_eq!(after[..], before[..2]);
        assert_eq!(remove_playlist_entry(&rows(&[0, 2]), 1), rows(&[0, 2]));
    }

    #[test]
    fn moves_into_the_same_slots() {
        assert_eq!(pairs(&move_playlist_entry(&rows(&[0, 1, 2]), 0, 2)), [("p1", 0), ("p2", 1), ("p0", 2)]);
        assert_eq!(pairs(&move_playlist_entry(&rows(&[0, 2, 5]), 2, 0)), [("p5", 0), ("p0", 2), ("p2", 5)]);
        let before = rows(&[0, 1]);
        assert_eq!(move_playlist_entry(&before, 1, 1), before);
        assert_eq!(move_playlist_entry(&before, 0, 2), before);
        assert_eq!(PLAYLIST_AUTO_DOWNLOAD_REFRESH_MS, 20_000);
    }

    fn data(sources: &[Option<TrackSource>], queued: Option<u32>, retry: Option<&str>) -> PlaylistTracks {
        PlaylistTracks {
            tracks: sources
                .iter()
                .map(|s| PlaylistTrackEntry { source: *s, ..serde_json::from_str(r#"{"position":0,"track_id":"t","title":"x"}"#).unwrap() })
                .collect(),
            tidal_queued: queued,
            tidal_quality_check: None,
            tidal_retry_at: retry.map(Into::into),
        }
    }

    const T: Option<TrackSource> = Some(TrackSource::Tidal);

    fn queued(d: &PlaylistTracks) -> u32 {
        playlist_tidal_queued(&d.tracks, d.tidal_queued)
    }

    fn refetch(d: &PlaylistTracks, now: i64) -> Option<u64> {
        playlist_auto_download_refetch_ms(&d.tracks, d.tidal_queued, d.tidal_retry_at.as_deref(), d.tidal_quality_check, now)
    }

    #[test]
    fn queued_counts() {
        assert_eq!(queued(&data(&[T, T], Some(1), None)), 1);
        assert_eq!(queued(&data(&[T, T], Some(0), None)), 0);
        assert_eq!(queued(&data(&[T, T], None, None)), 2);
        assert_eq!(queued(&data(&[T, Some(TrackSource::Local), None, T], None, None)), 2);
        assert_eq!(queued(&data(&[], None, None)), 0);
        assert_eq!(playlist_tidal_queued(&[], None), 0);
    }

    #[test]
    fn quality_checks_poll_until_finished_even_when_no_downloads_are_queued() {
        let mut d = data(&[], Some(0), None);
        let mut check = TidalQualityCheck::default();
        assert_eq!(tidal_quality_summary(check), "No saved TIDAL downloads to check.");
        check.total = 3;
        check.pending = 2;
        d.tidal_quality_check = Some(check);
        assert_eq!(queued(&d), 0);
        assert_eq!(refetch(&d, 0), Some(20_000));
        assert_eq!(tidal_quality_summary(check), "Checking quality… 1 of 3 checked.");
        check.pending = 0;
        check.upgraded = 1;
        check.failed = 1;
        d.tidal_quality_check = Some(check);
        assert_eq!(refetch(&d, 0), None);
        assert_eq!(tidal_quality_summary(check), "Last check · 3 tracks · 1 upgraded · 1 failed. Try again.");
    }

    #[test]
    fn refetch_timing() {
        let now = dates::parse("2026-10-02T12:00:00Z").unwrap();
        assert_eq!(refetch(&data(&[], Some(3), None), now), Some(20_000));
        assert_eq!(
            refetch(&data(&[], Some(0), Some("2026-10-02T13:00:00Z")), now),
            Some(3_600_000)
        );
        assert_eq!(
            refetch(&data(&[], Some(0), Some("2026-10-02T11:59:59Z")), now),
            Some(20_000)
        );
        assert_eq!(refetch(&data(&[], Some(0), None), now), None);
        assert_eq!(playlist_auto_download_refetch_ms(&[], None, None, None, now), None);
    }
}
