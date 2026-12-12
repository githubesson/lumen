//! `AdminLibrary.tsx` (`LibraryAdminSection`), `MusicRootsSection.tsx` and
//! `IngestErrorsList.tsx`: the configured folders with their sizes, the
//! full-library rescan and its progress, the files that failed to import,
//! plus the separate TIDAL and Imports destinations.

use std::time::Duration;

use rune::{El, TextEdit, col, el, row, text};

use super::table::{self, Action, Cell, Col, Empty, Line, Part};
use super::{Section, call_long, format, parts, pins, remove_folder, section_call, tidal, visit_call};
use crate::api::Cancel;
use crate::api::admin::{self as api, IngestErrors, MusicRoot, MusicRootUsage, RescanStatus};
use crate::app::App;
use crate::core::admin::music_roots::{self as roots, MAX_RESCAN_POLL_FAILURES};
use crate::format::{fmt_bytes, group_thousands};
use crate::resource::{self, Res, load};
use crate::theme::Theme;
use crate::ui::tooltip::TipExt;
use crate::ui::{Btn, font, icons as i, tnum};

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
enum UsageRefresh {
    Idle,
    Pending,
    Running,
}

pub struct State {
    pub roots: Res<Vec<MusicRoot>>,
    /// The section's own error (a failed action), over the roots' load error.
    pub action_error: Option<String>,
    pub usage: Res<MusicRootUsage>,
    /// Keep a forced measurement alive across tab changes.
    refresh_usage: UsageRefresh,
    pub ingest: Res<IngestErrors>,
    pub show_errors: bool,
    pub rescan: Option<RescanStatus>,
    /// Status discovery must not overwrite a scan started in the meantime.
    discovery: Option<u64>,
    starting: bool,
    scan_error: Option<String>,
    /// The watch under way: its ticket, and what stops it.
    watch: Option<(u64, Cancel)>,
    pub path: TextEdit,
    pub label: TextEdit,
    pub adding: bool,
    pub show_form: bool,
    pub remove: remove_folder::State,
}

impl Default for State {
    fn default() -> Self {
        State {
            roots: Res::default(),
            action_error: None,
            usage: Res::default(),
            refresh_usage: UsageRefresh::Idle,
            ingest: Res::default(),
            show_errors: false,
            rescan: None,
            discovery: None,
            starting: false,
            scan_error: None,
            watch: None,
            path: TextEdit::new(""),
            label: TextEdit::new(""),
            adding: false,
            show_form: false,
            remove: Default::default(),
        }
    }
}

fn st(app: &mut App) -> &mut State {
    &mut app.pages.admin.library
}

fn roots_res(app: &mut App) -> Option<&mut Res<Vec<MusicRoot>>> {
    Some(&mut app.pages.admin.library.roots)
}
fn usage_res(app: &mut App) -> Option<&mut Res<MusicRootUsage>> {
    Some(&mut app.pages.admin.library.usage)
}
fn ingest_res(app: &mut App) -> Option<&mut Res<IngestErrors>> {
    Some(&mut app.pages.admin.library.ingest)
}
fn path_edit(app: &mut App) -> &mut TextEdit {
    &mut app.pages.admin.library.path
}
fn label_edit(app: &mut App) -> &mut TextEdit {
    &mut app.pages.admin.library.label
}

/// The section mounts: fresh forms, then everything it shows loads.
pub fn mount(app: &mut App, section: Section) {
    let s = st(app);
    s.action_error = None;
    s.show_form = false;
    s.show_errors = false;
    s.path = TextEdit::new("");
    s.label = TextEdit::new("");
    s.adding = false;
    s.remove = Default::default();
    reload_roots(app, |_| {});
    if section == Section::Tidal {
        tidal::mount(app);
        super::auto_download::mount(app);
        return;
    }
    if section == Section::Imports {
        pins::mount(app);
        return;
    }
    // A normal read can return cached counts while a forced walk is running.
    if st(app).refresh_usage != UsageRefresh::Running {
        reload_usage(app);
    }
    reload_errors(app);
    super::analysis::mount(app);
    // An idle status still carries the last scan's counts; only a scan
    // running now (another admin's, say) is followed.
    let s = st(app);
    if s.watch.is_some() || s.starting || s.discovery.is_some() {
        return;
    }
    let id = resource::ticket();
    s.discovery = Some(id);
    visit_call(app, api::rescan_status, move |app, r| {
        if st(app).discovery != Some(id) {
            return;
        }
        st(app).discovery = None;
        if let Ok(status) = r {
            let running = status.running;
            st(app).scan_error = None;
            st(app).rescan = Some(status);
            if running {
                watch(app);
            }
        }
    });
}

pub fn reload_roots(app: &mut App, then: impl FnOnce(&mut App) + Send + 'static) {
    load(app, roots_res, api::list_music_roots, "Failed to load roots.", then);
}

fn reload_usage(app: &mut App) {
    let refresh = st(app).refresh_usage != UsageRefresh::Idle;
    if refresh {
        st(app).refresh_usage = UsageRefresh::Running;
    }
    load(app, usage_res, move |c| api::music_root_usage(c, refresh), "Couldn't measure the folders.", move |app| {
        let s = st(app);
        // `load` runs this callback even for a superseded request. A newer
        // scan may also have queued its own measurement while on another tab.
        if refresh && !s.usage.loading && s.refresh_usage == UsageRefresh::Running {
            s.refresh_usage = if s.usage.error.is_some() { UsageRefresh::Pending } else { UsageRefresh::Idle };
        }
    });
}

fn reload_errors(app: &mut App) {
    load(app, ingest_res, api::list_ingest_errors, "the request failed", |_| {});
}

/// `onError`: the banner the folders and the pinned sources share ("" clears).
pub fn on_error(app: &mut App, message: &str) {
    if message.is_empty() && app.pages.admin.section == Section::Library {
        st(app).scan_error = None;
    }
    st(app).action_error = (!message.is_empty()).then(|| message.to_string());
}

pub(super) fn leave(s: &mut State) {
    if let Some((_, cancel)) = s.watch.take() {
        cancel.cancel();
    }
    s.discovery = None;
    s.starting = false;
    s.scan_error = None;
    s.rescan = None;
}

/// Follow a scan known to be running until it finishes (`watchRescan`,
/// reading every second); then the folder sizes and the import errors catch
/// up. The reads run on a thread of their own for as long as the scan does.
fn watch(app: &mut App) {
    let s = st(app);
    s.scan_error = None;
    let (ticket, cancel) = (resource::ticket(), Cancel::new());
    s.watch = Some((ticket, cancel.clone()));
    let sender = app.net.sender();
    call_long(
        app,
        "lumen-rescan-watch",
        move |c| {
            let progress = |status: &RescanStatus| {
                // The finished status comes with the result.
                if !status.running {
                    return;
                }
                let (cancel, status) = (cancel.clone(), status.clone());
                sender.send(move |app| {
                    if !cancel.is_cancelled() && st(app).watch.as_ref().is_some_and(|(t, _)| *t == ticket) {
                        st(app).rescan = Some(status);
                    }
                });
            };
            roots::watch_rescan(|| api::rescan_status(c), progress, Duration::from_secs(1), MAX_RESCAN_POLL_FAILURES, || false, &cancel)
        },
        move |app, finished| {
            let s = st(app);
            if !s.watch.as_ref().is_some_and(|(t, _)| *t == ticket) {
                return;
            }
            s.watch = None;
            match finished {
                None => s.scan_error = Some("Lost track of the rescan: the server stopped answering. It may still be running.".into()),
                Some(status) => {
                    let changed = roots::rescan_changed_library(Some(&status));
                    st(app).rescan = Some(status);
                    if changed {
                        crate::pages::library_changed(app);
                    }
                    st(app).refresh_usage = UsageRefresh::Pending;
                    if app.pages.admin.section == Section::Library {
                        reload_usage(app);
                        reload_errors(app);
                    }
                }
            }
        },
    );
}

fn start_rescan(app: &mut App) {
    on_error(app, "");
    let s = st(app);
    if s.starting || s.watch.is_some() {
        return;
    }
    s.discovery = None;
    s.starting = true;
    s.scan_error = None;
    visit_call(app, api::start_rescan, |app, result| {
        st(app).starting = false;
        match result {
            Err(e) => st(app).scan_error = Some(super::error_message(&e, "Failed to start rescan.")),
            Ok(()) => {
                st(app).rescan = Some(RescanStatus { running: true, ..Default::default() });
                watch(app);
            }
        }
    });
}

/// `addMusicRootInput`: the trimmed path and label, or None without a path.
fn add_input(s: &State) -> Option<(String, Option<String>)> {
    roots::add_music_root_input(&s.path.text, &s.label.text)
}

fn add(app: &mut App) {
    let s = st(app);
    if s.adding {
        return;
    }
    let Some((path, label)) = add_input(s) else { return };
    s.adding = true;
    on_error(app, "");
    section_call(
        app,
        move |c| api::add_music_root(c, &path, label.as_deref()),
        |app, r| match r {
            Ok(_) => {
                let s = st(app);
                s.show_form = false;
                s.path = TextEdit::new("");
                s.label = TextEdit::new("");
                reload_roots(app, |app| st(app).adding = false);
                reload_usage(app);
                // Import errors are listed for the folders being scanned, which just changed.
                reload_errors(app);
            }
            Err(e) => {
                on_error(app, &super::error_message(&e, "Failed to add root."));
                st(app).adding = false;
            }
        },
    );
}

fn toggle(app: &mut App, root: &MusicRoot) {
    on_error(app, "");
    let (id, enabled) = (root.id.clone(), !root.enabled);
    section_call(
        app,
        move |c| api::set_music_root_enabled(c, &id, enabled),
        |app, r| match r {
            Ok(_) => {
                reload_roots(app, |_| {});
                reload_errors(app);
            }
            Err(e) => on_error(app, &super::error_message(&e, "Failed to update root.")),
        },
    );
}

/// After the remove dialog did its work.
pub fn removed(app: &mut App) {
    st(app).remove.open = false;
    reload_roots(app, |_| {});
    reload_usage(app);
    reload_errors(app);
}

pub fn view(app: &App, t: &Theme, width: f32) -> El {
    let s = &app.pages.admin.library;
    let scan_error = if app.pages.admin.section == Section::Library { s.scan_error.as_deref() } else { None };
    let error = s.action_error.as_deref().or(scan_error).or(s.roots.error.as_deref());
    let mut c = col().gap(20.0);
    if let Some(e) = error {
        c = c.child(parts::banner(t, e));
    }
    if app.pages.admin.section == Section::Tidal {
        return c.child(tidal::view(app, t, width));
    }
    if app.pages.admin.section == Section::Imports {
        for kind in pins::PinKind::ALL {
            c = c.child(pins::view(app, t, kind, width));
        }
        return c;
    }
    c = c.child(folders(app, t, width));
    if let Some(scan) = s.rescan.as_ref().filter(|r| !r.running && (r.processed.unwrap_or(0) > 0 || r.pruned.unwrap_or(0) > 0)) {
        c = c.child(last_scan(app, t, scan, width));
    }
    if let Some(card) = super::analysis::view(app, t, width) {
        c = c.child(card);
    }
    c
}

fn add_form(app: &App, t: &Theme, width: f32) -> El {
    let s = &app.pages.admin.library;
    let path = parts::text_field(t, "admin-root-path", "Server path", &s.path, "Absolute path, e.g. /mnt/external/flac", path_edit, add);
    let label = parts::text_field(t, "admin-root-label", "Label", &s.label, "Optional", label_edit, add);
    let can = !s.adding && add_input(s).is_some();
    let mut btn = Btn::new("admin-root-add", if s.adding { "Adding…" } else { "Add folder" })
        .primary().disabled(!can).build(t);
    if can { btn = btn.on_press(add); }
    let fields = if width < 640.0 {
        col().gap(12.0).child(path).child(label).child(btn)
    } else {
        row().gap(12.0).items_end().child(path.grow(1.0).min_w(0.0)).child(label.w(200.0)).child(btn)
    };
    parts::surface(t, 16.0).child(fields)
}

fn folders(app: &App, t: &Theme, width: f32) -> El {
    let s = &app.pages.admin.library;
    let progress = if s.watch.is_some() { roots::rescan_progress(s.rescan.as_ref()).map(|p| p.count) } else { None };
    let label = match &progress {
        Some(count) => format!("Scanning {count}"),
        None => "Rescan all folders".into(),
    };
    let mut rescan = Btn::new("admin-rescan", label).icon(&i::REFRESH_CW).icon_size(16.0).disabled(s.starting || progress.is_some()).build(t);
    if !s.starting && progress.is_none() {
        rescan = rescan.on_press(start_rescan);
    }
    let mut toggle_form = if s.show_form {
        Btn::new("admin-root-form", "Cancel")
    } else {
        Btn::new("admin-root-form", "Add folder").primary().icon(&i::FOLDER_PLUS).icon_size(16.0)
    }.disabled(s.adding).build(t).expanded(s.show_form);
    if !s.adding {
        toggle_form = toggle_form.on_press(|app: &mut App| {
            let s = st(app);
            if s.show_form {
                s.path = TextEdit::new("");
                s.label = TextEdit::new("");
            }
            s.show_form = !s.show_form;
        });
    }
    let head = row().gap(12.0).flex_wrap().items_center().justify_between()
        .child(parts::title(t, "Music folders"))
        .child(row().gap(8.0).flex_wrap().child(rescan).child(toggle_form));
    let (intro, spans) = parts::with_code(
        "Enabled folders are included in library scans. Uploads go to the primary folder set by MUSIC_PATH.",
        &["MUSIC_PATH"],
    );
    let mut sec = col().child(head).child(parts::intro(t, &intro, spans, width).mt(6.0).mb(14.0));
    if s.show_form { sec = sec.child(add_form(app, t, width).mb(14.0)); }

    let usage_by_path = |p: &str| s.usage.data.as_ref().and_then(|u| u.roots.iter().find(|r| r.path == p));
    let mut rows = Vec::new();
    for r in s.roots.data.iter().flatten() {
        let u = usage_by_path(&r.path);
        let measuring = u.is_none() && s.usage.error.is_none() && r.exists;
        let name_cell = Cell::lines(vec![
            Line::new(roots::music_root_name(r), table::title_style(), t.c.foreground),
            Line::new(r.path.clone(), table::sub_mono(), t.c.muted_foreground).break_all(),
        ]);
        let mut statuses = Vec::new();
        if r.exists && (r.primary || r.enabled) {
            let style = font(13.0, 400.0);
            let w = 13.0 + table::advance("Enabled", style);
            let enabled = row().items_center().gap(6.0)
                .child(el().size(7.0, 7.0).radius(3.5).fill(t.c.success))
                .child(text("Enabled").font(style).color(t.c.foreground));
            statuses.push((enabled, w, w));
        }
        if !r.primary && !r.enabled {
            let (badge, w) = table::badge(t, "Paused", false);
            statuses.push((badge, w, w));
        }
        if !r.exists {
            let style = font(12.0, 400.0);
            let w = 16.0 + table::advance("Missing", style);
            let warn = row().gap(4.0).items_center()
                .tip(&format!("admin-root-missing-{}", roots::music_root_key(r)), "This directory does not exist on the server")
                .child(crate::ui::ico(&i::TRIANGLE_ALERT, 12.0, t.c.warning))
                .child(text("Missing").font(style).color(t.c.warning));
            statuses.push((warn, w, w));
        }
        let status = Cell::stack(vec![Part::Row(statuses, 8.0)], 0.0);
        let num = |v: Option<String>| -> Cell {
            if measuring {
                Cell::el(parts::skeleton(t, 48.0, 14.0), 48.0, 48.0)
            } else {
                Cell::text(Line::new(v.unwrap_or_else(|| "—".into()), tnum(font(14.0, 400.0)), t.c.foreground))
            }
        };
        let files = num(u.filter(|_| r.exists).map(|u| group_thousands(u.files)));
        let size = num(u.filter(|_| r.exists).map(|u| fmt_bytes(u.bytes as f64)));
        let acts = if roots::can_manage_music_root(r) {
            let (a, b) = (r.clone(), r.clone());
            let verb = if r.enabled { "Pause" } else { "Resume" };
            let remove = Action::new(format!("admin-root-remove-{}", r.id), &i::TRASH_2, format!("Remove {}", r.path), "Remove folder")
                .danger().build(t, move |app| remove_folder::open(app, b.clone()));
            table::named_action(t, Btn::new(format!("admin-root-toggle-{}", r.id), verb).small(),
                format!("{verb} {}", r.path), move |app| toggle(app, &a), Some(remove))
        } else {
            Cell::empty()
        };
        rows.push(table::Row { key: format!("admin-root-{}", roots::music_root_key(r)), cells: vec![name_cell, status, files, size, acts] });
    }
    let empty = match &s.roots.data {
        None => Some(Empty { label: "Loading…".into(), mono: true }),
        Some(v) if v.is_empty() => Some(Empty { label: "No folders yet. Choose Add folder to include one in your library.".into(), mono: false }),
        _ => None,
    };
    let cols = [Col::auto("Folder"), Col::auto("Status"), Col::num("Files"), Col::num("Size"), Col::acts()];
    sec = sec.child(table::table(t, "admin-roots", &cols, rows, empty, width, table::Kind::Standard));
    if let Some(e) = &s.usage.error {
        sec = sec.child(parts::retry_note(t, "admin-usage-retry", e, reload_usage).mt(8.0));
    }
    if let Some(e) = &s.ingest.error {
        sec = sec.child(
            parts::retry_note(t, "admin-ingest-retry", &format!("Couldn't check for files that failed to import: {e}"), reload_errors).mt(8.0),
        );
    }
    if let Some(data) = s.ingest.data.as_ref().filter(|d| d.total > 0) {
        sec = sec.child(ingest_errors(t, data, s.show_errors, width).mt(12.0));
    }
    sec
}

fn toggle_errors(app: &mut App) {
    let s = st(app);
    s.show_errors = !s.show_errors;
}

/// `IngestErrorsList`: the files that failed to import, behind a toggle.
fn ingest_errors(t: &Theme, data: &IngestErrors, open: bool, width: f32) -> El {
    let count =
        if data.total > data.errors.len() as u64 { format!("{} of {}", data.errors.len(), data.total) } else { data.total.to_string() };
    let mut c = col().key("ingest-errors").gap(8.0).child(parts::disclosure(
        t,
        "admin-ingest-toggle",
        "Files that failed to import",
        Some(&count),
        open,
        toggle_errors,
    ));
    if open {
        let rows = data
            .errors
            .iter()
            .map(|e| {
                let cut = e.file_path.rfind(['/', '\\']);
                let (dir, name) = match cut {
                    Some(i) => (&e.file_path[..i], &e.file_path[i + 1..]),
                    None => ("", e.file_path.as_str()),
                };
                let mut file = vec![Line::new(name, table::title_style(), t.c.foreground).break_all()];
                if !dir.is_empty() {
                    file.push(Line::new(dir, table::sub_mono(), t.c.muted_foreground).break_all());
                }
                let mut err = vec![Line::new(e.error.clone(), font(12.0, 400.0), t.c.destructive)];
                if e.attempts > 1 {
                    err.push(Line::new(format!("Failed {} times", e.attempts), table::sub_style(), t.c.muted_foreground));
                }
                let tried = format::short(Some(&e.created_at));
                table::Row {
                    key: format!("admin-ingest-{}", e.id),
                    cells: vec![
                        Cell::lines(file),
                        Cell::lines(err),
                        Cell::text(Line::new(tried, tnum(font(14.0, 400.0)), t.c.muted_foreground).nowrap()),
                    ],
                }
            })
            .collect();
        let cols = [Col::auto("File"), Col::auto("Error"), Col::auto("Last tried")];
        c = c.child(table::table(t, "admin-ingest", &cols, rows, None, width, table::Kind::Standard));
    }
    c
}

/// "Errored N": show the failed files and bring them into view.
fn open_errors(app: &mut App, tx: &mut rune::Tx) {
    st(app).show_errors = true;
    tx.scroll_into_view("ingest-errors");
}

/// "Last scan": what the last finished scan did.
fn last_scan(app: &App, t: &Theme, r: &RescanStatus, width: f32) -> El {
    let s = &app.pages.admin.library;
    let errored = r.errored.unwrap_or(0);
    let can_open = errored > 0 && s.ingest.data.as_ref().is_some_and(|d| d.total > 0);
    let stat = |label: &str, value: u64, link: bool| {
        let vstyle = tnum(font(18.0, 600.0));
        let formatted = group_thousands(value);
        let value_el = if link {
            let ink = crate::theme::color_mix(t.c.destructive, 0.85, t.c.foreground);
            parts::stat_link("admin-errored-link", &formatted, vstyle, ink, Some("Show the files that failed"), open_errors)
                .label(format!("{formatted} {}. Show the files that failed", label.to_lowercase()))
        } else {
            text(formatted).font(vstyle).color(t.c.foreground)
        };
        let lstyle = font(13.0, 400.0);
        col().gap(2.0).items_start()
            .child(parts::line_box(text(label).font(lstyle).color(t.c.muted_foreground), lstyle))
            .child(parts::line_box(value_el, vstyle))
    };
    let items = vec![
        stat("Processed", r.processed.unwrap_or(0), false),
        stat("Added", r.inserted.unwrap_or(0), false),
        stat("Duplicates", r.dedup.unwrap_or(0), false),
        stat("Failed", errored, can_open),
        stat("Removed", r.pruned.unwrap_or(0), false),
    ];
    parts::surface(t, 16.0)
        .gap(12.0)
        .child(parts::title(t, "Last scan"))
        .child(parts::auto_fit(items, width - 34.0, 96.0, 12.0, false))
}

/// Scene: the failed files shown.
pub fn scene_errors_open(app: &mut App) {
    st(app).show_errors = true;
}

/// Scene: the remove dialog for the second root.
pub fn scene_remove_folder(app: &mut App) {
    if let Some(r) = app.pages.admin.library.roots.data.as_ref().and_then(|r| r.get(1)).cloned() {
        remove_folder::open(app, r);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res as Reply};

    #[test]
    fn a_scan_started_before_switching_tabs_remeasures_once_on_return() {
        let server = MockServer::with_handler(|req| match req.path.as_str() {
            "/api/admin/library/rescan" if req.method == "POST" => Reply::new(204),
            "/api/admin/library/rescan" => Reply::json(r#"{"running":false,"pruned":2}"#),
            "/api/admin/library/roots" => Reply::json("[]"),
            _ => Reply::json("{}"),
        });
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/admin");
        start_rescan(&mut app);
        // Neither the initial status nor the start reply has landed.
        app.navigate_to("/admin?section=tidal");
        app.settle_sync();
        let refreshes = || server.requests().iter().filter(|r| r.path.ends_with("/usage?refresh=1")).count();
        assert_eq!(refreshes(), 0);
        assert_eq!(st(&mut app).refresh_usage, UsageRefresh::Pending);
        assert_eq!(st(&mut app).rescan.as_ref().unwrap().pruned, Some(2));
        app.back();
        app.settle_sync();
        assert_eq!(refreshes(), 1);
        app.navigate_to("/admin?section=users");
        app.back();
        app.settle_sync();
        assert_eq!(refreshes(), 1);
    }

    #[test]
    fn remount_during_a_forced_walk_keeps_the_fresh_usage_reply() {
        let server = MockServer::with_handler(|req| match req.path.as_str() {
            "/api/admin/library/roots/usage?refresh=1" => Reply::json(r#"{"measured_at":"fresh"}"#),
            "/api/admin/library/roots/usage" => Reply::json(r#"{"measured_at":"cached"}"#),
            "/api/admin/library/roots" => Reply::json("[]"),
            _ => Reply::json("{}"),
        });
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/admin");
        app.settle_sync();
        st(&mut app).refresh_usage = UsageRefresh::Pending;
        reload_usage(&mut app);
        st(&mut app).scan_error = Some("old error".into());
        app.navigate_to("/admin?section=tidal");
        app.back();
        app.settle_sync();
        let s = st(&mut app);
        assert_eq!(s.usage.data.as_ref().unwrap().measured_at, "fresh");
        assert_eq!(s.refresh_usage, UsageRefresh::Idle);
        assert!(s.scan_error.is_none());
        assert_eq!(server.requests().iter().filter(|r| r.path.contains("/usage")).count(), 2);
    }
}
