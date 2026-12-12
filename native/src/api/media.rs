//! Media URLs: `core/src/api-media.ts`. Paths only; [`super::Client::url`]
//! adds the server.
//!
//! "Has a cover" is `has_cover != Some(false)`, not truthiness: album
//! payloads always send the flag, but track rows don't carry it at all, and
//! art derived from a track (an artist's releases, an artist image) must
//! still be tried. Only an explicit false skips the request.

use std::borrow::Cow;
use std::fmt::Write;

use serde::{Deserialize, Serialize};

use super::client::{ApiResult, Client, query, seg};
use super::types::{TrackListItem, TrackSource};

pub fn stream_path(id: &str) -> String {
    format!("/api/tracks/{}/stream", seg(id))
}

/// A track's file to save: tagged by the server with the track's metadata
/// and cover.
pub fn download_stream_path(id: &str) -> String {
    format!("/api/tracks/{}/stream?download=1", seg(id))
}

/// `probeStreamUrl`: what tells a track's file type without the server
/// building a download: a local track's stored file, or for a TIDAL track
/// its assembled download (playback serves an HLS playlist).
pub fn probe_stream_path(id: &str) -> String {
    if id.to_ascii_lowercase().starts_with("tidal:") { download_stream_path(id) } else { stream_path(id) }
}

fn with_cover_size(path: &str, size: Option<u32>, version: Option<&str>) -> String {
    let mut q = Vec::new();
    if let Some(s) = size.filter(|s| *s > 0) {
        q.push(format!("size={s}"));
    }
    if let Some(v) = version.filter(|v| !v.is_empty()) {
        q.push(format!("v={}", urlencoding::encode(v)));
    }
    if q.is_empty() { path.to_string() } else { format!("{path}?{}", q.join("&")) }
}

pub fn cover_path(track_id: &str, size: Option<u32>) -> String {
    with_cover_size(&format!("/api/tracks/{}/cover", seg(track_id)), size, None)
}

pub fn album_cover_path(album_id: &str, size: Option<u32>, version: Option<&str>) -> String {
    with_cover_size(&format!("/api/albums/{}/cover", seg(album_id)), size, version)
}

pub fn playlist_cover_path(id: &str, version: &str, size: Option<u32>) -> String {
    let base = format!("/api/playlists/{}/cover?v={}", seg(id), urlencoding::encode(version));
    match size.filter(|s| *s > 0) {
        Some(s) => format!("{base}&size={s}"),
        None => base,
    }
}

/// `resolveCoverUrl`: resize the server's own cover endpoints, leave signed
/// and external URLs alone.
pub fn resolve_cover(url: &str, size: Option<u32>) -> String {
    match size.filter(|s| *s > 0) {
        Some(s) if url.starts_with("/api/") && !url.contains("sig=") => {
            let (path, query) = url.split_once('?').unwrap_or((url, ""));
            let mut out = String::with_capacity(url.len() + 16);
            out.push_str(path);
            out.push('?');
            for param in query.split('&').filter(|p| !p.is_empty() && !p.starts_with("size=")) {
                out.push_str(param);
                out.push('&');
            }
            write!(out, "size={s}").unwrap();
            out
        }
        _ => url.to_string(),
    }
}

fn cover_endpoint(path: &str) -> bool {
    if path == "/api/covers/remote" { return true; }
    let Some(path) = path.strip_prefix("/api/").and_then(|s| s.strip_suffix("/cover")) else { return false };
    matches!(path.split_once('/'), Some(("albums" | "tracks" | "playlists", id)) if !id.is_empty() && !id.contains('/'))
}

fn cover_size(pixels: u32) -> u32 {
    [64, 128, 256, 384, 512, 768].into_iter().find(|&n| n >= pixels).unwrap_or(1024)
}

/// The decoded cache key already includes the device dimensions. On a
/// row hit, skip adding a size that those dimensions determine anyway.
pub fn thumbnail_key(url: &str, pixels: u32) -> Cow<'_, str> {
    let Some((path, query)) = url.split_once('?') else { return Cow::Borrowed(url) };
    if let Some(size) = query.strip_prefix("size=").and_then(|s| s.parse::<u32>().ok())
        && size <= cover_size(pixels) && !path.contains('#') && cover_endpoint(path)
    {
        return Cow::Borrowed(path);
    }
    thumbnail_url(url, pixels)
}

/// Request a thumbnail for a device-sized view. The server rounds every
/// requested edge up to this same ladder (`roundCoverSize`). Share its URL
/// between different views, preserving versions and explicit larger sizes.
/// Only rewrite known, unsigned endpoints and their known parameters.
pub fn thumbnail_url(url: &str, pixels: u32) -> Cow<'_, str> {
    let (path, query) = url.split_once('?').unwrap_or((url, ""));
    if !cover_endpoint(path) || url.contains('#') {
        return Cow::Borrowed(url);
    }
    let mut explicit = None;
    for param in query.split('&').filter(|p| !p.is_empty()) {
        match param.split_once('=') {
            Some(("size", value)) if explicit.is_none() => {
                let Ok(n) = value.parse::<u32>() else { return Cow::Borrowed(url) };
                explicit = Some(n);
            }
            Some(("v" | "url", _)) => {}
            _ => return Cow::Borrowed(url),
        }
    }
    let wanted = pixels.max(explicit.unwrap_or(0));
    let size = cover_size(wanted);
    if explicit == Some(size) && query.rsplit('&').next().is_some_and(|s| s.starts_with("size=")) {
        return Cow::Borrowed(url);
    }
    Cow::Owned(resolve_cover(url, Some(size)))
}

/// `trackCoverUrl`.
pub fn track_cover(id: &str, album_id: Option<&str>, cover_url: Option<&str>, size: Option<u32>) -> String {
    if let Some(u) = cover_url.filter(|u| !u.is_empty()) {
        return resolve_cover(u, size);
    }
    match album_id.filter(|a| !a.is_empty()) {
        Some(a) => album_cover_path(a, size, None),
        None => cover_path(id, size),
    }
}

impl TrackListItem {
    /// `trackCoverUrl(track, size)`: the track's cover at `size` px (the
    /// server's full size without one).
    pub fn cover_at(&self, size: Option<u32>) -> String {
        track_cover(&self.id, self.album_id.as_deref(), self.cover_url.as_deref(), size)
    }
}

/// `trackArtUrl`: None when the payload says there's no art.
pub fn track_art(
    id: &str,
    album_id: Option<&str>,
    cover_url: Option<&str>,
    has_cover: Option<bool>,
    size: Option<u32>,
) -> Option<String> {
    if cover_url.is_none_or(str::is_empty) && has_cover == Some(false) {
        return None;
    }
    Some(track_cover(id, album_id, cover_url, size))
}

/// `albumArtUrl`.
pub fn album_art(
    id: &str,
    has_cover: Option<bool>,
    cover_url: Option<&str>,
    source: Option<TrackSource>,
    size: Option<u32>,
    version: Option<&str>,
) -> Option<String> {
    if let Some(u) = cover_url.filter(|u| !u.is_empty()) {
        return Some(resolve_cover(u, size));
    }
    if source == Some(TrackSource::Tidal) || has_cover == Some(false) {
        return None;
    }
    Some(album_cover_path(id, size, version))
}

/// `playlistArtUrl`.
pub fn playlist_art(p: &super::types::Playlist, size: Option<u32>) -> Option<String> {
    if let Some(v) = p.custom_cover.as_deref().filter(|v| !v.is_empty()) {
        return Some(playlist_cover_path(&p.id, v, size));
    }
    let c = p.cover.as_ref()?;
    Some(track_cover(&c.track_id, c.album_id.as_deref(), c.cover_url.as_deref(), size))
}

/// `artistImageUrl`: the artist's own picture, else the cover of its first
/// track that may have art.
pub fn artist_image(artist_cover: Option<&str>, tracks: &[TrackListItem], size: Option<u32>) -> Option<String> {
    if let Some(u) = artist_cover.filter(|u| !u.is_empty()) {
        return Some(resolve_cover(u, size));
    }
    Some(tracks.iter().find(|t| t.has_cover != Some(false))?.cover_at(size))
}

/// A cover URL anyone can load until `expires_at` (Unix seconds), for
/// Discord presence.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize, Default)]
pub struct SignedCoverUrl {
    pub url: String,
    #[serde(default)]
    pub expires_at: i64,
}

/// `signAlbumCoverUrl`.
pub fn sign_album_cover(c: &Client, album_id: &str) -> ApiResult<SignedCoverUrl> {
    c.get(&format!("/api/covers/sign{}", query(&[("album_id", Some(album_id.to_string()))])))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn track(id: &str, album_id: Option<&str>, has_cover: Option<bool>) -> TrackListItem {
        TrackListItem { id: id.into(), album_id: album_id.map(Into::into), has_cover, ..Default::default() }
    }

    // artwork.test.ts: albumCoverUrl
    #[test]
    fn thumbnails_follow_the_device_scale_and_server_ladder() {
        for (n, want) in [(32, 64), (64, 64), (65, 128), (180, 256), (304, 384), (390, 512), (520, 768), (9000, 1024)] {
            assert_eq!(thumbnail_url("/api/tracks/t/cover", n), format!("/api/tracks/t/cover?size={want}"));
        }
        assert_eq!(thumbnail_url("/api/albums/a/cover?size=64", 96), "/api/albums/a/cover?size=128");
        assert_eq!(thumbnail_url("/api/albums/a/cover?size=200&v=a%2Bb", 64), "/api/albums/a/cover?v=a%2Bb&size=256");
        assert_eq!(thumbnail_url("/api/playlists/p/cover?v=3", 32), "/api/playlists/p/cover?v=3&size=64");
        let remote = "/api/covers/remote?url=https%3A%2F%2Fcdn%2Fcover%3Fsize%3D320";
        assert_eq!(thumbnail_url(remote, 120), format!("{remote}&size=128"));
        assert!(matches!(thumbnail_url("/api/albums/a/cover?size=64", 32), Cow::Borrowed(_)));
        assert_eq!(thumbnail_key("/api/albums/a/cover?size=64", 32), "/api/albums/a/cover");
        assert_eq!(thumbnail_key("/api/albums/a/cover?size=128", 32), "/api/albums/a/cover?size=128");
        assert_eq!(thumbnail_key("/api/albums/a/cover?size=64&v=1", 32), "/api/albums/a/cover?v=1&size=64");
        assert_eq!(thumbnail_key("https://cdn/a?size=64", 32), "https://cdn/a?size=64");
    }

    #[test]
    fn signed_external_and_unknown_cover_urls_are_opaque() {
        for raw in [
            "https://cdn/a/cover", "/api/public/covers/album/1?sig=s", "/api/albums/a/cover?sig=s",
            "/api/tracks/t/cover?SIG=x", "/api/albums/a/cover?%73ig=x", "/api/other/t/cover", "/api/tracks/t/cover?v=3#x",
            "/api/playlists/p/cover?size=big", "/api/playlists/p/cover?size=32&size=256",
        ] {
            assert_eq!(thumbnail_url(raw, 32), raw);
        }
    }

    #[test]
    fn album_cover_takes_a_size_and_version() {
        assert_eq!(album_cover_path("a1", None, None), "/api/albums/a1/cover");
        assert_eq!(album_cover_path("a1", Some(300), None), "/api/albums/a1/cover?size=300");
        assert_eq!(album_cover_path("a1", None, Some("1700")), "/api/albums/a1/cover?v=1700");
        assert_eq!(album_cover_path("a1", Some(300), Some("1700")), "/api/albums/a1/cover?size=300&v=1700");
        assert_eq!(album_cover_path("a1", Some(0), Some("")), "/api/albums/a1/cover");
        let c = Client::new("https://music.example", None);
        assert_eq!(c.url(&album_cover_path("a 1", Some(64), None)), "https://music.example/api/albums/a%201/cover?size=64");
    }

    // artwork.test.ts: albumArtUrl
    #[test]
    fn album_art_prefers_remote_covers() {
        assert_eq!(
            album_art("a1", Some(false), Some("/api/covers/remote?u=x"), None, Some(64), None).as_deref(),
            Some("/api/covers/remote?u=x&size=64")
        );
        assert_eq!(
            album_art("a1", None, Some("https://cdn.example/c.jpg"), None, Some(64), None).as_deref(),
            Some("https://cdn.example/c.jpg")
        );
        assert_eq!(album_art("a1", Some(true), None, None, Some(64), None).as_deref(), Some("/api/albums/a1/cover?size=64"));
        assert_eq!(album_art("a1", None, None, None, Some(64), None).as_deref(), Some("/api/albums/a1/cover?size=64"));
        assert_eq!(album_art("a1", Some(false), None, None, Some(64), None), None);
        assert_eq!(album_art("tidal:9", None, None, Some(TrackSource::Tidal), None, None), None);
        assert_eq!(
            album_art("9", None, Some("/api/covers/remote?u=y"), Some(TrackSource::Tidal), None, None).as_deref(),
            Some("/api/covers/remote?u=y")
        );
        assert_eq!(album_art("a1", Some(true), None, None, None, Some("5")).as_deref(), Some("/api/albums/a1/cover?v=5"));
    }

    // artwork.test.ts: trackArtUrl
    #[test]
    fn track_art_skips_tracks_without_art() {
        assert_eq!(track_art("t1", Some("a1"), None, Some(false), None), None);
        assert_eq!(track_art("t1", Some("a1"), None, None, Some(64)).as_deref(), Some("/api/albums/a1/cover?size=64"));
        assert_eq!(track_art("t1", None, None, None, Some(64)).as_deref(), Some("/api/tracks/t1/cover?size=64"));
        assert_eq!(
            track_art("t1", None, Some("/api/covers/remote?u=z"), Some(false), None).as_deref(),
            Some("/api/covers/remote?u=z")
        );
    }

    // artwork.test.ts: artistImageUrl
    #[test]
    fn artist_image_borrows_a_track_cover() {
        assert_eq!(
            artist_image(Some("/api/covers/remote?u=a"), &[track("t1", None, None)], Some(128)).as_deref(),
            Some("/api/covers/remote?u=a&size=128")
        );
        assert_eq!(
            artist_image(None, &[track("t1", None, Some(false)), track("t2", Some("a2"), None)], Some(128)).as_deref(),
            Some("/api/albums/a2/cover?size=128")
        );
        assert_eq!(artist_image(None, &[track("t1", Some("a1"), None)], None).as_deref(), Some("/api/albums/a1/cover"));
        assert_eq!(artist_image(None, &[], None), None);
        assert_eq!(artist_image(Some(""), &[track("t1", None, Some(false))], None), None);
    }

    // api.test.ts: cover URL resolution, track file URLs
    #[test]
    fn urls_resolve_against_the_server() {
        let c = Client::new("https://music.example/", None);
        assert_eq!(c.url(&resolve_cover("/api/covers/remote?url=tidal", None)), "https://music.example/api/covers/remote?url=tidal");
        assert_eq!(c.url(&resolve_cover("https://resources.tidal.com/cover.jpg", None)), "https://resources.tidal.com/cover.jpg");
        let id = "0b2f6c3e-0000-4000-8000-000000000000";
        assert_eq!(c.url(&download_stream_path(id)), format!("https://music.example/api/tracks/{id}/stream?download=1"));
        assert_eq!(c.url(&download_stream_path("tidal:123")), "https://music.example/api/tracks/tidal%3A123/stream?download=1");
        assert_eq!(c.url(&probe_stream_path(id)), format!("https://music.example/api/tracks/{id}/stream"));
        assert_eq!(c.url(&probe_stream_path("tidal:123")), "https://music.example/api/tracks/tidal%3A123/stream?download=1");
    }
}
