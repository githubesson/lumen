//! `lib/useTrackSelection.ts`, `TrackCheckbox.tsx` and
//! `TrackSelectionToolbar.tsx` (`library.css`, `segmented.css`): a track
//! table's selection mode, its checkboxes and the bar above it.
//!
//! Each list keeps its selection in [`Lists`] under the list's key, so a page
//! that shows the bar somewhere else (Library's toolbar group) reads the same
//! state with [`selection_bar`].

use std::cell::{Cell, RefCell};
use std::collections::{HashMap, HashSet};

use rune::{Color, Cursor, El, Key, KeyEvent, LineCap, Shape, Tx, canvas, el, row, text};

use crate::api::TrackListItem;
use crate::app::App;
use crate::theme::{Theme, color_mix};
use crate::ui::{Btn, BtnState, font, ico, iconbtn, icons as i, line, tnum};

mod rows;
pub use rows::TrackRows;

/// Where a list reads its rows from: a field of the app's state.
pub type Source = fn(&App) -> TrackRows<'_>;

/// Why the selection's Export can't run.
pub const EXPORT_DISABLED_REASON: &str = "Selected streaming tracks cannot be exported as files.";

/// One list's `useTrackSelection` state.
#[derive(Clone, Debug, Default)]
pub struct Selection {
    pub mode: bool,
    pub ids: HashSet<String>,
    /// The row the last plain click toggled, where a Shift-click range starts.
    pub last_index: Option<usize>,
    pub exporting: bool,
    pub notice: Option<String>,
    /// Each selected ID matches exactly one row in this revision.
    /// A toggle can update counts in O(1).
    totals: Option<Totals>,
    /// All selected IDs were visible in this revision (duplicates allowed).
    validated: Option<u64>,
    /// Exact toolbar counts for partial selections, including duplicate rows.
    visible: Cell<Option<(u64, usize, bool)>>,
    /// Saved positions in display order for repeated playlist menus.
    menu_rows: RefCell<(Option<u64>, Vec<usize>)>,
}

#[derive(Clone, Copy, Debug)]
struct Totals {
    revision: u64,
    local: usize,
}

impl Selection {
    /// The selected rows of `items`, in list order (`selectedItems`).
    pub fn selected(&self, items: TrackRows<'_>) -> Vec<TrackListItem> {
        items.selected(self)
    }

    fn invalidate_rows(&mut self) {
        self.visible.take();
        self.menu_rows.take();
    }

    /// Count rows as well as local (exportable) tracks. Duplicate IDs
    /// and stale selections always use the rows themselves as the authority.
    fn totals(&self, items: TrackRows<'_>) -> (usize, bool) {
        if self.ids.is_empty() { return (0, false); }
        if let Some(t) = self.totals.filter(|t| Some(t.revision) == items.revision) {
            return (self.ids.len(), t.local != 0);
        }
        if let Some((rev, count, local)) = self.visible.get()
            && Some(rev) == items.revision
        {
            return (count, local);
        }
        let mut count = 0;
        let mut local = false;
        for t in items.rows().filter(|t| self.ids.contains(t.id)) {
            count += 1;
            local |= t.local;
        }
        self.visible.set(items.revision.map(|rev| (rev, count, local)));
        (count, local)
    }

    pub fn all_some(&self, items: TrackRows<'_>) -> (bool, bool) {
        let (n, _) = self.totals(items);
        (n > 0 && n == items.len(), n > 0)
    }

    /// A new selection starts at zero. After a refresh, keep the IDs still
    /// present and count their local rows once, even if the order changed.
    fn revalidate_unique(&mut self, items: TrackRows<'_>, revision: u64) {
        let mut local = 0;
        if !self.ids.is_empty() {
            let mut kept = HashSet::with_capacity(self.ids.len());
            for row in items.rows() {
                if let Some(id) = self.ids.take(row.id) {
                    kept.insert(id);
                    local += usize::from(row.local);
                    if self.ids.is_empty() { break; }
                }
            }
            self.ids = kept;
        }
        self.totals = Some(Totals { revision, local });
    }
}

/// Every list's selection, by list key, and the selectable lists the last
/// view drew (they take the `v`, Escape and Ctrl+A shortcuts).
#[derive(Default)]
pub struct Lists {
    map: HashMap<String, Selection>,
    empty: Selection,
    mounted: RefCell<Vec<(String, Source)>>,
    /// Hearts that just turned on, by track id: they pop once.
    pub pops: HashMap<String, u32>,
}

impl Lists {
    /// The list's selection (an empty one for a list nobody has touched).
    pub fn selection(&self, key: &str) -> &Selection {
        self.map.get(key).unwrap_or(&self.empty)
    }
    pub fn entry(&mut self, key: &str) -> &mut Selection {
        self.map.entry(key.to_string()).or_default()
    }
    pub fn is_selecting(&self, key: &str) -> bool {
        self.map.get(key).is_some_and(|s| s.mode)
    }
    /// Called while a list draws: it takes the selection shortcuts until the
    /// next view runs.
    pub fn mount(&self, key: &str, source: Source) {
        let mut m = self.mounted.borrow_mut();
        if !m.iter().any(|(k, _)| k == key) {
            m.push((key.to_string(), source));
        }
    }
    /// Start of a view run: forget the lists the last one drew.
    pub fn begin_frame(&self) {
        self.mounted.borrow_mut().clear();
    }
    fn active(&self) -> Option<(String, Source)> {
        self.mounted.borrow().first().cloned()
    }
}

/// `setSelectionMode(!selectionMode)` (the toolbar's Select, the `v` key).
pub fn toggle_mode(app: &mut App, key: &str) {
    let s = app.widgets.lists.entry(key);
    s.mode = !s.mode;
    s.notice = None;
}

/// The toolbar's clear button and Escape: leave selection mode and drop it.
pub fn clear(app: &mut App, key: &str) {
    let s = app.widgets.lists.entry(key);
    s.mode = false;
    s.ids.clear();
    s.totals = None;
    s.validated = None;
    s.invalidate_rows();
    s.last_index = None;
    s.notice = None;
}

/// `selectAll`: everything, or nothing when everything already is.
pub fn select_all(app: &mut App, key: &str, source: Source) {
    select_every_row(app, key, source, true);
}

fn select_every_row(app: &mut App, key: &str, source: Source, toggle: bool) {
    let items = source(app);
    let all = toggle && app.widgets.lists.selection(key).all_some(items).0;
    let mut local = 0;
    let ids = if all {
        HashSet::new()
    } else {
        items.rows().map(|t| {
            local += usize::from(t.local);
            t.id.to_string()
        }).collect()
    };
    let revision = items.revision;
    let totals = revision.filter(|_| ids.len() == items.len()).map(|revision| Totals { revision, local });
    let s = app.widgets.lists.entry(key);
    s.ids = ids;
    s.totals = totals;
    s.validated = revision;
    s.invalidate_rows();
    if s.ids.is_empty() { s.last_index = None; }
    s.mode = true;
    s.notice = None;
}

/// `toggleSelection`: one row, or with `range` every row from the last one
/// toggled to this one.
pub fn toggle_row(app: &mut App, key: &str, source: Source, id: &str, index: usize, range: bool) {
    // Take the selection out while borrowing the rows through Source.
    // Copy only IDs that enter the selection, even for a very long list.
    let mut s = std::mem::take(app.widgets.lists.entry(key));
    let items = source(app);
    s.mode = true;
    s.notice = None;
    // Drop stale IDs after filtering or removing tracks. A handful of
    // short-circuiting scans is cheaper than indexing the entire list.
    let revision = items.revision.filter(|_| items.row(index).is_some_and(|row| row.id == id));
    s.invalidate_rows();
    s.totals = s.totals.filter(|t| Some(t.revision) == revision);
    if let Some(revision) = revision && items.unique_ids && s.totals.is_none() {
        s.revalidate_unique(items, revision);
    } else if revision.is_none() || revision != s.validated {
        if s.ids.len() <= 4 {
            s.ids.retain(|id| items.rows().any(|t| t.id == id));
        } else {
            let visible: HashSet<_> = items.rows().map(|t| t.id).collect();
            s.ids.retain(|id| visible.contains(id.as_str()));
        }
    }
    s.validated = revision;
    match s.last_index {
        Some(last) if range => {
            let (from, to) = (last.min(index), last.max(index));
            for i in from..to.saturating_add(1).min(items.len()) {
                let Some(t) = items.row(i) else { continue };
                if !s.ids.contains(t.id) {
                    s.ids.insert(t.id.to_string());
                    if let Some(totals) = &mut s.totals {
                        totals.local += usize::from(t.local);
                    }
                }
            }
        }
        _ => {
            let removed = s.ids.remove(id);
            if !removed { s.ids.insert(id.to_string()); }
            if let Some(totals) = &mut s.totals && items.row(index).is_some_and(|row| row.local) {
                if removed { totals.local -= 1; } else { totals.local += 1; }
            }
        }
    }
    s.last_index = if s.ids.is_empty() { None } else { Some(index) };
    *app.widgets.lists.entry(key) = s;
}

/// Snapshot the selected library files, then ask for a destination.
pub fn export_selected(app: &mut App, key: &str, source: Source) {
    let s = app.widgets.lists.selection(key);
    if s.exporting {
        return;
    }
    let tracks: Vec<_> = source(app).rows()
        .filter(|t| t.local && s.ids.contains(t.id))
        .map(|t| crate::desktop::export::ExportTrack::new(t.id, t.title, t.artist))
        .collect();
    if tracks.is_empty() {
        return;
    }
    let Some(client) = app.client.as_ref().map(|c| c.for_session()) else { return };
    {
        let e = app.widgets.lists.entry(key);
        e.exporting = true;
        e.notice = None;
    }
    let key = key.to_string();
    // The folder picker needs the window's Tx on the next frame.
    crate::overlays::later(app, move |app: &mut App, tx: &mut Tx| {
        crate::desktop::export::export_track_files(app, tx, client, tracks, move |app, res| {
            if res.canceled {
                return export_done(app, &key, "Export canceled.".into());
            }
            if let Some(e) = res.error.filter(|_| res.saved == 0 && res.failed == 0) {
                return export_done(app, &key, e);
            }
            let suffix = if res.failed > 0 { format!(", {} failed", res.failed) } else { String::new() };
            let plural = if res.saved == 1 { "" } else { "s" };
            export_done(app, &key, format!("Exported {} file{plural}{suffix}.", res.saved));
        });
    });
}

fn export_done(app: &mut App, key: &str, notice: String) {
    let e = app.widgets.lists.entry(key);
    e.exporting = false;
    e.notice = Some(if notice.is_empty() { "Export failed.".into() } else { notice });
}

/// The selection shortcuts (`useKey` in the hook): `v` toggles selection
/// mode, Escape leaves it, Ctrl+A selects every row while selecting.
pub fn on_key(app: &mut App, ev: &KeyEvent, tx: &mut Tx) -> bool {
    let Some((key, source)) = app.widgets.lists.active() else { return false };
    let typing = tx.focused().is_some_and(|f| f.contains("input") || f.contains("search"));
    match &ev.key {
        Key::Text(t) if t == "v" && !ev.mods.cmd && !ev.mods.alt && !typing => {
            toggle_mode(app, &key);
            true
        }
        Key::Escape if app.widgets.lists.is_selecting(&key) => {
            clear(app, &key);
            true
        }
        Key::Command('a') if app.widgets.lists.is_selecting(&key) && !typing => {
            select_every_row(app, &key, source, false);
            true
        }
        _ => false,
    }
}

/// `.track-check`: Chromium's 16 px checkbox in `accent-color: var(--primary)`,
/// with its indeterminate dash for "some selected".
pub fn checkbox(t: &Theme, key: &str, checked: bool, indeterminate: bool, label: &str) -> El {
    let on = checked || indeterminate;
    // Chromium picks the mark's colour for contrast against the accent.
    let (fill, mark) = (t.c.primary, crate::ui::native::field(t));
    let mut b = el()
        .key(key)
        .size(16.0, 16.0)
        .radius(2.0)
        .role("checkbox")
        .label(label)
        .cursor(Cursor::Pointer)
        .focusable(true);
    b = if indeterminate { b.checked_mixed() } else { b.checked(checked) };
    if on {
        b = b.fill(fill);
        let shape = if indeterminate {
            Shape::new().line([3.2, 8.0], [12.8, 8.0], 2.5, LineCap::Butt, mark)
        } else {
            // Fitted to Chromium's mark at 16 px.
            Shape::new().stroke(vec![[3.5, 8.1], [6.3, 11.5], [12.1, 3.7]], 2.2, mark)
        };
        b = b.child(canvas(shape).size(16.0, 16.0));
    } else {
        b = b.fill(crate::ui::native::field(t)).border(1.0, crate::ui::native::ring(t));
    }
    b
}

/// How [`selection_bar`] sits: above the table, portaled into a page's host
/// (`track-selectbar-attached`, e.g. the album sleeve's tool row), or into a
/// `.toolbar-group` (Library's toolbar).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum BarPlace {
    Inline,
    Attached,
    Group,
}

/// `TrackSelectionToolbar`: the count and Select, or while selecting the
/// count, Select all / Deselect all, Export files and the clear button.
pub fn selection_bar(app: &App, t: &Theme, key: &str, source: Source, place: BarPlace) -> El {
    let s = app.widgets.lists.selection(key);
    // Outside selection mode only an inline bar shows a count. In
    // particular, avoid materializing a playlist's rows just to show Select.
    let items = if (s.mode && !s.ids.is_empty()) || (!s.mode && place == BarPlace::Inline) { source(app) } else { TrackRows::default() };
    let (count, local) = if s.mode { s.totals(items) } else { (0, false) };
    let all = count > 0 && count == items.len();
    let some = count > 0;
    let export_disabled = !local;
    let total = items.len();
    let status_text = if s.mode {
        format!("{count} selected")
    } else {
        format!("{total} track{}", if total == 1 { "" } else { "s" })
    };
    let k = key.to_string();
    let group = place == BarPlace::Group;

    let mut bar = row().key(format!("{key}-selectbar")).items_center();
    bar = match place {
        BarPlace::Inline => bar.w_full().min_h(38.0).gap(8.0).pb(8.0),
        BarPlace::Attached => bar.min_h(30.0).gap(6.0),
        BarPlace::Group => bar.min_h(26.0).gap(2.0),
    };

    // `.track-selectbar-status`: hidden in a host until selecting.
    if place == BarPlace::Inline || s.mode {
        let style = if group { font(14.0, 500.0) } else { tnum(font(12.0, 400.0)) };
        let ink = if group { t.c.foreground } else { t.c.muted_foreground };
        let mut status = row().key(format!("{key}-selectstatus")).gap(10.0).items_center().min_w(0.0);
        status = match place {
            BarPlace::Inline => status.grow(1.0),
            BarPlace::Attached => status.max_w(220.0).clip_rounded(0.0),
            BarPlace::Group => status.px(6.0),
        };
        status = status.child(text(status_text).font(style).color(ink));
        if let Some(n) = &s.notice {
            status = status.child(line(n.clone(), tnum(font(12.0, 400.0)), t.c.muted_foreground));
        }
        bar = bar.child(status);
    }

    if s.mode {
        let k1 = k.clone();
        let all_label = if all { "Deselect all" } else { "Select all" };
        bar = bar.child(bar_btn(t, &format!("{key}-selectall"), all_label, None, false, group).on_press(move |app: &mut App| {
            select_all(app, &k1, source)
        }));
        let k2 = k.clone();
        let busy = s.exporting;
        let mut export =
            bar_btn(t, &format!("{key}-export"), if busy { "Exporting..." } else { "Export files" }, Some(&i::DOWNLOAD), !some || export_disabled || busy, group);
        if group {
            export = export.ml(6.0);
        }
        if export_disabled && some {
            export = crate::ui::tooltip::tip(export, &format!("{key}-export"), EXPORT_DISABLED_REASON);
        }
        bar = bar.child(export.on_press(move |app: &mut App| export_selected(app, &k2, source)));
        let k3 = k.clone();
        let size = if group { 26.0 } else { 30.0 };
        let mut close = iconbtn(t, &format!("{key}-selectclear"), &i::X, 16.0, BtnState::default())
            .size(size, size)
            .label("Clear selection");
        if group {
            close = toolbar_look(t, close).ml(6.0);
        }
        let close = crate::ui::tooltip::tip(close, &format!("{key}-selectclear"), "Clear selection");
        bar = bar.child(close.on_press(move |app: &mut App| clear(app, &k3)));
    } else {
        let k4 = k.clone();
        bar = bar.child(
            bar_btn(t, &format!("{key}-select"), "Select", Some(&i::CHECK), false, group)
                .on_press(move |app: &mut App| toggle_mode(app, &k4)),
        );
    }
    bar
}

/// `TrackSelectionToolbarPlaceholder`: a disabled Select in the host while
/// the list loads.
pub fn selection_bar_placeholder(t: &Theme, key: &str, place: BarPlace) -> El {
    let group = place == BarPlace::Group;
    row()
        .key(format!("{key}-selectbar"))
        .min_h(if group { 26.0 } else { 30.0 })
        .items_center()
        .child(bar_btn(t, &format!("{key}-select"), "Select", Some(&i::CHECK), true, group))
}

/// `.track-selectbar .btn` (30 px) or, in a toolbar group, its 26 px
/// borderless segment.
fn bar_btn(t: &Theme, key: &str, label: &str, glyph: Option<&'static rune::Icon>, disabled: bool, group: bool) -> El {
    if !group {
        let mut b = Btn::new(key, label).disabled(disabled);
        if let Some(g) = glyph {
            b = b.icon(g);
        }
        return b.build(t).h(30.0);
    }
    let ink = t.c.muted_foreground;
    let mut b = row()
        .key(key)
        .h(26.0)
        .px(9.0)
        .gap(6.0)
        .items_center()
        .radius(t.radius_md())
        .role("button")
        .label(label);
    if let Some(g) = glyph {
        b = b.child(ico(g, 14.0, ink).group_color(t.c.foreground));
    }
    b = b.child(text(label).font(font(14.0, 500.0)).color(ink).group_color(t.c.foreground));
    if disabled {
        b.opacity(0.5).disabled(true).cursor(Cursor::NotAllowed)
    } else {
        b.hover(color_mix(t.c.foreground, 0.07, Color::TRANSPARENT)).press_scale(0.97).cursor(Cursor::Pointer).focusable(true)
    }
}

/// `.toolbar-group .iconbtn`: a 26 px square in the group's muted ink.
fn toolbar_look(t: &Theme, b: El) -> El {
    b.size(26.0, 26.0).radius(t.radius_md()).hover(color_mix(t.c.foreground, 0.07, Color::TRANSPARENT))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::player::core::track;

    fn items(app: &App) -> TrackRows<'_> {
        TrackRows::new(&app.pages.favorites.tracks)
    }

    #[test]
    fn opening_the_export_picker_makes_no_requests() {
        let server = crate::api::testing::MockServer::start(vec![]);
        let mut app = App::for_tests(Some(server.client()));
        app.settle_sync();
        app.pages.favorites.tracks = ["a", "b", "c"].map(track).to_vec().into();
        select_all(&mut app, "list", items);
        export_selected(&mut app, "list", items);
        assert!(app.widgets.lists.selection("list").exporting);
        assert!(server.requests().is_empty());
    }

    #[test]
    fn ranges_and_toggles_prune_ids_after_the_source_changes() {
        let mut app = App::for_tests(None);
        app.pages.favorites.tracks = ["a", "b", "c", "d", "e", "f", "g"].map(track).to_vec().into();
        select_all(&mut app, "list", items);
        std::sync::Arc::make_mut(&mut app.pages.favorites.tracks).truncate(4);
        toggle_row(&mut app, "list", items, "b", 1, false);
        let s = app.widgets.lists.selection("list");
        assert_eq!(s.ids.len(), 3);
        assert!(["a", "c", "d"].iter().all(|id| s.ids.contains(*id)));
        assert_eq!(s.last_index, Some(1));
        std::sync::Arc::make_mut(&mut app.pages.favorites.tracks).remove(0);
        toggle_row(&mut app, "list", items, "b", 0, true);
        let s = app.widgets.lists.selection("list");
        assert!(!s.ids.contains("a"));
        assert_eq!(s.all_some(items(&app)), (true, true));
        select_all(&mut app, "list", items);
        let s = app.widgets.lists.selection("list");
        assert!(s.mode && s.ids.is_empty() && s.last_index.is_none());
    }

    #[test]
    fn a_new_heart_keeps_incremental_selection_after_an_unchanged_refresh() {
        use crate::api::testing::{MockServer, Res};
        use crate::pages::favorites::{refresh, selection_rows, toggle};

        let reply = |rows: &[TrackListItem]| Res::json(&serde_json::to_string(rows).unwrap());
        let rows = ["c", "a", "b"].map(track);
        let server = MockServer::start(vec![reply(&rows[1..]), Res::new(204), reply(&rows[..1]), reply(&rows)]);
        let mut app = App::for_tests(Some(server.client()));
        refresh(&mut app);
        app.settle_sync();
        toggle(&mut app, "c");
        app.settle_sync();
        let revision = selection_rows(&app).revision.unwrap();
        refresh(&mut app);
        app.settle_sync();
        assert!(app.pages.favorites.error.is_none());
        assert_eq!(*app.pages.favorites.tracks, rows);
        assert_eq!(selection_rows(&app).revision, Some(revision));
        toggle_row(&mut app, "favorites", selection_rows, "c", 0, false);
        let s = app.widgets.lists.selection("favorites");
        assert_eq!(s.totals(selection_rows(&app)), (1, true));
        assert_eq!(s.totals.unwrap().revision, revision);
        assert!(s.visible.get().is_none());
    }

    #[test]
    fn unique_partial_selection_tracks_local_rows_across_ranges_and_refreshes() {
        let mut app = App::for_tests(None);
        let remote = |id| TrackListItem { source: Some(crate::api::TrackSource::Tidal), ..track(id) };
        app.pages.favorites.tracks = vec![remote("a"), track("b"), remote("c")].into();
        let first: Source = |a| items(a).versioned(1).unique_ids();
        let check = |app: &App, source: Source, count, local| {
            let s = app.widgets.lists.selection("list");
            assert_eq!(s.totals(source(app)), (count, local != 0));
            assert_eq!(s.totals.unwrap().local, local);
            assert!(s.visible.get().is_none());
        };
        toggle_row(&mut app, "list", first, "c", 2, false);
        check(&app, first, 1, 0);
        toggle_row(&mut app, "list", first, "a", 0, true);
        check(&app, first, 3, 1);
        toggle_row(&mut app, "list", first, "b", 1, false);
        check(&app, first, 2, 0);

        app.pages.favorites.tracks = vec![track("c"), remote("b"), track("d")].into();
        let next: Source = |a| items(a).versioned(2).unique_ids();
        assert_eq!(app.widgets.lists.selection("list").totals(next(&app)), (1, true));
        toggle_row(&mut app, "list", next, "b", 1, false);
        check(&app, next, 2, 1);
        toggle_row(&mut app, "list", next, "c", 0, false);
        check(&app, next, 1, 0);
        toggle_row(&mut app, "list", next, "b", 1, false);
        check(&app, next, 0, 0);
        assert!(app.widgets.lists.selection("list").last_index.is_none());
    }

    #[test]
    fn unique_rows_still_require_a_matching_click_and_revision() {
        let mut app = App::for_tests(None);
        app.pages.favorites.tracks = vec![track("a")].into();
        let source: Source = |a| items(a).versioned(1).unique_ids();
        toggle_row(&mut app, "list", source, "gone", 0, false);
        let s = app.widgets.lists.selection("list");
        assert!(s.totals.is_none());
        assert_eq!(s.totals(source(&app)), (0, false));
        toggle_row(&mut app, "list", source, "a", 0, false);
        assert_eq!(app.widgets.lists.selection("list").totals(source(&app)), (1, true));
        clear(&mut app, "list");
        let unknown: Source = |a| items(a).versioned(0).unique_ids();
        toggle_row(&mut app, "list", unknown, "a", 0, false);
        assert!(app.widgets.lists.selection("list").totals.is_none());
    }

    #[test]
    fn versioned_partial_selections_recount_on_change_and_prune_missing_ids() {
        let mut app = App::for_tests(None);
        app.pages.favorites.tracks = vec![track("a"), track("a"), track("c")].into();
        let first: Source = |a| items(a).versioned(1);
        toggle_row(&mut app, "list", first, "a", 0, false);
        assert_eq!(app.widgets.lists.selection("list").totals(first(&app)), (2, true));
        assert_eq!(app.widgets.lists.selection("list").visible.get(), Some((1, 2, true)));
        app.pages.favorites.tracks = vec![track("c")].into();
        let next: Source = |a| items(a).versioned(2);
        assert_eq!(app.widgets.lists.selection("list").totals(next(&app)), (0, false));
        toggle_row(&mut app, "list", next, "c", 0, false);
        let s = app.widgets.lists.selection("list");
        assert_eq!(s.ids.len(), 1);
        assert_eq!(s.totals(next(&app)), (1, true));
    }

    #[test]
    fn versioned_totals_count_local_rows_ranges_and_duplicate_ids() {
        let mut app = App::for_tests(None);
        let mut remote = track("remote");
        remote.source = Some(crate::api::TrackSource::Tidal);
        app.pages.favorites.tracks = vec![track("a"), remote.clone(), track("c")].into();
        let source: Source = |a| items(a).versioned(1);
        select_all(&mut app, "list", source);
        let totals = |app: &App| app.widgets.lists.selection("list").totals(source(app));
        assert_eq!(totals(&app), (3, true));
        toggle_row(&mut app, "list", source, "c", 2, false);
        toggle_row(&mut app, "list", source, "a", 0, false);
        assert_eq!(totals(&app), (1, false));
        toggle_row(&mut app, "list", source, "c", 2, true);
        assert_eq!(totals(&app), (3, true));
        app.pages.favorites.tracks = vec![track("a"), remote, track("a")].into();
        let source: Source = |a| items(a).versioned(2);
        clear(&mut app, "list");
        select_all(&mut app, "list", source);
        assert!(app.widgets.lists.selection("list").totals.is_none());
        assert_eq!(app.widgets.lists.selection("list").totals(source(&app)), (3, true));
        toggle_row(&mut app, "list", source, "a", 0, false);
        assert_eq!(app.widgets.lists.selection("list").totals(source(&app)), (1, false));
    }
}
