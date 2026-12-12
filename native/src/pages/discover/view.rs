//! `Discover.tsx` (`discover.css`, `cards.css`, `detail.css`): MadeForYou,
//! RadioPicks, Artwork, Feedback and MixDetail.

use std::collections::HashSet;
use std::rc::Rc;

use rune::{Cx, El, col, el, row, text};

use crate::api::discovery::DiscoveryMix;
use crate::api::{TrackListItem, media};
use crate::app::App;
use crate::format::{fmt_total_ms, pluralize};
use crate::pages::library::cards::grid;
use crate::resource::Res;
use crate::theme::Theme;
use crate::ui::blocks::{ListHeader, list_page_header, meta_line, page_header, section};
use crate::ui::cards::{card_box, card_metrics, card_play};
use crate::ui::kit::{empty_state, error_banner, loading_state};
use crate::ui::tooltip::TipExt;
use crate::ui::track_list::TrackList;
use crate::ui::{self, Btn, exact, font, ico, icons as i, line};

use super::{RADAR, check_releases, load_home, load_recent, load_station, play_card, play_detail, play_radio, seed, tracks};

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    let state = &app.pages.discover;
    let mut page = col().key("discover").w_full().gap(t.gap());
    let loc = app.location();
    if let Some(name) = seed(loc) {
        return match state.station.data.as_ref() {
            Some(mix) => mix_detail(app, t, page, mix, Some(name)),
            None => page.padding(t.pad()).child(feedback(t, "station", &state.station, |a| {
                if let Some(id) = seed(a.location()) {
                    load_station(a, id.to_string());
                }
            })),
        };
    }

    if state.home.error.is_some() || state.home.data.is_none() {
        page = page.child(feedback(t, "discover", &state.home, load_home));
    }
    let Some(home) = state.home.data.as_ref() else { return page.padding(t.pad()) };
    if let Some(mix) = state.detail(loc) {
        return mix_detail(app, t, page, mix, None);
    }
    let width = cx
        .layout_size("discover-mixes")
        .map_or_else(|| crate::shell::content_estimate(app, t, crate::shell::window_size(cx)[0]) - 2.0 * t.pad(), |size| size[0]);
    let cards = home
        .mixes
        .iter()
        .chain([&home.release_radar])
        .map(|mix| Box::new(move |w| mix_card(app, t, mix, w)) as Box<dyn FnOnce(f32) -> El + '_>)
        .collect();
    let made_for_you = grid(t, "discover-mixes", width, cards);
    page.padding(t.pad())
        .child(page_header(t, "Discover", None, None))
        .child(section(t, "discover-made", None, "Made for you", None, made_for_you).mt(8.0))
        .child(section(t, "discover-picks", Some("From your recent plays"), "Song radio", None, radio_picks(app, t, width)).mt(8.0))
}

fn feedback<T>(t: &Theme, key: &str, result: &Res<T>, retry: fn(&mut App)) -> El {
    let Some(error) = &result.error else { return loading_state(t, "Loading…") };
    let retry = Btn::new(format!("{key}-retry"), "Try again").small().disabled(result.loading).build(t).on_press(retry);
    ui::css_border(row(), 1.0, t.c.destructive_border, t.radius_lg())
        .w_full()
        .px(13.0)
        .py(9.0)
        .gap(4.0)
        .items_center()
        .flex_wrap()
        .radius(t.radius_lg())
        .fill(t.c.destructive_soft)
        .role("alert")
        .child(text(error).font(font(14.0, 400.0)).color(t.c.destructive).wrap().shrink())
        .child(retry)
}

fn radio_picks(app: &App, t: &Theme, width: f32) -> El {
    let recent = &app.pages.discover.recent;
    if recent.error.is_some() || recent.data.is_none() {
        return feedback(t, "discover-recent", recent, load_recent);
    }
    let songs = recent.data.as_deref().unwrap_or_default();
    if songs.is_empty() {
        return empty_state(t, None, "Pick a song to start a station", Some("Open any song’s menu and choose Go to song radio."), None);
    }
    let cards = songs
        .iter()
        .map(|tr| {
            Box::new(move |w: f32| {
                let key = format!("discover-pick-{}", tr.id);
                let href = format!("/discover?seed={}", urlencoding::encode(&tr.id));
                let size = (w - card_metrics(t).0 * 2.0).max(0.0);
                let art = cover(app, t, tr, 256, size, t.radius_lg());
                card(t, &key, w, &tr.title, tr.artist.as_deref().unwrap_or_default(), href, art)
            }) as Box<dyn FnOnce(f32) -> El + '_>
        })
        .collect();
    grid(t, "discover-stations", width, cards)
}

fn mix_card(app: &App, t: &Theme, mix: &DiscoveryMix, width: f32) -> El {
    let key = format!("discover-{}", mix.id);
    let href = format!("/discover?mix={}", urlencoding::encode(&mix.id));
    let size = (width - 2.0 * card_metrics(t).0).max(0.0);
    let mut art = el().size(size, size).child(artwork(app, t, &mix.tracks, size));
    if !mix.tracks.is_empty() {
        let id = mix.id.clone();
        let label = format!("Play {}", mix.title);
        let play = card_play(t, &format!("{key}-play"), &label, Rc::new(move |a| play_card(a, &id)));
        art = art.child(play.focusable(true).absolute(size - 40.0, size - 40.0));
    }
    card(t, &key, width, &mix.title, &mix.subtitle, href, art)
}

/// The page overrides MediaCard's one-line subtitle with a two-line clamp.
fn card(t: &Theme, key: &str, width: f32, title: &str, subtitle: &str, href: String, art: El) -> El {
    let (pad, _, size) = card_metrics(t);
    let style = font(size, 500.0);
    let title_el = exact(line(title, style, t.c.foreground), style.line_height).w_full();
    let mut labels = col().w_full().min_w(0.0).child(title_el);
    if !subtitle.is_empty() {
        let style = font(12.0, 400.0);
        let w = (width - pad * 2.0).max(0.0);
        let h = ui::css_text_h(subtitle, style, Some(w)).min(style.line_height * 2.0);
        let sub = text(subtitle).font(style).color(t.c.muted_foreground).wrap().max_lines(2).w_full();
        labels = labels.child(exact(sub, h).w_full().tip(&format!("{key}-sub"), subtitle));
    }
    card_box(t, key)
        .w(width)
        .focusable(true)
        .role("link")
        .label(title)
        .child(art)
        .child(labels)
        .on_press(move |a: &mut App| a.navigate_to(&href))
}

fn cover(app: &App, t: &Theme, tr: &TrackListItem, pixels: u32, size: f32, radius: f32) -> El {
    let url = media::track_art(&tr.id, tr.album_id.as_deref(), tr.cover_url.as_deref(), tr.has_cover, Some(pixels));
    ui::cover_art(t, &app.images, url.as_deref(), &tr.title, size, size, radius)
}

/// `mixArtwork`: four distinct covers make a mosaic. If there are fewer
/// than four, use the first cover, falling back to the first song's letter.
pub(super) fn mix_artwork(tracks: &[TrackListItem]) -> Vec<&TrackListItem> {
    let mut seen = HashSet::new();
    let mut unique = Vec::new();
    for tr in tracks {
        let url = tr.cover_url.as_deref().filter(|s| !s.is_empty());
        if tr.has_cover == Some(false) && url.is_none() {
            continue;
        }
        let key = url.or_else(|| tr.album_id.as_deref().filter(|s| !s.is_empty())).unwrap_or(&tr.id);
        if seen.insert(key) {
            unique.push(tr);
            if unique.len() == 4 {
                return unique;
            }
        }
    }
    unique.first().copied().or_else(|| tracks.first()).into_iter().collect()
}

fn artwork(app: &App, t: &Theme, rows: &[TrackListItem], size: f32) -> El {
    let art = el().size(size, size).fill(t.c.muted).radius(t.radius_lg()).clip_rounded(t.radius_lg());
    let covers = mix_artwork(rows);
    match covers.as_slice() {
        [] => art.center().child(ico(&i::RADAR, 48.0, t.c.muted_foreground)),
        [first] => art.child(cover(app, t, first, 320, size, 0.0)),
        _ => {
            let half = size / 2.0;
            let mut grid = col().size(size, size);
            for [left, right] in covers.as_chunks::<2>().0 {
                grid = grid.child(row().child(cover(app, t, left, 160, half, 0.0)).child(cover(app, t, right, 160, half, 0.0)));
            }
            art.child(grid)
        }
    }
}

fn mix_detail(app: &App, t: &Theme, mut head: El, mix: &DiscoveryMix, station: Option<&str>) -> El {
    let state = &app.pages.discover;
    let rows = state.items(mix);
    let first = rows.iter().find(|tr| tr.unavailable != Some(true));
    let radio = station.is_some();
    let radar = mix.id == RADAR;
    let art = match (radio, first) {
        (true, Some(tr)) => cover(app, t, tr, 400, 200.0, t.radius_lg()),
        _ => artwork(app, t, rows, 200.0),
    };
    let mut actions = row().gap(8.0).items_center().flex_wrap();
    if first.is_some() {
        let (label, icon) = if radio { ("Start radio", &i::RADIO) } else { ("Play mix", &i::PLAY_FILLED) };
        let play = Btn::new("discover-start", label).primary().icon(icon).icon_size(16.0).build(t).on_press(play_detail);
        actions = actions.child(play);
    }
    if radar {
        let check = Btn::new("discover-check", "Check TIDAL")
            .disabled(state.releases.loading)
            .build(t)
            .on_press(check_releases)
            .tip("discover-check", "Search TIDAL for new releases by your top artists");
        actions = actions.child(check);
    }
    let meta = first.map(|_| {
        let total = fmt_total_ms(rows.iter().map(|tr| tr.duration_ms).sum());
        meta_line(t, &[&pluralize(rows.len() as u64, "track"), &total])
    });
    let header = list_page_header(
        app,
        t,
        "discover-header",
        ListHeader {
            kind: if radio { "Song radio" } else { "Made for you" },
            title: &mix.title,
            description: (!mix.subtitle.is_empty()).then_some(mix.subtitle.as_str()),
            art: Some(art),
            meta,
            actions: Some(actions),
            ..Default::default()
        },
    );
    head = head.child(header);
    if radar {
        let (info, warning) = state.release_feedback(mix);
        if let Some(message) = info {
            head = head.child(exact(text(message).font(font(14.0, 400.0)).color(t.c.muted_foreground), 20.3).role("status"));
        }
        if let Some(message) = warning {
            head = head.child(error_banner(t, &message));
        }
    }
    let empty = empty_state(
        t,
        None,
        if radio { "No related tracks yet" } else { "No new releases yet" },
        Some("Play or favorite more music to shape your recommendations."),
        None,
    );
    let mut list = TrackList::new(format!("discover-rows-{}", station.unwrap_or(&mix.id)), tracks).view_gap(t.gap()).empty(empty);
    if radio {
        list = list.on_play(play_radio);
    }
    list.page(app, t, head, None)
}
