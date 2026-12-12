//! `electron/track-export.ts` and the `tracks:export-files` handler: saves
//! track files into a folder the user picks. Only the server's own `/api/`
//! paths are fetched, and the session cookie goes to the server alone, never
//! along a redirect to another host.

use std::path::{Path, PathBuf};
use std::time::Duration;

use crate::api::{Client, TrackListItem};
use crate::app::App;

/// Keep only the fallback filename fields while the picker is open.
/// The selection can change on screen while the user chooses a folder.
pub struct ExportTrack {
    id: String,
    title: String,
    artist: Option<String>,
}

impl ExportTrack {
    pub fn new(id: &str, title: &str, artist: Option<&str>) -> Self {
        Self { id: id.into(), title: title.into(), artist: artist.map(str::to_string) }
    }
}

/// `ExportTrackFilesResult`.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ExportResult {
    pub ok: bool,
    pub canceled: bool,
    pub folder: Option<PathBuf>,
    pub saved: usize,
    pub failed: usize,
    /// The first five failures, "file: why".
    pub errors: Vec<String>,
    pub error: Option<String>,
}

const TIMEOUT: Duration = Duration::from_secs(120);
const MAX_REDIRECTS: usize = 5;

/// Ask for a folder before making any metadata or stream requests.
pub fn export_track_files(
    app: &App,
    tx: &mut rune::Tx,
    client: Client,
    tracks: Vec<ExportTrack>,
    done: impl FnOnce(&mut App, ExportResult) + Send + 'static,
) {
    if !client.session_active() {
        app.net.sender().send(move |app| done(app, ExportResult { canceled: true, ..Default::default() }));
        return;
    }
    let options = rune::FileDialogOptions { title: "Choose export folder".into(), ..Default::default() };
    tx.open_folder(options, move |app: &mut App, result, _tx| match result {
        Ok(Some(folder)) => {
            app.net.run(move || export_into(&client, &folder, tracks), done);
        }
        Ok(None) => done(app, ExportResult { canceled: true, ..ExportResult::default() }),
        Err(e) => done(app, ExportResult { error: Some(e.to_string()), ..ExportResult::default() }),
    });
}

/// Resolve one name at a time so the first file can start immediately.
/// Keep the HTTP pool across files, checking credentials again at each hop.
fn export_into(client: &Client, folder: &Path, tracks: Vec<ExportTrack>) -> ExportResult {
    let mut result = ExportResult { folder: Some(folder.to_path_buf()), ..ExportResult::default() };
    let agent: ureq::Agent = crate::net::agent_config()
        .max_redirects(0)
        .timeout_global(Some(TIMEOUT))
        .build()
        .into();
    let cookie = client.cookie_header();
    for ExportTrack { id, title, artist } in tracks {
        if !client.session_active() {
            result.canceled = true;
            return result;
        }
        let track = TrackListItem { id, title, artist, ..Default::default() };
        let filename = crate::core::audio_format::prepare_track_download(client, &track).filename;
        let path = crate::api::media::download_stream_path(&track.id);
        let outcome = export_url(client, &path).and_then(|url| {
            download_to_file(&agent, client, &url, folder, &sanitize_filename(&filename), cookie.as_deref())
        });
        match outcome {
            Ok(()) => result.saved += 1,
            Err(e) => {
                result.failed += 1;
                if result.errors.len() < 5 {
                    result.errors.push(format!("{filename}: {e}"));
                }
            }
        }
    }
    result.ok = result.failed == 0;
    result
}

/// `exportDownloadUrl`: only relative `/api/` paths, on the server.
pub fn export_url(client: &Client, input: &str) -> Result<String, String> {
    let trimmed = input.trim();
    if trimmed.is_empty() {
        return Err("Missing download URL".into());
    }
    if !trimmed.starts_with("/api/") {
        return Err("Export URL must be an API path".into());
    }
    Ok(client.url(trimmed))
}

/// `sanitizeExportFilename`: `sanitizeFilename` of the name's last path
/// part, "track" when nothing is left.
pub fn sanitize_filename(name: &str) -> String {
    let base = name.rsplit(['/', '\\']).next().unwrap_or(name);
    let safe = crate::core::audio_format::sanitize_filename(base);
    if safe.is_empty() { "track".into() } else { safe }
}

/// Follow up to five redirects, sending the cookie only to the API origin.
fn download_to_file(
    agent: &ureq::Agent, client: &Client, url: &str, folder: &Path, name: &str, cookie: Option<&str>,
) -> Result<(), String> {
    let mut current = url::Url::parse(url).map_err(|e| e.to_string())?;
    for _ in 0..=MAX_REDIRECTS {
        if !client.session_active() {
            return Err("Session ended".into());
        }
        // Do not carry cookies set by previous responses between origins.
        agent.cookie_jar_lock().clear();
        let mut request = agent.get(current.as_str()).header("Accept", "application/octet-stream,*/*");
        // Re-evaluated per hop: a redirect to another host never gets the session.
        if let Some(cookie) = cookie.filter(|_| client.is_api_origin(current.as_str())) {
            request = request.header("Cookie", cookie);
        }
        let mut response = request.call().map_err(|e| match e {
            ureq::Error::Timeout(_) => "Download timed out".to_string(),
            other => other.to_string(),
        })?;
        let status = response.status().as_u16();
        if (300..400).contains(&status)
            && let Some(location) = response.headers().get("location").and_then(|v| v.to_str().ok())
        {
            current = current.join(location).map_err(|e| e.to_string())?;
            continue;
        }
        if !(200..300).contains(&status) {
            return Err(format!("HTTP {status}"));
        }
        let (mut file, dest) = crate::core::downloads::create_numbered(folder, name).map_err(|e| e.to_string())?;
        let copied = crate::api::client::copy_to_file(response.body_mut(), &mut file);
        drop(file);
        return copied.map_err(|e| {
            let _ = std::fs::remove_file(dest);
            e.to_string()
        });
    }
    Err("Too many redirects".into())
}

#[cfg(test)]
mod tests {
    use super::*;

    use crate::api::testing::{MockServer, Res, temp_path};

    #[test]
    fn resolves_each_name_just_before_download_and_preserves_existing_files() {
        let server = MockServer::with_handler(|req| {
            if req.path.ends_with("/stream?download=1") {
                Res::new(200).body(&req.path)
            } else {
                Res::json(r#"{"id":"id","title":"Song","format":"flac"}"#)
            }
        });
        let dir = temp_path("export-order");
        std::fs::create_dir_all(&dir).unwrap();
        let tracks = ["a", "b"].map(|id| ExportTrack { id: id.into(), title: "title".into(), artist: None });
        let result = export_into(&server.client().for_session(), &dir, tracks.into());
        assert_eq!((result.saved, result.failed), (2, 0), "{result:?}");
        let paths: Vec<_> = server.requests().into_iter().map(|r| r.path).collect();
        assert_eq!(paths, ["/api/tracks/a", "/api/tracks/a/stream?download=1", "/api/tracks/b", "/api/tracks/b/stream?download=1"]);
        assert_eq!(std::fs::read_to_string(dir.join("Song.flac")).unwrap(), paths[1]);
        assert_eq!(std::fs::read_to_string(dir.join("Song (1).flac")).unwrap(), paths[3]);
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn switching_accounts_while_choosing_a_folder_stops_the_export() {
        let server = MockServer::start(vec![]);
        let client = server.client();
        let bound = client.for_session();
        client.advance_auth_generation();
        let tracks = vec![ExportTrack { id: "a".into(), title: "title".into(), artist: None }];
        let result = export_into(&bound, &temp_path("canceled-export"), tracks);
        assert!(result.canceled);
        assert!(server.requests().is_empty());
    }

    #[test]
    fn a_redirect_gets_no_api_cookie() {
        let files = MockServer::start(vec![Res::new(200).body("music")]);
        let api = MockServer::start(vec![Res::new(302).header("Location", &format!("{}/music", files.base()))]);
        let agent: ureq::Agent = crate::net::agent_config().max_redirects(0).build().into();
        let dir = temp_path("export-redirect");
        std::fs::create_dir_all(&dir).unwrap();
        download_to_file(&agent, &api.client(), api.base(), &dir, "out", Some("session=test")).unwrap();
        assert_eq!(api.requests()[0].header("cookie").as_deref(), Some("session=test"));
        assert_eq!(files.requests()[0].header("cookie"), None);
        assert_eq!(std::fs::read(dir.join("out")).unwrap(), b"music");
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn makes_filenames_safe() {
        assert_eq!(sanitize_filename("../../etc/passwd"), "passwd");
        assert_eq!(sanitize_filename(r"C:\x\a<b>:c?.flac"), "a_b__c_.flac");
        assert_eq!(sanitize_filename("  two   spaces\t.mp3 . "), " two spaces_.mp3");
        assert_eq!(sanitize_filename("..."), "track");
        assert_eq!(sanitize_filename(&"é".repeat(300)).chars().count(), 180);
    }

    #[test]
    fn picks_a_name_no_file_has() {
        let dir = std::env::temp_dir().join(format!("lumen-export-test-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let (_, first) = crate::core::downloads::create_numbered(&dir, "Song.flac").unwrap();
        assert_eq!(first.file_name().unwrap(), "Song.flac");
        std::fs::write(&first, b"x").unwrap();
        assert_eq!(crate::core::downloads::create_numbered(&dir, "Song.flac").unwrap().1.file_name().unwrap(), "Song (1).flac");
        assert_eq!(crate::core::downloads::create_numbered(&dir, "noext").unwrap().1.file_name().unwrap(), "noext");
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn only_fetches_api_paths_on_the_server() {
        let client = Client::new("https://music.example.com", None);
        assert_eq!(export_url(&client, " /api/tracks/t1/stream?download=1 ").unwrap(), "https://music.example.com/api/tracks/t1/stream?download=1");
        assert_eq!(export_url(&client, "https://evil.example/x"), Err("Export URL must be an API path".into()));
        assert_eq!(export_url(&client, "  "), Err("Missing download URL".into()));
    }
}
