//! `TrackList.tsx` (`library.css`): the track table every list page shares
//! (Library, Favorites, Recent, search results, album and artist pages,
//! Replay), with its selection bar, header, rows and right-click menu.
//!
//! A list reads its rows from the app's state through a [`Source`], so its
//! rows can be built lazily:
//!
//! ```ignore
//! // Short lists: the bar and the table, in the page's own column.
//! TrackList::new("artist-popular", |a| TrackRows::new(&a.pages.library.popular)).headless().build(app, t)
//! // Long lists: the whole page as the content's virtual rows, `head` on top.
//! TrackList::new("favorites", |a| TrackRows::new(&a.pages.favorites.tracks)).page(app, t, head, None)
//! ```

use std::borrow::Cow;
use std::rc::Rc;

use rune::{Cursor, El, GrowthSpec, col, el, row, text};

use crate::api::TrackListItem;
use crate::app::App;
use crate::theme::Theme;
use crate::ui::track_row::{self, RowSpec};
use crate::ui::track_select::{self, BarPlace, Source};
use crate::ui::{css_border_bottom, font};

/// `extraColumn`: a column between Album and Time (Replay's plays).
#[derive(Clone)]
pub struct Extra {
    pub header: &'static str,
    /// The column's width (its class's `width`).
    pub width: f32,
    /// `text-align: right`.
    pub align_end: bool,
    pub render: fn(&App, &Theme, &TrackListItem) -> El,
}

/// `<TrackList>`'s props. Build with [`TrackList::new`] and the setters.
#[derive(Clone)]
pub struct TrackList {
    key: String,
    source: Source,
    queue: Option<track_row::QueueSource>,
    on_play: Option<fn(&mut App, usize)>,
    cover: bool,
    album: bool,
    header: bool,
    selectable: bool,
    source_badge: bool,
    bar: Option<BarPlace>,
    omit_artists: Vec<String>,
    extra: Option<Extra>,
    empty: Option<El>,
    /// The gap of the grid the list sits in (a `.view`'s 18 px), which
    /// also falls between its bar and its table.
    gap: f32,
    /// The space under the page's head, when it isn't [`TrackList::view_gap`].
    head_gap: Option<f32>,
    /// `.refreshable[aria-busy]`: the rows are the previous sort's or
    /// query's, dimmed until the new ones land.
    stale: bool,
}

impl TrackList {
    /// A list keyed `key` (its selection and element keys) showing `source`.
    pub fn new(key: impl Into<String>, source: Source) -> TrackList {
        TrackList {
            key: key.into(),
            source,
            queue: None,
            on_play: None,
            cover: true,
            album: true,
            header: true,
            selectable: true,
            source_badge: true,
            bar: Some(BarPlace::Inline),
            omit_artists: Vec::new(),
            extra: None,
            empty: None,
            gap: 0.0,
            head_gap: None,
            stale: false,
        }
    }
    /// The list's parts are items of a grid with this gap (`.view`'s
    /// `display: grid; gap: 18px`): it goes under the page's head and
    /// between the bar and the table.
    pub fn view_gap(mut self, gap: f32) -> Self {
        self.gap = gap;
        self
    }
    /// The space between [`TrackList::page`]'s head and the list (a
    /// section head's `margin-bottom`), when the list isn't a grid item.
    pub fn head_gap(mut self, gap: f32) -> Self {
        self.head_gap = Some(gap);
        self
    }
    /// `onPlayTrack`: override single-song playback, including the menu's Play.
    pub fn on_play(mut self, action: fn(&mut App, usize)) -> Self {
        self.on_play = Some(action);
        self
    }

    /// `queueSource`: what plays when a row does (defaults to the rows).
    pub fn queue(mut self, queue: track_row::QueueSource) -> Self {
        self.queue = Some(queue);
        self
    }
    /// `showCover={false}`.
    pub fn no_cover(mut self) -> Self {
        self.cover = false;
        self
    }
    /// `showAlbum={false}`.
    pub fn no_album(mut self) -> Self {
        self.album = false;
        self
    }
    /// `showHeader={false}` (`.table-headless`): the header row's labels and
    /// line go, and the rows are rounded, borderless, with 40 px covers.
    pub fn headless(mut self) -> Self {
        self.header = false;
        self
    }
    /// `selectable={false}`: no selection bar or shortcuts.
    pub fn not_selectable(mut self) -> Self {
        self.selectable = false;
        self.bar = None;
        self
    }
    /// `showSourceBadge={false}`.
    pub fn no_source_badge(mut self) -> Self {
        self.source_badge = false;
        self
    }
    /// `selectionControlsHostId`: the page draws [`track_select::selection_bar`]
    /// itself (in its toolbar group), so the list leaves it out.
    pub fn bar_elsewhere(mut self) -> Self {
        self.bar = None;
        self
    }
    /// `omitArtists`: rows crediting only these leave out the artist line.
    pub fn omit_artists(mut self, names: Vec<String>) -> Self {
        self.omit_artists = names;
        self
    }
    /// `extraColumn`.
    pub fn extra(mut self, extra: Extra) -> Self {
        self.extra = Some(extra);
        self
    }
    /// `emptyState`: shown instead of the table when there are no rows.
    pub fn empty(mut self, empty: El) -> Self {
        self.empty = Some(empty);
        self
    }
    /// Inside a `.refreshable` that's `stale`: the table dims to 55%.
    pub fn stale(mut self, stale: bool) -> Self {
        self.stale = stale;
        self
    }

    /// `.refreshable`'s dimming on one of the list's parts.
    fn dim(&self, e: El) -> El {
        e.opacity(if self.stale { 0.55 } else { 1.0 }).opacity_motion(crate::ui::motion::ease_out(150.0))
    }

    /// The selection bar this list draws (for a page that hosts it).
    pub fn selection_bar(&self, app: &App, t: &Theme, place: BarPlace) -> El {
        track_select::selection_bar(app, t, &self.key, self.source, place)
    }

    /// The list in a column: the selection bar, the header and every row.
    /// For short lists; [`TrackList::page`] virtualizes long ones.
    pub fn build(self, app: &App, t: &Theme) -> El {
        let items = (self.source)(app);
        if items.is_empty() {
            return self.empty.clone().unwrap_or_else(el);
        }
        if self.selectable {
            app.widgets.lists.mount(&self.key, self.source);
        }
        let mut c = col().key(format!("{}-list", self.key)).w_full().gap(self.gap);
        if let Some(place) = self.bar {
            c = c.child(self.selection_bar(app, t, place));
        }
        let mut table = col().w_full().child(self.header_row(app, t));
        for (n, tr) in items.iter().enumerate() {
            table = table.child(self.row(app, t, n, tr));
        }
        let table = self.dim(table);
        c.child(table)
    }

    /// Fixed-height album rows inside the original sleeve layout. Unlike `page`,
    /// this can sit beside the sticky cover without changing the page scroller.
    /// Keep the full body's height and mount the viewport plus one screen each
    /// side. The range moves in steps of half a screen, so a scroll re-runs the
    /// view only when its top row crosses one, not every frame.
    pub fn windowed(self, app: &App, t: &Theme, cx: &rune::Cx<App>) -> El {
        let items = (self.source)(app);
        if items.is_empty() {
            return self.empty.clone().unwrap_or_else(el);
        }
        if self.selectable {
            app.widgets.lists.mount(&self.key, self.source);
        }
        let body_key = format!("{}-windowed-body", self.key);
        let row_h = t.row_h();
        let (viewport_y, viewport_h) = cx.window_layout_with("content", |r| (r[1], r[3])).unwrap_or((0.0, 820.0));
        let visible = ((viewport_h / row_h).ceil() as usize).max(1);
        let step = (visible / 2).max(1);
        let first = cx.window_layout_with(&body_key, move |r| ((viewport_y - r[1]).max(0.0) / row_h) as usize / step).unwrap_or(0) * step;
        let range = windowed_range(items.len(), visible, first);
        let mut body = col().key(body_key).w_full().h(items.len() as f32 * t.row_h());
        for n in range {
            body = body.child(el().absolute(0.0, n as f32 * t.row_h()).w_full().h(t.row_h())
                .child(self.row(app, t, n, &items[n])));
        }
        let mut c = col().key(format!("{}-list", self.key)).w_full().gap(self.gap);
        if let Some(place) = self.bar {
            c = c.child(self.selection_bar(app, t, place));
        }
        c.child(self.dim(col().w_full().child(self.header_row(app, t)).child(body)))
    }

    /// The whole page as virtual rows of the content scroller: `head` (the
    /// page's header, padded like `.view`), then the selection bar and the
    /// table's header, one row per track, and `tail`. Return it as the
    /// page's view; only the rows near the viewport are built.
    pub fn page(self, app: &App, t: &Theme, head: El, tail: Option<El>) -> El {
        let pad = t.pad();
        let items = (self.source)(app);
        if self.selectable && !items.is_empty() {
            app.widgets.lists.mount(&self.key, self.source);
        }
        let count = items.len();
        // Rows: head, then (with tracks) the bar and the header, the tracks,
        // then the tail (or the empty state).
        let lead = if count == 0 { 1 } else { 1 + usize::from(self.bar.is_some()) + 1 };
        let total = lead + count + 1;
        let me = Rc::new(self);
        let (head, tail) = (Rc::new(head), Rc::new(tail));
        let keys = me.clone();
        let build = me.clone();
        col()
            .key(format!("{}-page", me.key))
            .w_full()
            .growth(GrowthSpec { edge: rune::edge::NO_MASK, ..GrowthSpec::default() })
            .virtual_rows(
                total,
                t.row_h(),
                move |app: &App, i| -> Cow<'_, str> {
                    let items = (keys.source)(app);
                    let lead = if items.is_empty() { 1 } else { 1 + usize::from(keys.bar.is_some()) + 1 };
                    if i == 0 {
                        Cow::Borrowed("page-head")
                    } else if i < lead {
                        Cow::Borrowed(if i + 1 == lead { "page-thead" } else { "page-bar" })
                    } else if i - lead < items.len() {
                        Cow::Owned(format!("t:{}", items[i - lead].id))
                    } else {
                        Cow::Borrowed("page-tail")
                    }
                },
                move |app: &App, i| {
                    let t = app.theme();
                    let pad = t.pad();
                    let items = (build.source)(app);
                    let lead = if items.is_empty() { 1 } else { 1 + usize::from(build.bar.is_some()) + 1 };
                    let wrap = |e: El| el().w_full().px(pad).child(e);
                    if i == 0 {
                        let g = if items.is_empty() && build.empty.is_none() { 0.0 } else { build.head_gap.unwrap_or(build.gap) };
                        return wrap((*head).clone()).pt(pad).pb(g);
                    }
                    if i < lead {
                        return if i + 1 == lead {
                            wrap(build.dim(build.header_row(app, &t)))
                        } else {
                            wrap(build.selection_bar(app, &t, BarPlace::Inline)).pb(build.gap)
                        };
                    }
                    if i - lead < items.len() {
                        let n = i - lead;
                        return wrap(build.dim(build.row(app, &t, n, &items[n])));
                    }
                    let mut end = col().w_full().px(pad).pb(pad);
                    if items.is_empty() {
                        end = end.child(build.empty.clone().unwrap_or_else(el));
                    }
                    if let Some(tail) = &*tail {
                        end = end.child(build.dim(tail.clone()));
                    }
                    end
                },
            )
            .virtual_rows_version((count, pad.to_bits(), lead, me.stale, items.revision, items.first().map(|t| t.id.clone()), items.last().map(|t| t.id.clone())))
    }

    fn row(&self, app: &App, t: &Theme, index: usize, tr: &TrackListItem) -> El {
        let artist = self.omit_artists.is_empty() || !track_row::credits_only(tr.artist.as_deref(), &self.omit_artists);
        track_row::track_row(
            app,
            t,
            RowSpec {
                list: &self.key,
                source: self.source,
                queue: self.queue.map_or(track_row::PlaySource::Rows(self.source), track_row::PlaySource::Shared),
                play: self.on_play.map(|action| track_row::RowPlay { action, index }),
                index,
                track: tr,
                cover: self.cover,
                album: self.album,
                source_badge: self.source_badge,
                headless: !self.header,
                artist,
                extra: self.extra.as_ref(),
            },
        )
    }

    /// `<thead>`: 40 px of 12 px labels over a hairline, with the
    /// select-all checkbox while selecting.
    fn header_row(&self, app: &App, t: &Theme) -> El {
        let items = (self.source)(app);
        let sel = app.widgets.lists.selection(&self.key);
        let label = |s: &str| -> El {
            if self.header { text(s).font(font(12.0, 500.0)).color(t.c.muted_foreground) } else { el() }
        };
        let label_end = |s: &str| -> El {
            if self.header { crate::ui::text_end(s, font(12.0, 500.0), t.c.muted_foreground) } else { el() }
        };
        // A headless table keeps its row for the (hidden) select-all box,
        // which holds it at the checkbox's 16 px (`.table-headless`).
        let h = if self.header { 40.0 } else { 16.0 };
        let mut r = row().key(format!("{}-thead", self.key)).w_full().h(h).items_center();
        if self.header {
            // `.table thead th { background: var(--background) }`: seen
            // where the table sits on a card (Replay's top tracks).
            r = css_border_bottom(r.pb(1.0).fill(t.c.background), 1.0, t.c.border);
        }
        let (all, some) = sel.all_some(items);
        let key = self.key.clone();
        let source = self.source;
        let check = track_select::checkbox(t, &format!("{}-checkall", self.key), all, some && !all, if all {
            "Deselect all tracks"
        } else {
            "Select all tracks"
        })
        .opacity(if sel.mode { 1.0 } else { 0.0 })
        .opacity_motion(crate::ui::motion::ease_out(150.0))
        .offset(if sel.mode { 0.0 } else { -4.0 }, 0.0)
        .offset_motion(crate::ui::motion::ease_out(150.0))
        .on_press(move |app: &mut App| track_select::select_all(app, &key, source));
        let check = if sel.mode { check } else { check.inert() };
        r = r.child(el().w(if sel.mode { 32.0 } else { 0.0 }).h_full().center().clip_rounded(0.0).child(check));
        r = r.child(row().w(40.0).px(8.0).justify_end().child(label_end("#")));
        if self.cover {
            r = r.child(el().w(if self.header { 44.0 } else { 56.0 }));
        }
        r = r.child(row().grow(1.0).min_w(0.0).px(8.0).child(label("Title")));
        if self.album {
            r = r.child(row().w_frac(0.25).px(8.0).child(label("Album")));
        }
        if let Some(x) = &self.extra {
            let mut c = row().w(x.width).px(8.0);
            if x.align_end {
                c = c.justify_end();
            }
            r = r.child(c.child(if x.align_end { label_end(x.header) } else { label(x.header) }));
        }
        r = r.child(row().w(64.0).px(8.0).justify_end().child(label_end("Time")));
        r.child(el().w(80.0)).cursor(Cursor::Default)
    }
}

/// `useMenuSelection`: the selection a right-click on `tr` acts on, when
/// the row is part of one of two or more.
pub fn menu_selection(app: &App, list: &str, source: Source, tr: &TrackListItem) -> Option<crate::overlays::track_menu::MenuSelection> {
    let sel = app.widgets.lists.selection(list);
    // Repeated rows of one ID still play as a single track.
    if !sel.mode || sel.ids.len() < 2 || !sel.ids.contains(&tr.id) {
        return None;
    }
    let tracks = sel.selected(source(app));
    if tracks.len() < 2 {
        return None;
    }
    let local = tracks.iter().any(track_row::is_local);
    Some(crate::overlays::track_menu::MenuSelection {
        tracks,
        list: Some((list.to_string(), source)),
        export_disabled_reason: (!local).then(|| track_select::EXPORT_DISABLED_REASON.to_string()),
    })
}

/// A page as the content scroller's virtual rows, for a table of its own
/// (the playlist's): `head` padded like `.view`, `count` rows keyed by
/// `row_key` and built by `row` only while near the viewport, then `tail`
/// and the view's bottom padding. Bump `version` when the rows' order or
/// keys change at the same count.
#[allow(clippy::too_many_arguments)]
pub fn virtual_page(
    t: &Theme,
    key: &str,
    count: usize,
    version: impl std::hash::Hash + 'static,
    head: El,
    tail: Option<El>,
    row_key: impl Fn(&App, usize) -> String + 'static,
    row: impl Fn(&App, usize) -> El + 'static,
) -> El {
    let (head, tail) = (Rc::new(head), Rc::new(tail));
    let pad = t.pad();
    col()
        .key(format!("{key}-page"))
        .w_full()
        .growth(GrowthSpec { edge: rune::edge::NO_MASK, ..GrowthSpec::default() })
        .virtual_rows(
            count + 2,
            t.row_h(),
            move |app: &App, i| -> Cow<'_, str> {
                if i == 0 {
                    Cow::Borrowed("page-head")
                } else if i <= count {
                    Cow::Owned(row_key(app, i - 1))
                } else {
                    Cow::Borrowed("page-tail")
                }
            },
            move |app: &App, i| {
                let pad = app.theme().pad();
                if i == 0 {
                    return el().w_full().px(pad).pt(pad).child((*head).clone());
                }
                if i <= count {
                    return el().w_full().px(pad).child(row(app, i - 1));
                }
                let mut end = col().w_full().px(pad).pb(pad);
                if let Some(tail) = &*tail {
                    end = end.child(tail.clone());
                }
                end
            },
        )
        .virtual_rows_version((count, pad.to_bits(), version))
}

/// A row's right-click: the track menu at the pointer, for the selection
/// when the row is part of one of two or more (`useMenuSelection`).
pub fn open_menu(app: &mut App, list: &str, source: Source, queue: track_row::PlaySource, tr: &TrackListItem, at: [f32; 2], play: Option<track_row::RowPlay>) {
    use crate::overlays::track_menu::{self, MenuContext};
    let selection = menu_selection(app, list, source, tr);
    let is_admin = app.me().is_some_and(|m| m.is_admin());
    let acts = track_row::actions(tr, is_admin);
    let ctx = MenuContext {
        queue: crate::player::Queue::new(queue.read(app)).into(),
        play,
        edit: acts.edit_metadata,
        move_to_album: acts.move_to_album,
        info: true,
        share: track_row::can_share(tr),
        selection,
    };
    track_menu::open(app, tr.clone(), at, ctx);
}

/// The rows to mount from `first` (at or above the top one shown, `visible`
/// rows a screen): a screen of overscan each side prevents gaps during
/// ordinary wheel/drag motion; clamping also handles a filtered list whose old
/// scroll position was near its end.
fn windowed_range(count: usize, visible: usize, first: usize) -> std::ops::Range<usize> {
    let first = first.min(count.saturating_sub(1));
    first.saturating_sub(visible)..(first + visible * 2 + 1).min(count)
}

#[cfg(test)]
mod windowed_tests {
    use super::windowed_range;
    #[test]
    fn large_album_window_is_bounded_and_reaches_both_ends() {
        // 674 px of 44 px rows: 16 a screen.
        assert_eq!(windowed_range(4635, 16, 0), 0..33);
        let end = windowed_range(4635, 16, 4619);
        assert!(end.contains(&4634));
        assert!(end.len() <= 49);
        assert_eq!(windowed_range(4, 16, 4619), 0..4);
        assert!(windowed_range(0, 16, 0).is_empty());
    }
}
