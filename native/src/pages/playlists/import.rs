//! Public playlist import at /playlists/import. Selections belong to a
//! position, so changing one occurrence never changes a repeated track.
mod view;
pub(super) use view::view;

use rune::TextEdit;
use std::time::Duration;

use crate::api::playlist_import::{self as api, Job, Match, Preview, Song};
use crate::api::{ApiResult, Client, ErrorKind, PageParams, TrackSource, error_message, search};
use crate::app::App;
use crate::resource::ticket;
use crate::route::Location;

const PAGE_SIZE: usize = 25;

pub struct State {
    visit: u64,
    url: TextEdit,
    tidal: bool,
    busy: bool,
    error: Option<String>,
    job: Option<String>,
    progress: (usize, usize),
    failures: u32,
    poll_request: u64,
    name: TextEdit,
    preview: Option<Preview>,
    included: Vec<bool>,
    skipped_only: bool,
    page: usize,
    query: TextEdit,
    find: Option<Find>,
}

impl Default for State {
    fn default() -> Self {
        Self {
            visit: 0,
            url: TextEdit::new(""),
            tidal: false,
            busy: false,
            error: None,
            job: None,
            progress: (0, 0),
            failures: 0,
            poll_request: 0,
            name: TextEdit::new(""),
            preview: None,
            included: Vec::new(),
            skipped_only: false,
            page: 0,
            query: TextEdit::new(""),
            find: None,
        }
    }
}

#[derive(Default)]
struct Find {
    index: usize,
    request: u64,
    busy: bool,
    message: Option<String>,
    results: Vec<Match>,
}

fn state(app: &mut App) -> &mut State {
    &mut app.pages.playlists.import
}

impl State {
    fn saving(&self) -> bool {
        self.preview.is_some() && self.busy
    }

    fn set_page(&mut self, page: usize) {
        self.page = page;
        self.find = None;
    }

    fn toggle(&mut self, i: usize) {
        if !self.busy
            && let Some(value) = self.included.get_mut(i)
        {
            *value = !*value;
            self.find = None;
        }
    }

    fn choose(&mut self, i: usize, n: usize) {
        if self.busy {
            return;
        }
        let Some(mut f) = self.find.take().filter(|f| f.index == i) else {
            return;
        };
        let Some(row) = self.preview.as_mut().and_then(|p| p.rows.get_mut(i)) else {
            return;
        };
        if n < f.results.len() {
            row.candidate = Some(f.results.swap_remove(n));
            row.review = false;
            self.included[i] = true;
        }
    }

    fn selected(&self) -> impl Iterator<Item = (usize, &Match)> {
        self.preview
            .iter()
            .flat_map(|p| &p.rows)
            .zip(&self.included)
            .enumerate()
            .filter(|(_, (_, included))| **included)
            .filter_map(|(i, (r, _))| r.candidate.as_ref().map(|m| (i + 1, m)))
    }
}

pub(super) fn enter(app: &mut App) {
    let s = state(app);
    if s.visit != 0 {
        return;
    }
    *s = State {
        visit: ticket(),
        ..Default::default()
    };
    s.url.focused = true;
}

fn discard(app: &App, client: Client, id: String) {
    app.net.run(move || api::cancel(&client, &id), |_, _| {});
}

pub(super) fn leave(app: &mut App) {
    let s = state(app);
    if s.visit == 0 {
        return;
    }
    let old = std::mem::take(s);
    if !old.saving()
        && let (Some(client), Some(id)) = (app.client.as_ref().map(Client::for_session), old.job)
    {
        discard(app, client, id);
    }
}

fn reset(app: &mut App) {
    if state(app).saving() {
        return;
    }
    let url = state(app).url.text.clone();
    let tidal = state(app).tidal;
    leave(app);
    enter(app);
    let s = state(app);
    s.url = TextEdit::new(url);
    s.url.focused = true;
    s.tidal = tidal;
}

fn start(app: &mut App) {
    let Some(client) = app.client.as_ref().map(Client::for_session) else {
        return;
    };
    let s = state(app);
    let url = s.url.text.trim().to_owned();
    if s.busy || url.is_empty() || s.preview.is_some() {
        return;
    }
    s.busy = true;
    s.error = None;
    s.url.focused = false;
    let (visit, tidal) = (s.visit, s.tidal);
    let original = client.clone();
    app.net.run(
        move || api::start(&client, &url, tidal),
        move |app, result| {
            if state(app).visit != visit {
                // A cancelled POST can still return a new server job.
                if let Ok(job) = result {
                    discard(app, original, job.id)
                }
                return;
            }
            receive(app, result);
        },
    );
}

fn poll(app: &mut App) {
    let s = state(app);
    let Some(id) = s.job.clone() else { return };
    // A user-triggered retry supersedes any timer or status call in flight.
    let request = ticket();
    s.poll_request = request;
    let delay = if s.failures >= 3 {
        Duration::from_secs(15)
    } else {
        Duration::from_millis(750 << s.failures)
    };
    app.net.after(delay, move |app| {
        if state(app).poll_request != request {
            return;
        }
        let Some(client) = app.client.as_ref().map(Client::for_session) else {
            return;
        };
        app.net.run(
            move || api::status(&client, &id),
            move |app, result| {
                if state(app).poll_request == request {
                    receive(app, result)
                }
            },
        );
    });
}

fn retry(app: &mut App) {
    let s = state(app);
    if s.failures >= 3 {
        s.failures = 0;
        s.error = None;
        poll(app);
    }
}

// Keep the open review alive without downloading all the rows again.
// Headless scenes drain every timer immediately.
fn renew_later(app: &App, visit: u64) {
    if !app.net.is_sync() {
        app.net.after(Duration::from_secs(60), move |app| renew(app, visit));
    }
}

fn renew(app: &mut App, visit: u64) {
    let s = state(app);
    if s.visit != visit || s.preview.is_none() {
        return;
    }
    let Some(id) = s.job.clone() else { return };
    let Some(client) = app.client.as_ref().map(Client::for_session) else {
        return;
    };
    app.net.run(
        move || api::keep_alive(&client, &id),
        move |app, result| {
            let s = state(app);
            if s.visit != visit {
                return;
            }
            if let Err(e) = result
                && e.status == 404
                && !s.saving()
            {
                s.error = Some(error_message(&e, "Preview expired. Start a new import."));
                return;
            }
            renew_later(app, visit);
        },
    );
}

fn receive(app: &mut App, result: ApiResult<Job>) {
    let s = state(app);
    let error = match result {
        Ok(job) => {
            s.failures = 0;
            s.error = None;
            s.job = Some(job.id);
            s.progress = (job.done, job.total);
            if job.state == "working" {
                poll(app);
                return;
            }
            if let Some(preview) = job.preview {
                s.name = TextEdit::new(preview.name.clone());
                s.included = preview.rows.iter().map(|r| r.candidate.is_some() && !r.review).collect();
                s.preview = Some(preview);
                s.busy = false;
                let visit = s.visit;
                renew_later(app, visit);
                return;
            }
            job.error.unwrap_or_else(|| "Could not load this playlist.".into())
        }
        Err(e) if s.job.is_none() && matches!(e.status, 404 | 405) => {
            "This server doesn’t support playlist imports. Update Lumen on the server and try again.".into()
        }
        // Stop on incompatible JSON. A proxy can briefly return HTML with
        // HTTP 200 instead, so let that status check retry.
        Err(e) if e.kind == ErrorKind::Decode => "Could not read the playlist import response from the server.".into(),
        Err(e) if s.job.is_some() && e.status != 404 => {
            s.failures = (s.failures + 1).min(3);
            if s.failures >= 3 {
                s.error = Some("Could not check the import. Retrying automatically.".into());
                // Headless scene timers fire immediately, so never loop
                // indefinitely against an offline mock server.
                if app.net.is_sync() {
                    return;
                }
            }
            poll(app);
            return;
        }
        Err(e) => {
            let fallback = if s.job.take().is_some() {
                "Preview expired. Start a new import."
            } else {
                "Could not start the import."
            };
            error_message(&e, fallback)
        }
    };
    reset(app);
    state(app).error = Some(error);
}

fn save(app: &mut App) {
    let Some(client) = app.client.as_ref().map(Client::for_session) else {
        return;
    };
    let s = state(app);
    let Some(job) = s.job.clone() else { return };
    let name = s.name.text.trim().to_string();
    let (positions, ids): (Vec<_>, Vec<_>) = s.selected().map(|(i, m)| (i, m.id.clone())).unzip();
    if s.busy || name.is_empty() || ids.is_empty() {
        return;
    }
    let visit = s.visit;
    s.busy = true;
    s.error = None;
    app.net.run(
        move || api::save(&client, &job, &name, &ids, &positions),
        move |app, result| match result {
            Ok(playlist) => {
                app.load_playlists();
                if state(app).visit == visit {
                    app.navigate_replace(Location::parse(&format!("/playlists/{}", playlist.id)));
                }
            }
            Err(e) if state(app).visit == visit => {
                state(app).busy = false;
                state(app).error = Some(error_message(&e, "Could not save this playlist. Try again."));
            }
            Err(_) => {}
        },
    );
}

fn edit(app: &mut App, i: usize) {
    let s = state(app);
    if s.busy {
        return;
    }
    if s.find.take().is_some_and(|f| f.index == i) {
        return;
    }
    let Some(row) = s.preview.as_ref().and_then(|p| p.rows.get(i)) else {
        return;
    };
    s.query = TextEdit::new(row.song.title.clone());
    s.query.focused = true;
    s.find = Some(Find {
        index: i,
        ..Default::default()
    });
}

fn search(app: &mut App) {
    let Some(client) = app.client.as_ref().map(Client::for_session) else {
        return;
    };
    let s = state(app);
    let Some(f) = &mut s.find else { return };
    let query = s.query.text.trim().to_owned();
    if s.busy || f.busy || query.is_empty() {
        return;
    }
    let request = ticket();
    *f = Find {
        index: f.index,
        busy: true,
        request,
        ..Default::default()
    };
    let sources = if s.tidal {
        vec![TrackSource::Local, TrackSource::Tidal]
    } else {
        vec![TrackSource::Local]
    };
    app.net.run(
        move || {
            search::search_tracks(
                &client,
                &search::SearchParams {
                    page: PageParams {
                        q: Some(query),
                        limit: Some(6),
                        ..Default::default()
                    },
                    sources: Some(sources),
                    ..Default::default()
                },
            )
        },
        move |app, result| {
            let Some(f) = state(app).find.as_mut().filter(|f| f.request == request) else {
                return;
            };
            f.busy = false;
            match result {
                Ok(response) => {
                    let mut messages = response.warnings;
                    if response.tracks.is_empty() {
                        messages.push("No tracks found.".into())
                    }
                    f.message = (!messages.is_empty()).then(|| messages.join(" "));
                    f.results = response
                        .tracks
                        .into_iter()
                        .map(|t| Match {
                            id: t.id,
                            song: Song {
                                title: t.title,
                                artist: t.artist.unwrap_or_default(),
                                album: t.album_title.unwrap_or_default(),
                                duration_ms: t.duration_ms,
                            },
                        })
                        .collect();
                }
                Err(e) => f.message = Some(error_message(&e, "Could not search for tracks.")),
            }
        },
    );
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res};
    use serde_json::json;

    fn importer() -> (App, MockServer) {
        let server = MockServer::with_handler(|r| match (r.method.as_str(), r.path.as_str()) {
            ("POST", "/api/playlist-imports") => Res::json(r#"{"id":"job","state":"working","done":0,"total":0}"#).status(202),
            ("GET", "/api/playlist-imports/job") => {
                let song = json!({"title":"Night","artist":"Ember","album":"Night","duration_ms":90000});
                let mut local = song.clone();
                local["id"] = json!("local:1");
                let mut row = song.clone();
                row["match"] = local;
                let mut ambiguous = row.clone();
                ambiguous["review"] = json!(true);
                Res::json(
                    &json!({"id":"job","state":"ready","done":4,"total":4,"preview":{
                        "name":"Midnight","rows":[row,ambiguous,row,song]
                    }})
                    .to_string(),
                )
            }
            ("GET", path) if path.starts_with("/api/search?") => Res::json(r#"{"tracks":[{"id":"local:2","title":"Replacement"}]}"#),
            ("POST", "/api/playlist-imports/job") => Res::json(r#"{"id":"created","name":"Edited"}"#).status(201),
            ("POST", "/api/playlist-imports/job/keep-alive") => Res::new(204),
            ("DELETE", "/api/playlist-imports/job") => Res::new(204),
            _ => Res::new(404),
        });
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/playlists/import");
        state(&mut app).url = TextEdit::new(" https://music.apple.com/gb/playlist/pl.test ");
        start(&mut app);
        (app, server)
    }

    #[test]
    fn revisiting_the_import_command_keeps_pending_and_edited_rows() {
        let (mut app, server) = importer();
        app.navigate_to("/playlists/import");
        app.settle_sync();
        let s = state(&mut app);
        s.name = TextEdit::new("Updated");
        s.toggle(1);
        app.navigate_to("/playlists/import");
        app.settle_sync();
        let s = state(&mut app);
        assert_eq!(s.name.text, "Updated");
        assert_eq!(s.included, [true, true, true, false]);
        assert_eq!(s.job.as_deref(), Some("job"));
        assert!(!server.requests().iter().any(|r| r.method == "DELETE"));
    }

    #[test]
    fn late_start_cannot_discard_with_a_new_session() {
        let (mut app, server) = importer();
        app.client.as_ref().unwrap().advance_auth_generation();
        app.navigate_to("/playlists/new");
        app.settle_sync();
        assert_eq!(server.requests().len(), 1);
    }

    #[test]
    fn correct_and_save_distinct_occurrences() {
        let (mut app, server) = importer();
        app.settle_sync();
        let s = state(&mut app);
        assert_eq!(s.included, [true, false, true, false]);
        s.name = TextEdit::new(" Edited ");
        s.toggle(1);
        edit(&mut app, 3);
        search(&mut app);
        app.settle_sync();
        state(&mut app).choose(3, 0);
        state(&mut app).toggle(0);
        save(&mut app);
        app.settle_sync();
        assert!(app.location().is("/playlists/created"));
        let requests = server.requests();
        assert_eq!(
            requests[0].json(),
            json!({"url":"https://music.apple.com/gb/playlist/pl.test","tidal":false})
        );
        assert!(
            requests
                .iter()
                .any(|r| r.path.starts_with("/api/search?") && r.path.contains("sources=local"))
        );
        assert_eq!(
            requests
                .iter()
                .find(|r| r.method == "POST" && r.path.ends_with("/job"))
                .unwrap()
                .json(),
            json!({"name":"Edited","track_ids":["local:1","local:1","local:2"],"positions":[2,3,4]})
        );
        assert!(!requests.iter().any(|r| r.method == "DELETE"));
        assert!(state(&mut app).preview.is_none());
    }

    #[test]
    fn cancelled_start_discards_late_job_without_touching_a_new_visit() {
        let (mut app, server) = importer();
        app.navigate_to("/playlists/new");
        app.navigate_to("/playlists/import");
        app.settle_sync();
        assert!(state(&mut app).job.is_none());
        assert_eq!(
            server.requests().iter().map(|r| r.method.clone()).collect::<Vec<_>>(),
            ["POST", "DELETE"]
        );
    }

    #[test]
    fn old_servers_get_a_clear_message_instead_of_the_proxy_body() {
        for status in [404, 405] {
            let server = MockServer::start(vec![Res::new(status).body("<html>No route</html>")]);
            let mut app = App::for_tests(Some(server.client()));
            app.navigate_to("/playlists/import");
            state(&mut app).url = TextEdit::new("https://music.apple.com/gb/playlist/pl.test");
            start(&mut app);
            app.settle_sync();
            let s = state(&mut app);
            assert!(s.error.as_deref().unwrap().contains("Update Lumen"));
            assert!(!s.busy);
            assert_eq!(server.requests().len(), 1);
        }
    }

    #[test]
    fn temporary_html_does_not_discard_the_preview() {
        let server = MockServer::start(vec![
            Res::json(r#"{"id":"job","state":"working","done":0,"total":0}"#).status(202),
            Res::new(200).header("Content-Type", "text/html").body("<html>Proxy</html>"),
            Res::json(r#"{"id":"job","state":"ready","done":1,"total":1,"preview":{"name":"Mix","rows":[{"title":"Song"}]}}"#),
        ]);
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/playlists/import");
        state(&mut app).url = TextEdit::new("https://music.apple.com/gb/playlist/pl.test");
        start(&mut app);
        app.settle_sync();
        let s = state(&mut app);
        assert!(s.error.is_none());
        assert_eq!(s.preview.as_ref().unwrap().rows[0].song.title, "Song");
        assert_eq!(s.failures, 0);
        assert_eq!(
            server.requests().iter().map(|r| r.method.clone()).collect::<Vec<_>>(),
            ["POST", "GET", "GET"]
        );
    }

    #[test]
    fn unreadable_status_releases_the_job_without_retrying() {
        let server = MockServer::start(vec![
            Res::json(r#"{"id":"job","state":"working","done":0,"total":0}"#).status(202),
            Res::json(r#"{"state":"ready","preview":{}}"#),
            Res::new(204),
        ]);
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/playlists/import");
        state(&mut app).url = TextEdit::new("https://music.apple.com/gb/playlist/pl.test");
        start(&mut app);
        app.settle_sync();
        let s = state(&mut app);
        assert!(s.error.as_deref().unwrap().contains("Could not read"));
        assert!(!s.busy);
        assert!(s.job.is_none());
        assert_eq!(
            server.requests().iter().map(|r| r.method.clone()).collect::<Vec<_>>(),
            ["POST", "GET", "DELETE"]
        );
    }

    #[test]
    fn retry_reuses_the_existing_job_and_stops_on_expiry() {
        let server = MockServer::start(vec![
            Res::json(r#"{"id":"job","state":"working","done":0,"total":0}"#).status(202),
            Res::new(504),
            Res::new(502),
            Res::new(504),
            Res::new(404).body("Preview expired."),
        ]);
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/playlists/import");
        state(&mut app).url = TextEdit::new("https://music.apple.com/gb/playlist/pl.test");
        start(&mut app);
        app.settle_sync();
        assert_eq!(state(&mut app).failures, 3);
        assert!(state(&mut app).busy);
        // Schedule the pending background poll, then supersede its timer.
        poll(&mut app);
        retry(&mut app);
        app.settle_sync();
        assert!(state(&mut app).job.is_none());
        assert!(!state(&mut app).busy);
        assert_eq!(
            server.requests().iter().map(|r| r.method.clone()).collect::<Vec<_>>(),
            ["POST", "GET", "GET", "GET", "GET"]
        );
    }

    #[test]
    fn renews_only_the_open_review() {
        let (mut app, server) = importer();
        app.settle_sync();
        let visit = state(&mut app).visit;
        state(&mut app).toggle(0);
        renew(&mut app, visit);
        app.settle_sync();
        assert!(!state(&mut app).included[0]);
        reset(&mut app);
        renew(&mut app, visit);
        app.settle_sync();
        assert_eq!(server.requests().iter().filter(|r| r.path.ends_with("/keep-alive")).count(), 1);
    }

    #[test]
    fn cancel_drops_rows_and_deletes_preview() {
        let (mut app, server) = importer();
        app.settle_sync();
        reset(&mut app);
        app.settle_sync();
        assert!(state(&mut app).preview.is_none());
        assert!(server.requests().iter().any(|r| r.method == "DELETE" && r.path.ends_with("/job")));
    }
}
