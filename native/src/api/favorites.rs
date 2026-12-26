//! Favorites (`favorite`, `unfavorite`, `listFavorites`). The optimistic
//! toggle state lives in `pages::favorites`.

use super::client::{ApiError, ApiResult, Behavior, Body, Client, ErrorKind, seg};
use super::types::TrackListItem;

/// The server's largest page; fewer round trips for long lists.
const FAVORITES_PAGE: usize = 500;
/// Servers predating `limit=all` parse that limit as zero.
const DEFAULT_PAGE: usize = 200;
/// Keep the extra JSON allocation bounded. Larger libraries can still
/// populate the same ordered list through the original 500-row reader.
const SNAPSHOT_BYTES: usize = 8 << 20;

pub fn favorite(c: &Client, id: &str) -> ApiResult<()> {
    c.post_void(&format!("/api/tracks/{}/favorite", seg(id)), None)
}

pub fn unfavorite(c: &Client, id: &str) -> ApiResult<()> {
    c.delete_void(&format!("/api/tracks/{}/favorite", seg(id)))
}

/// The most recent favorite, in the same representation as the list.
pub fn newest(c: &Client) -> ApiResult<Vec<TrackListItem>> {
    c.get_list("/api/favorites?limit=1&offset=0")
}

/// Every favorite, most recent first, page after page until one comes
/// back short.
pub fn list_favorites(c: &Client) -> ApiResult<Vec<TrackListItem>> {
    Ok(pages(c, None, None)?.unwrap_or_default())
}

pub struct Refresh {
    /// None preserves the current rows, heart index and playing snapshot.
    pub rows: Option<Vec<TrackListItem>>,
    /// Only a complete, tagged response supports future conditional reads.
    pub etag: Option<String>,
}

/// Try the single-snapshot route once per refresh until this session needs
/// pages. A dropped or slow transfer can still succeed in smaller pieces.
/// Keep HTTP refusals, sign-out, cancellation and malformed JSON as errors.
pub fn refresh(c: &Client, old: Option<&[TrackListItem]>, etag: Option<&str>, paged: bool) -> ApiResult<Refresh> {
    let mut first = None;
    if !paged {
        let tag = etag.filter(|_| old.is_some());
        let headers = tag.map(|t| ("If-None-Match", t));
        let behavior = Behavior { allow_not_modified: tag.is_some(), body_limit: Some(SNAPSHOT_BYTES), ..Default::default() };
        match c.request("GET", "/api/favorites?limit=all", Body::None, headers.as_slice(), &behavior) {
            Ok(reply) if reply.status == 304 => {
                if reply.etag.is_some() && reply.etag.as_deref() != tag {
                    return Err(ApiError::local(304, "Unexpected favorites validator."));
                }
                return Ok(Refresh { rows: None, etag: tag.map(str::to_owned) });
            }
            Ok(reply) if reply.status == 200 => {
                let rows = reply.json_list()?;
                let etag = reply.etag.filter(|t| {
                    let opaque = t.strip_prefix("W/").unwrap_or(t);
                    opaque.strip_prefix('"').and_then(|s| s.strip_suffix('"')).is_some_and(|s| !s.contains('"'))
                });
                if rows.len() == DEFAULT_PAGE {
                    // Even a proxy-added ETag on a default page must not
                    // turn it into a complete list. Continue at row 200.
                    first = Some(rows);
                } else if etag.is_some() || rows.len() < DEFAULT_PAGE {
                    let changed = old != Some(rows.as_slice());
                    return Ok(Refresh { rows: changed.then_some(rows), etag });
                }
                // A long untagged answer is ambiguous. Start over at zero.
            }
            Ok(reply) => return Err(ApiError::local(reply.status, "Unexpected favorites response.")),
            Err(e) if matches!(e.kind, ErrorKind::Timeout | ErrorKind::Network)
                || (e.kind == ErrorKind::Local && e.status == 413) => {}
            Err(e) => return Err(e),
        }
    }
    Ok(Refresh { rows: pages(c, old, first)?, etag: None })
}

/// A warm read still checks every page, including its order and metadata.
/// Release each matching page immediately. Materialize the prefix only if
/// the result actually differs from the snapshot on screen.
fn pages(
    c: &Client,
    mut old: Option<&[TrackListItem]>,
    mut first: Option<Vec<TrackListItem>>,
) -> ApiResult<Option<Vec<TrackListItem>>> {
    let mut tracks = Vec::new();
    let mut offset = 0;
    loop {
        let (page, limit) = match first.take() {
            Some(page) => (page, DEFAULT_PAGE),
            None => {
                let path = format!("/api/favorites?limit={FAVORITES_PAGE}&offset={offset}");
                let reply = c.send("GET", &path, Body::None)?;
                if reply.status != 200 { return Err(ApiError::local(reply.status, "Unexpected favorites page.")); }
                (reply.json_list()?, FAVORITES_PAGE)
            }
        };
        let n = page.len();
        if let Some(rows) = old && rows.get(offset..offset + n) == Some(&page) {
            if n < limit {
                return Ok((rows.len() != offset + n).then(|| rows[..offset + n].to_vec()));
            }
        } else {
            if let Some(rows) = old.take() {
                tracks.reserve_exact(rows.len().max(offset + n));
                tracks.extend_from_slice(&rows[..offset]);
            }
            tracks.extend(page);
            if n < limit { return Ok(Some(tracks)); }
        }
        offset += n;
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res};

    fn rows(from: usize, n: usize) -> String {
        let items: Vec<String> = (from..from + n).map(|i| format!(r#"{{"id":"{i}","title":"t"}}"#)).collect();
        format!("[{}]", items.join(","))
    }

    // api.test.ts: complete favorites
    #[test]
    fn includes_favorites_beyond_the_default_page() {
        let server = MockServer::start(vec![Res::json(&rows(0, 500)), Res::json(&rows(500, 17))]);
        assert_eq!(list_favorites(&server.client()).unwrap().len(), 517);
        let paths: Vec<String> = server.requests().into_iter().map(|r| r.path).collect();
        assert_eq!(paths, ["/api/favorites?limit=500&offset=0", "/api/favorites?limit=500&offset=500"]);
    }

    #[test]
    fn warm_pages_check_a_shorter_list_and_changes_beyond_the_first_page() {
        let page = || Res::json(&rows(0, 500));
        let server = MockServer::start(vec![
            page(), Res::json(&rows(500, 2)),
            page(), Res::json("[]"),
            page(), Res::json(&rows(501, 2)),
        ]);
        let old: Vec<TrackListItem> = serde_json::from_str(&rows(0, 502)).unwrap();
        let client = server.client();
        assert_eq!(pages(&client, Some(&old), None).unwrap(), None);
        assert_eq!(pages(&client, Some(&old), None).unwrap().unwrap(), old[..500]);
        let changed = pages(&client, Some(&old), None).unwrap().unwrap();
        assert_eq!(changed[..500], old[..500]);
        assert_eq!(changed[500].id, "501");
        assert_eq!(changed[501].id, "502");
    }

    #[test]
    fn a_full_default_page_needs_a_tail_even_if_a_proxy_added_a_tag() {
        let server = MockServer::start(vec![
            Res::json(&rows(0, 200)).header("ETag", "\"proxy\""),
            Res::json(&rows(200, 500)), Res::json(&rows(700, 1)),
        ]);
        let data = refresh(&server.client(), None, None, false).unwrap();
        assert_eq!(data.etag, None);
        let full: Vec<TrackListItem> = serde_json::from_str(&rows(0, 701)).unwrap();
        assert_eq!(data.rows.unwrap(), full);
        let paths: Vec<_> = server.requests().into_iter().map(|r| r.path).collect();
        assert_eq!(paths, ["/api/favorites?limit=all", "/api/favorites?limit=500&offset=200", "/api/favorites?limit=500&offset=700"]);
    }

    #[test]
    fn untagged_long_replies_and_oversized_bodies_restart_at_page_zero() {
        for answer in [
            Res::json(&rows(10, 500)),
            Res::json("[]").bytes(vec![b' '; SNAPSHOT_BYTES + 1]).header("ETag", "\"large\""),
        ] {
            let server = MockServer::start(vec![answer, Res::json(&rows(0, 2))]);
            let data = refresh(&server.client(), None, None, false).unwrap();
            assert_eq!(data.etag, None);
            assert_eq!(data.rows.unwrap().len(), 2);
            assert_eq!(server.requests()[1].path, "/api/favorites?limit=500&offset=0");
        }
    }

    #[test]
    fn a_304_without_a_snapshot_and_a_failed_tail_are_errors() {
        let server = MockServer::start(vec![Res::new(304), Res::json(&rows(0, 200)), Res::new(500)]);
        let client = server.client();
        assert!(refresh(&client, None, Some("\"stale\""), false).is_err());
        assert_eq!(server.requests()[0].header("If-None-Match"), None);
        assert!(refresh(&client, None, None, false).is_err());
        assert_eq!(server.requests().len(), 3);
    }
}
