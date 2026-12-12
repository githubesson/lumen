//! Favorites (`favorite`, `unfavorite`, `listFavorites`). The optimistic
//! toggle state lives in `pages::favorites`.

use super::client::{ApiResult, Client, seg};
use super::types::TrackListItem;

/// The server's largest page; fewer round trips for long lists.
const FAVORITES_PAGE: usize = 500;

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
    Ok(list_if_changed(c, None)?.unwrap_or_default())
}

/// A warm read still checks every page, including its order and metadata.
/// Release each matching page immediately. Materialize the prefix only if
/// the result actually differs from the snapshot on screen.
pub fn list_if_changed(c: &Client, mut old: Option<&[TrackListItem]>) -> ApiResult<Option<Vec<TrackListItem>>> {
    let mut tracks = Vec::new();
    let mut offset = 0;
    loop {
        let page: Vec<TrackListItem> = c.get_list(&format!("/api/favorites?limit={FAVORITES_PAGE}&offset={offset}"))?;
        let n = page.len();
        if let Some(rows) = old && rows.get(offset..offset + n) == Some(&page) {
            if n < FAVORITES_PAGE {
                return Ok((rows.len() != offset + n).then(|| rows[..offset + n].to_vec()));
            }
        } else {
            if let Some(rows) = old.take() {
                tracks.reserve_exact(rows.len().max(offset + n));
                tracks.extend_from_slice(&rows[..offset]);
            }
            tracks.extend(page);
            if n < FAVORITES_PAGE { return Ok(Some(tracks)); }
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
        assert_eq!(list_if_changed(&client, Some(&old)).unwrap(), None);
        assert_eq!(list_if_changed(&client, Some(&old)).unwrap().unwrap(), old[..500]);
        let changed = list_if_changed(&client, Some(&old)).unwrap().unwrap();
        assert_eq!(changed[..500], old[..500]);
        assert_eq!(changed[500].id, "501");
        assert_eq!(changed[501].id, "502");
    }
}
