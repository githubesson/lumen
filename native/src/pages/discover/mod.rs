//! `Discover.tsx` at `/discover`, including `core/src/player/discovery.ts`.
//! A mix uses the day's cached response. A song station and a live TIDAL
//! check belong to the detail page that requested them.
#[cfg(test)]
mod tests;
mod view;

pub use view::view;

use std::collections::HashSet;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use crate::api::TrackListItem;
use crate::api::discovery::{self, DiscoveryHome, DiscoveryMix, ReleaseCheck};
use crate::app::App;
use crate::resource::{self, Res};
use crate::route::Location;
use crate::ui::track_row::playable;

const RADAR: &str = "release-radar";

#[derive(Default)]
pub struct State {
    day: u64,
    home: Res<DiscoveryHome>,
    recent: Res<Vec<TrackListItem>>,
    station: Res<DiscoveryMix>,
    releases: Res<ReleaseCheck>,
    /// Stable source for the virtual rows and the queue. Populated only
    /// when a live lookup contributes music the base mix doesn't have.
    combined: Option<Vec<TrackListItem>>,
}

const DAY: u64 = 86_400;

fn now() -> Duration {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default()
}

fn seed(loc: &Location) -> Option<&str> {
    loc.get("seed").filter(|s| !s.is_empty())
}

fn find_mix<'a>(home: &'a DiscoveryHome, id: &str) -> Option<&'a DiscoveryMix> {
    home.mixes.iter().chain([&home.release_radar]).find(|m| m.id == id)
}

impl State {
    fn detail(&self, loc: &Location) -> Option<&DiscoveryMix> {
        if seed(loc).is_some() { self.station.data.as_ref() } else { find_mix(self.home.data.as_ref()?, loc.get("mix")?) }
    }

    fn items<'a>(&'a self, mix: &'a DiscoveryMix) -> &'a [TrackListItem] {
        if mix.id == RADAR
            && let Some(rows) = &self.combined
        {
            return rows;
        }
        &mix.tracks
    }

    fn merge_releases(&mut self) {
        self.combined = self.home.data.as_ref().zip(self.releases.data.as_ref()).and_then(|(home, live)| {
            let local = &home.release_radar.tracks;
            let mut rows = additional_releases(local, &live.tracks);
            if rows.is_empty() {
                return None;
            }
            rows.extend_from_slice(local);
            Some(rows)
        });
    }

    fn release_feedback(&self, base: &DiscoveryMix) -> (Option<String>, Option<String>) {
        let result = self.releases.data.as_ref();
        let warning = self.releases.error.clone().or_else(|| result.map(|r| r.warnings.join(" ")).filter(|msg| !msg.is_empty()));
        let extra = self.items(base).len().saturating_sub(base.tracks.len());
        let info = if self.releases.loading {
            Some("Checking TIDAL…".into())
        } else if extra > 0 {
            let unit = if extra == 1 { "release" } else { "releases" };
            Some(format!("{extra} more {unit} from TIDAL"))
        } else if result.is_some() && warning.is_none() {
            Some("No additional releases found on TIDAL.".into())
        } else {
            None
        };
        (info, warning)
    }
}

/// `additionalReleases`: keep local copies and only the first playable
/// track on each TIDAL release, even when the response repeats an album.
fn additional_releases(local: &[TrackListItem], remote: &[TrackListItem]) -> Vec<TrackListItem> {
    fn album(t: &TrackListItem) -> Option<&str> {
        t.source_album_id.as_deref().filter(|a| !a.is_empty())
    }
    let mut ids: HashSet<_> = local.iter().map(|t| t.id.as_str()).collect();
    let mut albums: HashSet<_> = local.iter().filter_map(album).collect();
    let mut additions = Vec::new();
    for tr in remote {
        if tr.unavailable == Some(true) || ids.contains(tr.id.as_str()) || album(tr).is_some_and(|id| albums.contains(id)) {
            continue;
        }
        ids.insert(&tr.id);
        albums.extend(album(tr));
        additions.push(tr.clone());
    }
    additions
}

pub fn enter(app: &mut App, loc: &Location) {
    let day = now().as_secs() / DAY;
    let state = &mut app.pages.discover;
    if day != state.day {
        *state = State { day, ..Default::default() };
    }
    state.releases = Res::default();
    state.combined = None;
    state.station = Res::default();
    if let Some(id) = seed(loc) {
        load_station(app, id.to_string());
    } else {
        load_home(app);
    }
}

/// `useUtcDay` remounts MadeForYou, not the station, at a UTC day boundary.
pub fn poll(app: &mut App, tx: &mut rune::Tx) -> bool {
    if !app.location().is("/discover") || seed(app.location()).is_some() {
        return false;
    }
    // A paused player and an idle window need no frames before midnight.
    let now = now();
    let day = now.as_secs() / DAY;
    tx.wake_after(Duration::from_secs((day + 1) * DAY) - now);
    if app.pages.discover.day == day {
        return false;
    }
    enter(app, &app.location().clone());
    true
}

fn load_home(app: &mut App) {
    resource::load(
        app,
        |a| Some(&mut a.pages.discover.home),
        discovery::get_discovery,
        "Could not load your mixes.",
        |a| {
            let s = &mut a.pages.discover;
            s.merge_releases();
            if a.location().is("/discover")
                && seed(a.location()).is_none()
                && a.pages.discover.home.data.is_some()
                && a.pages.discover.detail(a.location()).is_none()
            {
                load_recent(a);
            }
        },
    );
}

fn load_station(app: &mut App, id: String) {
    resource::load(
        app,
        |a| Some(&mut a.pages.discover.station),
        move |c| discovery::get_song_radio(c, &id, 0, None),
        "Could not load song radio.",
        |_| {},
    );
}

fn load_recent(app: &mut App) {
    resource::load(
        app,
        |a| Some(&mut a.pages.discover.recent),
        |c| crate::api::library::list_recent(c, 6).map(|items| playable(&items)),
        "Could not load recent songs.",
        |_| {},
    );
}

fn check_releases(app: &mut App) {
    let s = &app.pages.discover;
    if !app.location().is("/discover") || s.releases.loading || !s.detail(app.location()).is_some_and(|m| m.id == RADAR) {
        return;
    }
    resource::load(
        app,
        |a| Some(&mut a.pages.discover.releases),
        discovery::check_releases,
        "Could not check TIDAL. Try again.",
        |a| a.pages.discover.merge_releases(),
    );
}

fn tracks(app: &App) -> &[TrackListItem] {
    let s = &app.pages.discover;
    s.detail(app.location()).map(|m| s.items(m)).unwrap_or_default()
}

fn play_card(app: &mut App, id: &str) {
    if let Some(mix) = app.pages.discover.home.data.as_ref().and_then(|h| find_mix(h, id)) {
        app.player.start_list(&mix.tracks, false);
    }
}

fn play_radio(app: &mut App, index: usize) {
    let Some(seed) = seed(app.history.current()) else { return };
    let Some(mix) = app.pages.discover.station.data.as_ref() else { return };
    if let Some(track) = mix.tracks.get(index).filter(|t| t.unavailable != Some(true)) {
        app.player.play_radio(track, playable(&mix.tracks).into(), seed, mix.next_page, mix.station.as_deref());
    }
}

fn play_detail(app: &mut App) {
    if seed(app.location()).is_some() {
        if let Some(start) = tracks(app).iter().position(|t| t.unavailable != Some(true)) {
            play_radio(app, start);
        }
    } else {
        crate::ui::track_row::start_source(app, tracks, false);
    }
}
