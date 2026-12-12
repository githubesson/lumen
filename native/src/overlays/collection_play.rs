//! Release menus and cancellable, all-or-nothing collection loading.
use std::collections::HashSet;
use std::sync::Arc;
use rune::{Cx, El, col, el, row, text};
use crate::{app::App, theme::Theme, api::{Cancel, Client, TrackListItem, PageParams, ListSort}};
use crate::core::{artist_releases::{ArtistRelease, release_target}, entity_target::{EntityTarget, EntityKind}};
use crate::ui::{Btn, font, icons as i, kit::{Dialog, error_banner}};

#[derive(Clone)]
enum Collection {
    Releases(Arc<[ArtistRelease]>),
    Library(ListSort),
}

#[derive(Default)]
pub struct State {
    menu: Option<(ArtistRelease, [f32; 2])>,
    request: Option<(Collection, bool)>,
    cancel: Option<Cancel>,
    serial: u64,
    error: Option<String>,
    loading: bool,
}

impl State {
    pub fn is_open(&self) -> bool { self.menu.is_some() || self.request.is_some() }
}

pub fn open_menu(app: &mut App, release: ArtistRelease, at: [f32; 2]) {
    super::track_menu::close(app);
    close(app);
    app.overlays.collection_play.menu = Some((release, at));
}

pub fn close(app: &mut App) {
    let s = &mut app.overlays.collection_play;
    if let Some(cancel) = s.cancel.take() { cancel.cancel(); }
    s.serial += 1;
    s.menu = None;
    s.request = None;
    s.error = None;
    s.loading = false;
}

pub fn releases(app: &mut App, releases: Vec<ArtistRelease>, shuffle: bool) {
    start(app, Collection::Releases(releases.into()), shuffle);
}

pub fn library(app: &mut App, shuffle: bool) {
    let library = &app.pages.library;
    // The entire current sort can already be on screen. Duplicates imply
    // drifting page boundaries, so reload those using the usual dedup path.
    if let Some(rows) = library.tracks.complete(library.sort.param())
        && !rows.is_empty()
        && {
            let mut ids = HashSet::with_capacity(rows.len());
            rows.iter().all(|t| ids.insert(t.id.as_str()))
        }
    {
        let playable = crate::player::Queue::new(rows.clone()).into_playable();
        if !playable.is_empty() {
            close(app);
            play(app, playable, shuffle);
            return;
        }
    }
    start(app, Collection::Library(app.pages.library.sort.list_sort()), shuffle);
}

fn play(app: &mut App, playable: Arc<Vec<TrackListItem>>, shuffle: bool) {
    let options = crate::player::PlayOptions { shuffle: shuffle.then_some(true), ..Default::default() };
    app.player.start_playable(playable, shuffle || app.player.shuffle, options);
}

// Preserve release order and album track order, and avoid exact duplicate IDs.
// Folded release versions stay folded: play the same version its tile opens.
fn collect_releases(
    releases: &[ArtistRelease],
    cancel: &Cancel,
    mut fetch: impl FnMut(&EntityTarget) -> Result<Vec<TrackListItem>, String>,
) -> Result<Vec<TrackListItem>, String> {
    let mut tracks = Vec::new();
    let mut seen_releases = HashSet::new();
    let mut seen_tracks = HashSet::new();
    for release in releases {
        if cancel.is_cancelled() { return Ok(Vec::new()); }
        let target = release_target(release);
        if !seen_releases.insert(target.clone()) { continue; }
        let rows = fetch(&target).map_err(|_| format!("Could not load “{}”. Your queue has not changed. Retry or cancel.", release.title))?;
        tracks.extend(rows.into_iter().filter(|t| seen_tracks.insert(t.id.clone())));
    }
    Ok(tracks)
}

fn load(client: &Client, collection: &Collection, cancel: &Cancel) -> Result<Vec<TrackListItem>, String> {
    match collection {
        Collection::Releases(releases) => collect_releases(releases, cancel, |target| {
            match target.kind {
                EntityKind::Local => crate::api::library::list_album_tracks(client, &target.id),
                EntityKind::Tidal => crate::api::tidal::get_tidal_album(client, &target.id).map(|a| a.tracks),
            }.map_err(|_| "Release unavailable".into())
        }),
        Collection::Library(sort) => {
            let mut tracks = Vec::new();
            let mut offset = 0;
            let mut seen = HashSet::new();
            loop {
                if cancel.is_cancelled() { return Ok(Vec::new()); }
                let params = PageParams { sort: Some(*sort), ..PageParams::new(500, offset) };
                let (rows, total) = crate::api::library::list_tracks(client, &params)
                    .map_err(|_| "Could not load the library. Your queue has not changed. Retry or cancel.".to_string())?;
                if offset == 0 {
                    // Avoid geometric growth for a known collection size.
                    // Cap the initial reservation even for an implausible total.
                    let hint = total.min(50_000) as usize;
                    tracks.reserve_exact(hint);
                    seen.reserve(hint);
                }
                let count = rows.len();
                let before = tracks.len();
                tracks.extend(rows.into_iter().filter(|t| seen.insert(t.id.clone())));
                offset += count as u64;
                if offset >= total { break; }
                if count == 0 || tracks.len() == before {
                    return Err("The library changed while loading. Retry to load it again.".into());
                }
            }
            Ok(tracks)
        }
    }
}

fn start(app: &mut App, collection: Collection, shuffle: bool) {
    close(app);
    let s = &mut app.overlays.collection_play;
    s.request = Some((collection.clone(), shuffle));
    let Some(client) = app.client.clone() else {
        s.error = Some("Connect to your music server, then retry.".into());
        return;
    };
    s.loading = true;
    let serial = s.serial;
    let cancel = Cancel::new();
    s.cancel = Some(cancel.clone());
    let client = client.for_session();
    app.net.run(move || {
        let client = client.with_cancel(&cancel);
        let mut tracks = load(&client, &collection, &cancel)?;
        tracks.retain(crate::player::core::can_start_track);
        Ok::<_, String>(tracks)
    }, move |app, result| {
        if app.overlays.collection_play.serial != serial { return; }
        app.overlays.collection_play.loading = false;
        match result {
            Ok(tracks) if !tracks.is_empty() => {
                close(app);
                play(app, tracks.into(), shuffle);
            }
            Ok(_) => app.overlays.collection_play.error = Some("No playable tracks in this collection. Your queue has not changed.".into()),
            Err(message) => app.overlays.collection_play.error = Some(message),
        }
    });
}

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> Option<El> {
    let s = &app.overlays.collection_play;
    let win = crate::shell::window_size(cx);
    if let Some((release, at)) = &s.menu {
        let play = release.clone();
        let shuffle = release.clone();
        let target = release_target(release);
        let panel = crate::ui::kit::menu_panel(t, "release-menu", Some(240.0))
            .absolute(at[0].min(win[0] - 248.0).max(8.0), at[1].min(win[1] - 190.0).max(8.0))
            .label(release.title.clone())
            .child(text(release.title.clone()).font(font(14.0, 600.0)).color(t.c.foreground).max_w(220.0).truncate())
            .child(super::track_menu::list_item(t, "release-play", Some(&i::PLAY_FILLED), "Play", false, true)
                .on_press(move |app: &mut App| releases(app, vec![play.clone()], false)))
            .child(super::track_menu::list_item(t, "release-shuffle", Some(&i::SHUFFLE), "Shuffle play", false, true)
                .on_press(move |app: &mut App| releases(app, vec![shuffle.clone()], true)))
            .child(super::track_menu::list_item(t, "release-open", None, "Open release", false, true)
                .on_press(move |app: &mut App| { close(app); crate::pages::library::open_album(app, target.clone()); }));
        return Some(el().key("release-menu-layer").pin(Some(0.0), Some(0.0), Some(0.0), Some(0.0)).modal(true, close)
            .child(el().pin(Some(0.0), Some(0.0), Some(0.0), Some(0.0)).on_press(close).on_secondary_press(|app: &mut App, _, _| close(app)))
            .child(panel));
    }
    let (collection, shuffle) = s.request.as_ref()?;
    let title = match collection {
        Collection::Releases(r) if r.len() == 1 => r[0].title.as_str(),
        Collection::Releases(_) => "Artist discography",
        Collection::Library(_) => "Music library",
    };
    let mut body = col().padding(20.0).gap(12.0)
        .child(text(title.to_string()).font(font(20.0, 600.0)).color(t.c.foreground));
    if s.loading { body = body.child(text("Loading tracks…").font(font(14.0, 400.0)).color(t.c.muted_foreground)); }
    if let Some(error) = &s.error { body = body.child(error_banner(t, error)); }
    let mut footer = row().padding(16.0).gap(8.0).child(Btn::new("collection-cancel", "Cancel").build(t).on_press(close));
    if !s.loading {
        let (collection, shuffle) = (collection.clone(), *shuffle);
        footer = footer.child(Btn::new("collection-retry", "Retry").primary().build(t)
            .on_press(move |app: &mut App| start(app, collection.clone(), shuffle)));
    }
    Some(Dialog::new("collection-load", body).max_width(440.0).footer(footer).build(t, win, close))
}

#[cfg(test)]
mod tests {
    use super::*;
    fn track(id: &str) -> TrackListItem { TrackListItem { id: id.into(), ..Default::default() } }
    fn release(id: &str) -> ArtistRelease { ArtistRelease { id: id.into(), title: id.into(), ..Default::default() } }
    #[test]
    fn play_all_shares_complete_rows_and_refreshes_incomplete_or_stale_pages() {
        use crate::api::testing::{MockServer, Res};
        let server = MockServer::start(vec![Res::json(r#"[{"id":"fresh","title":"Fresh"}]"#).header("X-Total-Count", "1")]);
        let mut app = App::for_tests(Some(server.client()));
        let rows = Arc::new(vec![track("a"), track("b")]);
        for case in ["ready", "partial", "wrong-sort", "old", "duplicate", "failed"] {
            let key = app.pages.library.sort.param().to_string();
            let page = &mut app.pages.library.tracks;
            page.key = key.clone();
            page.loaded_key = Some(if case == "wrong-sort" { "wrong".into() } else { key });
            page.loaded_at = Some(std::time::Instant::now() - std::time::Duration::from_secs(if case == "old" { 3600 } else { 0 }));
            page.items = Some(if case == "duplicate" { vec![track("a"), track("a")].into() } else { rows.clone() });
            page.total = Some(if case == "partial" { 3 } else { 2 });
            page.error = (case == "failed").then(|| "failed".into());
            library(&mut app, false);
            app.settle_sync();
            if case == "ready" {
                assert!(server.requests().is_empty());
                assert!(std::ptr::eq(&rows[0], &app.player.queue[0]));
            } else {
                assert_eq!(app.player.queue[0].id, "fresh", "{case}");
            }
        }
        assert_eq!(server.requests().len(), 5);
    }

    #[test]
    fn complete_releases_in_order_and_no_duplicate_ids() {
        let mut calls = Vec::new();
        let releases = [release("album"), release("ep"), release("single"), release("album")];
        let rows = collect_releases(&releases, &Cancel::new(), |target| {
            calls.push(target.id.clone());
            Ok(vec![track(&target.id), track("shared")])
        }).unwrap();
        assert_eq!(calls, ["album", "ep", "single"]);
        assert_eq!(rows.iter().map(|t| t.id.as_str()).collect::<Vec<_>>(), ["album", "shared", "ep", "single"]);
    }
    #[test]
    fn failed_release_does_not_return_partial_discography() {
        let result = collect_releases(&[release("ok"), release("broken")], &Cancel::new(), |target| {
            if target.id == "broken" { Err("offline".into()) } else { Ok(vec![track("one")]) }
        });
        assert!(result.unwrap_err().contains("broken"));
    }
    #[test]
    fn cancel_stops_between_releases() {
        let cancel = Cancel::new();
        let mut calls = 0;
        let rows = collect_releases(&[release("a"), release("b")], &cancel, |_| {
            calls += 1; cancel.cancel(); Ok(vec![track("one")])
        }).unwrap();
        assert!(rows.is_empty()); assert_eq!(calls, 1);
    }
}
