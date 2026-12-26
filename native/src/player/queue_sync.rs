//! `core/src/player/queue-sync.ts`: the bounded window of the play order a
//! device publishes with its activity, so others can show and jump in it.

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};

use crate::api::{TrackListItem, TrackSource};

use super::core::Repeat;
use super::queue::Queue;

/// Must match `playbackSocketReadLimit` in the backend's `activity.go`.
pub const PLAYBACK_SOCKET_MAX_BYTES: usize = 64 * 1024;

/// `PlaybackQueueSnapshot`: indices in commands are absolute.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct QueueSnapshot {
    pub revision: String,
    #[serde(default)]
    pub tracks: Vec<TrackListItem>,
    #[serde(default)]
    pub index: usize,
    #[serde(default)]
    pub offset: usize,
    #[serde(default)]
    pub total: usize,
    #[serde(default)]
    pub shuffle: bool,
    #[serde(default = "off")]
    pub repeat: String,
}

fn off() -> String {
    "off".into()
}

impl QueueSnapshot {
    pub fn repeat(&self) -> Repeat {
        Repeat::parse(&self.repeat).unwrap_or_default()
    }
}

/// `compactRemoteTrack`: the fields another device needs (and the server's
/// strict decoder accepts), without empty ones.
pub fn compact_track(t: &TrackListItem) -> Value {
    let mut m = Map::new();
    let mut put = |k: &str, v: Value| {
        m.insert(k.into(), v);
    };
    put("id", json!(t.id));
    let opt = |v: &Option<String>| v.as_ref().map(|s| json!(s));
    if let Some(v) = opt(&t.db_track_id) {
        put("db_track_id", v);
    }
    // A source this client doesn't know isn't echoed back.
    match t.source {
        Some(TrackSource::Local) => put("source", json!("local")),
        Some(TrackSource::Tidal) => put("source", json!("tidal")),
        Some(TrackSource::Other) | None => {}
    }
    for (k, v) in [("source_id", &t.source_id), ("source_album_id", &t.source_album_id)] {
        if let Some(v) = opt(v) {
            put(k, v);
        }
    }
    put("title", json!(t.title));
    for (k, v) in [("album_id", &t.album_id), ("album_title", &t.album_title)] {
        if let Some(v) = opt(v) {
            put(k, v);
        }
    }
    if let Some(n) = t.track_no {
        put("track_no", json!(n));
    }
    put("duration_ms", json!(t.duration_ms));
    for (k, v) in [("artist", &t.artist), ("aka", &t.aka)] {
        if let Some(v) = opt(v) {
            put(k, v);
        }
    }
    for (k, v) in [("favorited", t.favorited), ("has_cover", t.has_cover)] {
        if let Some(v) = v {
            put(k, json!(v));
        }
    }
    if let Some(v) = opt(&t.cover_url) {
        put("cover_url", v);
    }
    if let Some(v) = t.owned {
        put("owned", json!(v));
    }
    Value::Object(m)
}

pub(super) const WINDOW_LEN: usize = 50;
pub(super) const WINDOW_BEFORE: usize = 24;

/// The tracks a device shares of its play order (the queue snapshot, or the
/// queue a `play_track` command sends): at most 50 around entry `index` of
/// `len`, 24 before it where there are enough after.
pub fn queue_window(index: usize, len: usize) -> std::ops::Range<usize> {
    let start = index.saturating_sub(WINDOW_BEFORE).min(len.saturating_sub(WINDOW_LEN));
    start..(start + WINDOW_LEN).min(len)
}

/// `buildPlaybackQueueSnapshot`: a contiguous window of at most 50 tracks
/// holding the current one, trimmed from its farther edge to fit
/// `max_bytes`. The returned range covers all byte budgets that select
/// this exact snapshot. None when even the current track alone can't fit.
pub fn build_snapshot(
    queue: &Queue,
    index: usize,
    shuffle: bool,
    repeat: Repeat,
    revision: &str,
    max_bytes: usize,
) -> Option<(Value, std::ops::Range<usize>)> {
    let len = queue.len();
    if index >= len && len != 0 { return None; }
    let window = queue_window(index, len);
    let mut offset = window.start;
    let mut rel = if len > 0 { index - offset } else { 0 };
    let mut tracks: Vec<Value> = window.map(|i| compact_track(&queue[i])).collect();
    let mut snapshot = json!({
        "revision": revision, "tracks": [], "index": 0, "offset": 0,
        "total": len, "shuffle": shuffle, "repeat": repeat.as_str()
    });
    // The empty envelope already includes both array brackets. Only the
    // index and offset change width as the farther edge is trimmed.
    let fixed = snapshot.to_string().len() - 2;
    let digits = |n: usize| n.max(1).ilog10() as usize + 1;
    let sizes: Vec<_> = tracks.iter().map(|t| t.to_string().len()).collect();
    let mut bytes = sizes.iter().sum::<usize>();
    let (mut begin, mut end) = (0, tracks.len());
    // The last rejected window is the next one we could send if the
    // activity envelope shrinks. This includes restoring optional fields.
    let mut next_size = usize::MAX;
    let size = loop {
        let n = end - begin;
        let envelope = fixed + digits(offset) + digits(rel) + n.saturating_sub(1);
        if envelope + bytes <= max_bytes { break envelope + bytes; }
        next_size = envelope + bytes;
        if n == 0 { return None; }
        if n == 1 {
            // Strip optional fields only as a last resort.
            let t = &mut tracks[begin];
            t.as_object_mut()?.retain(|k, _| matches!(k.as_str(), "id" | "title" | "duration_ms"));
            let size = envelope + t.to_string().len();
            if size > max_bytes { return None; }
            break size;
        }
        if rel > n - rel - 1 {
            bytes -= sizes[begin];
            begin += 1;
            rel -= 1;
            offset += 1;
        } else {
            end -= 1;
            bytes -= sizes[end];
        }
    };
    tracks.truncate(end);
    tracks.drain(..begin);
    snapshot["index"] = json!(rel);
    snapshot["offset"] = json!(offset);
    snapshot["tracks"] = Value::Array(tracks);
    Some((snapshot, size..next_size))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::player::core::track;

    fn queue(n: usize) -> Queue {
        (0..n).map(|i| track(&format!("t{i}"))).collect::<Vec<_>>().into()
    }

    #[test]
    fn windows_fifty_tracks_around_the_current_one() {
        let q = queue(200);
        let (s, budgets) = build_snapshot(&q, 100, true, Repeat::All, "r1", 60 * 1024).unwrap();
        assert_eq!(budgets, s.to_string().len()..usize::MAX);
        assert_eq!(s["offset"], 76);
        assert_eq!(s["index"], 24);
        assert_eq!(s["total"], 200);
        assert_eq!(s["tracks"].as_array().unwrap().len(), 50);
        assert_eq!(s["tracks"][24]["id"], "t100");
        assert_eq!(s["repeat"], "all");
        let (s, _) = build_snapshot(&q, 3, false, Repeat::Off, "r1", 60 * 1024).unwrap();
        assert_eq!((s["offset"].as_u64(), s["index"].as_u64()), (Some(0), Some(3)));
        let (s, _) = build_snapshot(&q, 199, false, Repeat::Off, "r1", 60 * 1024).unwrap();
        assert_eq!((s["offset"].as_u64(), s["index"].as_u64()), (Some(150), Some(49)));
        let (empty, _) = build_snapshot(&queue(0), 0, false, Repeat::Off, "r", 1024).unwrap();
        assert_eq!(empty["tracks"].as_array().unwrap().len(), 0);
    }

    #[test]
    fn a_shuffled_snapshot_uses_the_play_order_at_the_absolute_offset() {
        let q = queue(200).shuffled(Some("t123"));
        let (s, _) = build_snapshot(&q, 129, true, Repeat::All, "r", 60 * 1024).unwrap();
        let offset = s["offset"].as_u64().unwrap() as usize;
        assert_eq!(offset + s["index"].as_u64().unwrap() as usize, 129);
        for (i, row) in s["tracks"].as_array().unwrap().iter().enumerate() {
            assert_eq!(row["id"], q[offset + i].id);
        }
    }

    #[test]
    fn trims_to_the_budget_keeping_the_current_track() {
        let q = queue(50);
        let (s, budgets) = build_snapshot(&q, 40, false, Repeat::Off, "r", 2000).unwrap();
        assert_eq!(budgets.start, s.to_string().len());
        assert!(budgets.contains(&2000));
        for size in [budgets.start - 1, budgets.start, budgets.end - 1, budgets.end] {
            let (other, _) = build_snapshot(&q, 40, false, Repeat::Off, "r", size).unwrap();
            assert_eq!(other == s, budgets.contains(&size));
        }
        let tracks = s["tracks"].as_array().unwrap();
        assert!(s.to_string().len() <= 2000);
        let at = s["index"].as_u64().unwrap() as usize;
        assert_eq!(tracks[at]["id"], "t40");
        assert_eq!(s["offset"].as_u64().unwrap() as usize + at, 40);
        // A lone track with heavy metadata is cut down to its essentials.
        let mut big = track("big");
        big.album_title = Some("x".repeat(5000));
        let q = Queue::from(vec![big]);
        let (s, budgets) = build_snapshot(&q, 0, false, Repeat::Off, "r", 600).unwrap();
        assert_eq!(s["tracks"][0].as_object().unwrap().len(), 3);
        let (full, _) = build_snapshot(&q, 0, false, Repeat::Off, "r", budgets.end).unwrap();
        assert_eq!(budgets, s.to_string().len()..full.to_string().len());
        assert!(full["tracks"][0]["album_title"].is_string());
        assert!(build_snapshot(&queue(1), 0, false, Repeat::Off, "r", 10).is_none());
    }

    #[test]
    fn compact_tracks_carry_only_known_fields() {
        let mut t = track("a");
        t.source = Some(TrackSource::Tidal);
        t.unavailable = Some(false);
        t.track_no = Some(3);
        let v = compact_track(&t);
        assert_eq!(v["source"], "tidal");
        assert_eq!(v["track_no"], 3);
        assert!(v.get("unavailable").is_none() && v.get("artist").is_none());
    }
}
