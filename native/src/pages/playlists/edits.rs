//! The playlist page's track edits (`commitTracks` in `PlaylistDetail.tsx`):
//! remove and reorder show at once and run one at a time, each against the
//! rows the edit before it left.

use std::collections::{HashMap, VecDeque};
use std::rc::Rc;

use crate::api::{ApiResult, Client, PlaylistTrackEntry};
use crate::app::App;

use super::detail::{arm_poll, cover_for, current, detail, detail_mut, invalidate_loads, load, on_screen, write_cache};
use super::logic::{self, error_message};
use super::update_playlists;

/// Counters for one visit's track edits (`pendingTrackMutationsRef`, …).
#[derive(Default)]
struct Counters {
    pending: u32,
    epoch: u64,
    error: Option<String>,
    /// The load generation the newest edit left.
    seq: u64,
}

/// An edit's request, run on a worker.
type Request = Box<dyn FnOnce(&Client) -> ApiResult<()> + Send>;

struct Job {
    mount: u64,
    id: String,
    epoch: u64,
    fallback: &'static str,
    run: Request,
}

/// Track edits (remove, reorder) run one at a time: each one's positions
/// refer to the rows the edit before it left. Still sent after navigating
/// away: the edit was the user's intent.
#[derive(Default)]
pub struct Mutations {
    jobs: VecDeque<Job>,
    running: bool,
    by_mount: HashMap<u64, Counters>,
}

/// How many edits the visit `mount` has queued or running.
pub(super) fn pending(app: &App, mount: u64) -> u32 {
    app.pages.playlists.mutations.by_mount.get(&mount).map_or(0, |c| c.pending)
}

/// Take the buffer back from the cache while editing. If another view
/// still owns a snapshot, leave it intact and copy on this first edit only.
/// The player and menus already hold their own immutable play order.
fn take_rows(app: &mut App) -> Option<(String, Vec<PlaylistTrackEntry>)> {
    let d = detail_mut(app)?;
    let (id, rows) = (d.id.clone(), d.tracks.take()?);
    app.pages.cache.remove(&format!("playlist:{id}"));
    Some((id, Rc::unwrap_or_clone(rows)))
}

/// Show `next` at once and queue `run`. A failure invalidates later jobs
/// that depend on the optimistic order and triggers a single reload.
fn commit_tracks(
    app: &mut App,
    next: Vec<PlaylistTrackEntry>,
    fallback: &'static str,
    run: impl FnOnce(&Client) -> ApiResult<()> + Send + 'static,
) {
    invalidate_loads(app);
    let Some(d) = detail_mut(app) else { return };
    d.set_tracks(Some(next.into()));
    let (mount, id, seq) = (d.mount, d.id.clone(), d.load_gen);
    let m = &mut app.pages.playlists.mutations;
    let c = m.by_mount.entry(mount).or_default();
    c.pending += 1;
    c.seq = seq;
    let epoch = c.epoch;
    m.jobs.push_back(Job { mount, id, epoch, fallback, run: Box::new(run) });
    write_cache(app);
    pump(app);
}

fn pump(app: &mut App) {
    let m = &mut app.pages.playlists.mutations;
    if m.running {
        return;
    }
    let Some(job) = m.jobs.pop_front() else { return };
    let c = m.by_mount.entry(job.mount).or_default();
    if job.epoch != c.epoch || c.error.is_some() {
        c.error.get_or_insert_with(|| job.fallback.to_string());
        finish(app, job.mount, job.id);
        return;
    }
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    m.running = true;
    let Job { mount, id, fallback, run, .. } = job;
    app.net.run(
        move || run(&client),
        move |app, result| {
            let m = &mut app.pages.playlists.mutations;
            // A sign-out drops the old queue. Its callback must not unlock
            // the next account's write or invalidate its cached playlist.
            let Some(c) = m.by_mount.get_mut(&mount) else { return };
            m.running = false;
            if let Err(e) = result {
                c.epoch += 1;
                c.error = Some(error_message(&e, fallback));
            }
            finish(app, mount, id);
        },
    );
}

fn finish(app: &mut App, mount: u64, id: String) {
    let m = &mut app.pages.playlists.mutations;
    let c = m.by_mount.entry(mount).or_default();
    c.pending = c.pending.saturating_sub(1);
    if c.pending > 0 {
        pump(app);
        return;
    }
    let failure = c.error.take();
    let edit_gen = c.seq;
    m.by_mount.remove(&mount);
    if !on_screen(app, mount) {
        // Left the page: its cache holds the optimistic rows. After a
        // failure, drop it so a revisit doesn't paint an edit that failed.
        if failure.is_some() {
            app.pages.cache.remove(&format!("playlist:{id}"));
        }
        pump(app);
        return;
    }
    if let Some(message) = failure {
        load(
            app,
            Some(Box::new(move |app: &mut App| {
                // Edits made while this reload was out still saw the failed rows.
                if let Some(c) = app.pages.playlists.mutations.by_mount.get_mut(&mount) {
                    c.epoch += 1;
                }
                if let Some(d) = current(app, mount) {
                    d.error = Some(message);
                }
            })),
        );
        pump(app);
        return;
    }
    let d = detail(app).unwrap();
    if d.load_gen != edit_gen || !d.full_load_done {
        // A details action reloaded while edits were pending, or an edit
        // overtook the first load: read everything again.
        load(app, None);
        pump(app);
        return;
    }
    let seq = d.load_gen;
    if let Some(client) = app.client.as_ref().map(|c| c.for_session()) {
        let read_id = id.clone();
        app.net.run(
            move || crate::api::playlists::list_playlist_tracks_if_changed(&client, &read_id, None),
            move |app, result| {
                let busy = pending(app, mount) > 0;
                let Some(d) = current(app, mount) else { return };
                let Ok(fresh) = result else { return };
                if seq != d.load_gen || busy {
                    return;
                }
                d.apply_snapshot(fresh);
                let cover = cover_for(d.rows());
                d.error = None;
                update_playlists(app, |list| {
                    if let Some(r) = list.iter_mut().find(|r| r.id == id) {
                        r.cover = cover;
                    }
                });
                write_cache(app);
                arm_poll(app);
            },
        );
    }
    pump(app);
}

/// Remove the row at `position`.
pub fn remove(app: &mut App, position: u32) {
    let Some((id, rows)) = take_rows(app) else { return };
    let next = logic::remove_entry(rows, position);
    commit_tracks(app, next, "Failed to remove track.", move |c| crate::api::playlists::remove_playlist_track(c, &id, position));
}

/// Move the row at index `from` to index `to` (only offered against the
/// saved order with nothing filtered out).
pub fn reorder(app: &mut App, from: usize, to: usize) {
    let Some(d) = detail(app) else { return };
    if from == to || from.max(to) >= d.rows().len() { return; }
    let Some((id, rows)) = take_rows(app) else { return };
    let next = logic::move_entry(rows, from, to);
    let ids: Vec<String> = next.iter().map(|t| t.track_id.clone()).collect();
    commit_tracks(app, next, "Failed to reorder tracks.", move |c| crate::api::playlists::reorder_playlist(c, &id, &ids));
}
