//! One-time public playlist imports. Only Lumen talks to Lab86.
use std::time::Duration;

use serde::Deserialize;
use serde_json::json;

use super::{ApiResult, Behavior, Body, Client, Playlist, seg};

#[derive(Deserialize)]
pub struct Song {
    pub title: String,
    #[serde(default)]
    pub artist: String,
    #[serde(default)]
    pub album: String,
    #[serde(default)]
    pub duration_ms: u64,
}

#[derive(Deserialize)]
pub struct Match {
    pub id: String,
    #[serde(flatten)]
    pub song: Song,
}

#[derive(Deserialize)]
pub struct Row {
    #[serde(flatten)]
    pub song: Song,
    #[serde(rename = "match")]
    pub candidate: Option<Match>,
    #[serde(default)]
    pub review: bool,
}

#[derive(Deserialize)]
pub struct Preview {
    pub name: String,
    pub warning: Option<String>,
    pub rows: Vec<Row>,
}

#[derive(Deserialize)]
pub struct Job {
    pub id: String,
    pub state: String,
    pub done: usize,
    pub total: usize,
    pub error: Option<String>,
    pub preview: Option<Preview>,
}

pub fn start(c: &Client, url: &str, tidal: bool) -> ApiResult<Job> {
    c.post("/api/playlist-imports", json!({ "url": url, "tidal": tidal }))
}

fn path(id: &str) -> String {
    format!("/api/playlist-imports/{}", seg(id))
}

pub fn status(c: &Client, id: &str) -> ApiResult<Job> {
    c.get(&path(id))
}

pub fn keep_alive(c: &Client, id: &str) -> ApiResult<()> {
    c.post_void(&format!("{}/keep-alive", path(id)), None)
}

pub fn cancel(c: &Client, id: &str) -> ApiResult<()> {
    c.delete_void(&path(id))
}

pub fn save(c: &Client, id: &str, name: &str, ids: &[String], positions: &[usize]) -> ApiResult<Playlist> {
    let body = Body::Json(json!({ "name": name, "track_ids": ids, "positions": positions }));
    c.request("POST", &path(id), body, &[], &Behavior::timeout(Duration::from_secs(125)))?
        .json()
}
