//! `TidalAutoDownloadCard.tsx`: where playlist TIDAL auto-downloads land,
//! the queue's counts and the recent downloads.

use rune::{El, Span, TextEdit, col, row, text};

use super::table::{self, Cell, Col, Line, Part};
use super::{Section, format, parts, section_call, still_mounted};
use crate::api::tidal::{self as api, TidalAutoDownloadStatus, TidalDownload, TidalDownloadStatus};
use crate::app::App;
use crate::core::tidal::status::tidal_auto_download_problems;
use crate::resource::{Res, load};
use crate::theme::Theme;
use crate::ui::forms::{SelectVariant, select};
use crate::ui::{Btn, font, icons as i, mono, tnum};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Busy {
    Save,
    Retry,
}

pub struct State {
    pub status: Res<TidalAutoDownloadStatus>,
    /// Unsaved edits over the server's values (a background refresh can't
    /// discard what was typed): the picked folder, and the subfolder field
    /// with the value it was last filled from.
    pub root_edit: Option<String>,
    pub subdir: TextEdit,
    subdir_from: String,
    pub busy: Option<Busy>,
    pub action_error: Option<String>,
    pub downloads_open: bool,
}

impl Default for State {
    fn default() -> Self {
        State {
            status: Res::default(),
            root_edit: None,
            subdir: TextEdit::new(""),
            subdir_from: String::new(),
            busy: None,
            action_error: None,
            downloads_open: false,
        }
    }
}

fn st(app: &mut App) -> &mut State {
    &mut app.pages.admin.auto
}
fn status_res(app: &mut App) -> Option<&mut Res<TidalAutoDownloadStatus>> {
    Some(&mut app.pages.admin.auto.status)
}
fn subdir_edit(app: &mut App) -> &mut TextEdit {
    &mut app.pages.admin.auto.subdir
}

impl State {
    fn subdir_edited(&self) -> bool {
        self.subdir.text != self.subdir_from
    }
    /// The subfolder field follows the server's value until it's edited.
    fn sync_subdir(&mut self) {
        if self.subdir_edited() {
            return;
        }
        let server = self.status.data.as_ref().map(|s| s.subdir.clone()).unwrap_or_default();
        if self.subdir.text != server {
            self.subdir.replace_text(&server);
        }
        self.subdir_from = server;
    }
    fn root_id(&self) -> String {
        self.root_edit.clone().or_else(|| self.status.data.as_ref().and_then(|s| s.root_id.clone())).unwrap_or_default()
    }
}

pub fn mount(app: &mut App) {
    let s = st(app);
    s.root_edit = None;
    s.subdir = TextEdit::new("");
    s.subdir_from = String::new();
    s.busy = None;
    s.action_error = None;
    s.downloads_open = false;
    s.sync_subdir();
    reload(app, |_| {});
}

fn reload(app: &mut App, then: impl FnOnce(&mut App) + Send + 'static) {
    let mount = app.pages.admin.mount_id;
    load(app, status_res, api::tidal_auto_download, "Failed to load TIDAL auto-download status.", move |app| {
        // Even a superseded read runs its completion callback. It must not
        // clear the busy state or edit the draft of a later tab visit.
        if still_mounted(app, Section::Tidal, mount) {
            st(app).sync_subdir();
            then(app);
        }
    });
}

fn refresh(app: &mut App) {
    st(app).action_error = None;
    reload(app, |_| {});
}

fn set_root(app: &mut App, value: &str) {
    st(app).root_edit = Some(value.to_string());
}

fn dirty(s: &State) -> bool {
    s.status.data.as_ref().is_some_and(|status| {
        s.root_id() != status.root_id.clone().unwrap_or_default() || s.subdir.text.trim() != status.subdir
    })
}

fn save(app: &mut App) {
    let s = st(app);
    if s.busy.is_some() || !dirty(s) {
        return;
    }
    s.busy = Some(Busy::Save);
    s.action_error = None;
    let root = s.root_id();
    let subdir = s.subdir.text.trim().to_string();
    section_call(
        app,
        move |c| api::save_tidal_auto_download_settings(c, (!root.is_empty()).then_some(root.as_str()), &subdir),
        |app, r| match r {
            Ok(saved) => {
                // What the server stored becomes the status; the edits give way to it.
                let s = st(app);
                s.status.set(saved);
                s.root_edit = None;
                s.subdir_from = s.subdir.text.clone();
                s.sync_subdir();
                reload(app, |app| st(app).busy = None);
            }
            Err(e) => {
                let s = st(app);
                s.action_error = Some(super::error_message(&e, "Could not save the download folder."));
                s.busy = None;
            }
        },
    );
}

fn retry(app: &mut App) {
    let s = st(app);
    if s.busy.is_some() {
        return;
    }
    s.busy = Some(Busy::Retry);
    s.action_error = None;
    section_call(app, api::retry_tidal_auto_downloads, |app, r| match r {
        Ok(_) => reload(app, |app| st(app).busy = None),
        Err(e) => {
            let s = st(app);
            s.action_error = Some(super::error_message(&e, "Could not retry failed downloads."));
            s.busy = None;
        }
    });
}

fn toggle_downloads(app: &mut App) {
    let s = st(app);
    s.downloads_open = !s.downloads_open;
}

pub fn view(app: &App, t: &Theme, width: f32) -> El {
    let s = &app.pages.admin.auto;
    let status = s.status.data.as_ref();
    let inner = width - 34.0;
    let mut card = parts::surface(t, 16.0).gap(14.0);

    let refresh_spec = Btn::new("admin-auto-refresh", "Refresh").small().icon(&i::REFRESH_CW).disabled(s.status.loading);
    let refresh_w = refresh_spec.width();
    let mut refresh_btn = refresh_spec.build(t);
    if !s.status.loading {
        refresh_btn = refresh_btn.on_press(refresh);
    }
    card = card.child(
        row()
            .gap(12.0)
            .items_center()
            .justify_between()
            .child(
                col().shrink().min_w(0.0).child(parts::title(t, "Playlist auto-download")).child({
                    let s = "Turn it on from a playlist's page. Its TIDAL tracks are saved here and the playlist switches to the library copies.";
                    let style = font(14.0, 400.0);
                    let w = table::advance(s, style).ceil().min(inner - refresh_w - 12.0);
                    parts::para(s, Vec::new(), style, t.c.muted_foreground, w)
                }),
            )
            .child(refresh_btn),
    );

    if let Some(e) = s.action_error.as_deref().or(s.status.error.as_deref()) {
        card = card.child(parts::banner(t, e));
    }
    for problem in tidal_auto_download_problems(status) {
        card = card.child(parts::banner(t, &problem));
    }

    let summary = status.map(|s| &s.summary);
    let stats = [
        ("Playlists", summary.map(|x| x.playlists)),
        ("Queued", summary.map(|x| x.queued)),
        ("Failed", summary.map(|x| x.failed)),
        ("Saved", summary.map(|x| x.saved)),
    ];
    let (_, stat_w) = parts::fit_columns(inner, 110.0, 10.0, stats.len());
    let mut grid = row().flex_wrap().gap(10.0);
    for (label, value) in stats {
        grid = grid.child(
            col()
                .w(stat_w)
                .child(parts::line_box(text(label).font(font(12.0, 400.0)).color(t.c.muted_foreground), font(12.0, 400.0)))
                .child(parts::line_box(
                    text(value.map_or("-".into(), |v| v.to_string())).font(tnum(font(18.0, 400.0))).color(t.c.card_foreground),
                    font(18.0, 400.0),
                )),
        );
    }
    card = card.child(grid);

    // The form: folder, subfolder, then the buttons, in auto-fit columns.
    let roots = app.pages.admin.library.roots.data.as_deref().unwrap_or(&[]);
    // Picked by id; files under a disabled root can't be streamed.
    let options = parts::root_options(roots, |r| r.id.clone(), true);
    let folder = select(
        app,
        t,
        "admin-auto-root",
        &options,
        &s.root_id(),
        SelectVariant::Outlined,
        "Select music folder",
        options.is_empty(),
        set_root,
    );
    let subdir = parts::text_field(t, "admin-auto-subdir", "Subfolder", &s.subdir, "TIDAL", subdir_edit, save);
    let failed = summary.is_some_and(|x| x.failed > 0);
    let mut retry_btn = Btn::new("admin-auto-retry", if s.busy == Some(Busy::Retry) { "Retrying..." } else { "Retry failed" })
        .small()
        .icon(&i::ROTATE_CCW)
        .disabled(s.busy.is_some() || !failed)
        .build(t);
    if s.busy.is_none() && failed {
        retry_btn = retry_btn.on_press(retry);
    }
    let can_save = s.busy.is_none() && dirty(s);
    let mut save_btn =
        Btn::new("admin-auto-save", if s.busy == Some(Busy::Save) { "Saving..." } else { "Save" }).small().primary().disabled(!can_save).build(t);
    if can_save {
        save_btn = save_btn.on_press(save);
    }
    let items = [
        parts::field(t, "Music folder", folder),
        subdir,
        row().gap(8.0).justify_end().child(retry_btn).child(save_btn),
    ];
    card = card.child(parts::auto_fit(items.into(), inner, 220.0, 12.0, true));

    if let Some(dest) = status.and_then(|s| s.destination.as_deref()).filter(|d| !d.is_empty()) {
        let s1 = "Saves to ";
        let full = format!("{s1}{dest}/Artist/Album");
        let spans = vec![Span { mono: true, ..Span::new(s1.len(), s1.len() + dest.len()) }];
        card = card.child(parts::para(&full, spans, font(12.0, 400.0), t.c.muted_foreground, inner).mt(-6.0));
    }

    let recent = status.map_or(&[][..], |s| &s.recent[..]);
    if status.is_some() && recent.is_empty() {
        card = card.child(parts::line_box(text("Nothing downloaded yet.").font(font(14.0, 400.0)).color(t.c.muted_foreground), font(14.0, 400.0)));
    }
    if !recent.is_empty() {
        let count = recent.len().to_string();
        let mut d = col().gap(8.0).child(parts::disclosure(
            t,
            "admin-auto-downloads-toggle",
            "Recent downloads",
            Some(&count),
            s.downloads_open,
            toggle_downloads,
        ));
        if s.downloads_open {
            d = d.child(downloads(t, recent, width));
        }
        card = card.child(d);
    }
    card
}

fn downloads(t: &Theme, recent: &[TidalDownload], pane_width: f32) -> El {
    let rows = recent
        .iter()
        .map(|r| {
            let label = if r.status == TidalDownloadStatus::Existing { "in library" } else { r.status.as_str() };
            let mut status = vec![table::inline_badge(t, label, r.status != TidalDownloadStatus::Failed)];
            if let Some(e) = r.error.as_deref().filter(|e| !e.is_empty()) {
                let mut msg = e.to_string();
                if let Some(next) = r.next_attempt_at.as_deref() {
                    msg.push_str(&format!(" · retry {}", format::short(Some(next))));
                }
                status.push(Part::Line(Line::new(msg, font(12.0, 400.0), t.c.destructive)));
            }
            let title = r.title.clone().filter(|x| !x.is_empty()).unwrap_or_else(|| format!("TIDAL {}", r.tidal_id));
            let mut track = vec![Line::new(title, font(14.0, 400.0), t.c.muted_foreground)];
            if let Some(a) = r.artist.as_deref().filter(|a| !a.is_empty()) {
                track.push(Line::new(a, font(12.0, 400.0), t.c.muted_foreground));
            }
            let file = r.file_path.clone().filter(|f| !f.is_empty()).unwrap_or_else(|| "-".into());
            table::Row {
                key: format!("admin-auto-dl-{}", r.tidal_id),
                cells: vec![
                    Cell::stack(status, 4.0),
                    Cell::lines(track),
                    Cell::text(Line::new(file, mono(14.0, 400.0), t.c.muted_foreground).break_all()),
                    Cell::text(Line::new(format::short(Some(&r.updated_at)), tnum(font(14.0, 400.0)), t.c.muted_foreground)),
                ],
            }
        })
        .collect();
    let cols = [Col::auto("Status"), Col::auto("Track"), Col::auto("File"), Col::auto("Updated")];
    table::table(t, "admin-auto-dl", &cols, rows, None, pane_width - 34.0, table::Kind::Inset { pane_width })
}

/// Scene: the recent downloads shown.
pub fn scene_downloads_open(app: &mut App) {
    st(app).downloads_open = true;
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res as Reply};

    #[test]
    fn late_save_and_retry_replies_leave_the_new_tidal_tab_alone() {
        let server = MockServer::with_handler(|req| match req.path.as_str() {
            "/api/admin/tidal/auto-download" if req.method == "PUT" => Reply::json(r#"{"subdir":"saved"}"#),
            "/api/admin/tidal/auto-download" => Reply::json(r#"{"subdir":"initial"}"#),
            "/api/admin/tidal/auto-download/retry" => Reply::new(500),
            "/api/admin/library/roots" => Reply::json("[]"),
            _ => Reply::json("{}"),
        });
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/admin?section=tidal");
        app.settle_sync();
        st(&mut app).subdir.replace_text("saved");
        save(&mut app);
        assert_eq!(st(&mut app).busy, Some(Busy::Save));
        app.navigate_to("/admin");
        app.back();
        st(&mut app).subdir.replace_text("new draft");
        app.settle_sync();
        assert_eq!(st(&mut app).subdir.text, "new draft");
        assert_eq!(st(&mut app).busy, None);

        retry(&mut app);
        assert_eq!(st(&mut app).busy, Some(Busy::Retry));
        app.navigate_to("/admin");
        app.back();
        app.settle_sync();
        assert!(st(&mut app).action_error.is_none());
        assert_eq!(st(&mut app).busy, None);
    }
}
