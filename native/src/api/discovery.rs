//! Discovery requests from `core/src/api.ts`. Only an explicit release
//! check sends the listener's top artists to the configured catalog.
use serde::Deserialize;

use super::{ApiResult, Client, TrackListItem, de::nullable, seg};

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
pub struct DiscoveryMix {
    pub id: String,
    pub title: String,
    pub subtitle: String,
    #[serde(default, deserialize_with = "nullable")]
    pub tracks: Vec<TrackListItem>,
    pub next_page: Option<u32>,
    pub station: Option<String>,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
pub struct DiscoveryHome {
    #[serde(default, deserialize_with = "nullable")]
    pub mixes: Vec<DiscoveryMix>,
    pub release_radar: DiscoveryMix,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
pub struct ReleaseCheck {
    #[serde(default, deserialize_with = "nullable")]
    pub tracks: Vec<TrackListItem>,
    #[serde(default, deserialize_with = "nullable")]
    pub warnings: Vec<String>,
}

pub fn get_discovery(c: &Client) -> ApiResult<DiscoveryHome> {
    c.get("/api/discovery")
}

pub fn check_releases(c: &Client) -> ApiResult<ReleaseCheck> {
    c.get("/api/discovery/releases")
}

pub fn get_song_radio(c: &Client, seed: &str, page: u32, station: Option<&str>) -> ApiResult<DiscoveryMix> {
    let cursor = station.map(|id| format!("&station={}", seg(id))).unwrap_or_default();
    c.get(&format!("/api/discovery/radio?seed={}&page={page}{cursor}", seg(seed)))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res};

    #[test]
    fn separate_release_lookup_and_encoded_station_seed() {
        let server = MockServer::start(vec![
            Res::json(r#"{"mixes":null,"release_radar":{"id":"release-radar","title":"Release Radar","subtitle":"","tracks":[]}}"#),
            Res::json(r#"{"tracks":null,"warnings":["One search failed."]}"#),
            Res::json(r#"{"id":"radio","title":"Station","subtitle":"","tracks":[{"id":"tidal:1","title":"Seed"}],"next_page":1}"#),
        ]);
        let client = server.client();
        let home = get_discovery(&client).unwrap();
        assert!(home.mixes.is_empty());
        assert_eq!(home.release_radar.next_page, None);
        assert_eq!(server.requests().len(), 1);
        assert_eq!(check_releases(&client).unwrap().warnings, ["One search failed."]);
        let radio = get_song_radio(&client, "tidal:1&x", 0, None).unwrap();
        assert_eq!(radio.next_page, Some(1));
        assert_eq!(radio.tracks[0].id, "tidal:1");
        let reqs = server.requests();
        assert_eq!(reqs[0].path, "/api/discovery");
        assert_eq!(reqs[1].path, "/api/discovery/releases");
        assert_eq!(reqs[2].path, "/api/discovery/radio?seed=tidal%3A1%26x&page=0");
    }
}
