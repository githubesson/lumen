//! `PlaylistSettingsPanel.tsx`: cover, details and deletion for the owner,
//! TIDAL auto-download for admins (`detail.css` `.playlist-settings`). The
//! text details save together; the cover and the switch apply at once.

use rune::{El, col, row};

use crate::api::{Playlist, Visibility};
use crate::app::App;
use crate::core::playlist_tracks::tidal_quality_summary;
use crate::theme::Theme;
use crate::ui::forms::{Desc, SelectOption, setting_row, setting_select};
use crate::ui::kit::{error_banner, switch};
use crate::ui::{Btn, icons as i, input_with};

use super::collaborators::surface;
use super::detail::{self, Detail, detail_mut};
use super::logic::{Details, Permissions, details_form, details_payload, is_valid_name, pluralize, same_details};
use super::Fields;

/// The details form: edited or not, and its save.
#[derive(Default)]
pub struct State {
    /// The visibility shown (the name and description are in `Fields`).
    pub visibility: Visibility,
    /// Edited since the last save: the fields stop following the playlist.
    pub edited: bool,
    pub busy: bool,
    pub error: Option<String>,
    check: CheckRequest,
}

/// The POST's state. Progress comes from the playlist tracks snapshot.
#[derive(Default)]
enum CheckRequest {
    #[default]
    Idle,
    Starting,
    Empty,
    Failed(String),
}

impl State {
    pub(super) fn starting_check(&self) -> bool {
        matches!(self.check, CheckRequest::Starting)
    }

    pub(super) fn reset_check(&mut self) {
        self.check = CheckRequest::Idle;
    }

    pub fn new(p: Option<&Playlist>) -> State {
        State { visibility: p.map(|p| p.visibility).unwrap_or_default(), ..State::default() }
    }
}

/// The form's values (`draft ?? saved`).
fn values(s: &State, f: &Fields) -> Details {
    Details { name: f.name.text.clone(), description: f.description.text.clone(), visibility: s.visibility }
}

/// Unedited, the form shows the saved details, so a reload shows through.
pub fn sync(d: &mut Detail, f: &mut Fields) {
    if !d.settings.edited
        && let Some(p) = &d.loaded
    {
        let saved = details_form(p);
        set_fields(&mut d.settings, f, saved);
    }
}

/// [`sync`] for a new visit, from what it was seeded with.
pub fn sync_fields(d: &Detail, f: &mut Fields) {
    if let Some(p) = &d.loaded {
        let saved = details_form(p);
        f.name.replace_text(saved.name);
        f.description.replace_text(saved.description);
    }
}

fn set_fields(s: &mut State, f: &mut Fields, v: Details) {
    if f.name.text != v.name {
        f.name.replace_text(v.name);
    }
    if f.description.text != v.description {
        f.description.replace_text(v.description);
    }
    s.visibility = v.visibility;
}

fn saved(app: &App) -> Option<Details> {
    let d = detail::detail(app)?;
    detail::playlist(app, d).map(details_form)
}

fn edited(app: &mut App) {
    if let Some(d) = detail_mut(app) {
        d.settings.edited = true;
    }
}

fn discard(app: &mut App) {
    let Some(v) = saved(app) else { return };
    let fields = &mut app.pages.playlists.fields;
    if let Some(d) = app.pages.playlists.detail.as_mut() {
        d.settings.edited = false;
        d.settings.error = None;
        set_fields(&mut d.settings, fields, v);
    }
}

fn save(app: &mut App) {
    let Some(d) = detail::detail(app) else { return };
    let v = values(&d.settings, &app.pages.playlists.fields);
    if !is_valid_name(&v.name) {
        detail_mut(app).unwrap().settings.error = Some("Give the playlist a name.".into());
        return;
    }
    let submitted = details_payload(&v.name, &v.description, v.visibility);
    let s = &mut detail_mut(app).unwrap().settings;
    s.busy = true;
    s.error = None;
    let sent = submitted.clone();
    detail::save_details(app, submitted, move |app, result| {
        let fields = &mut app.pages.playlists.fields;
        let Some(d) = app.pages.playlists.detail.as_mut() else { return };
        d.settings.busy = false;
        match result {
            // Typing can carry on while the save is out; keep anything newer.
            Ok(()) => {
                let now = values(&d.settings, fields);
                if same_details(&now, &sent) {
                    d.settings.edited = false;
                    if let Some(p) = &d.loaded {
                        let v = details_form(p);
                        set_fields(&mut d.settings, fields, v);
                    }
                }
            }
            Err(message) => d.settings.error = Some(message),
        }
    });
}

fn set_visibility(app: &mut App, value: &str) {
    if let Some(d) = detail_mut(app) {
        d.settings.visibility = if value == "collaborative" { Visibility::Collaborative } else { Visibility::Private };
        d.settings.edited = true;
    }
}

/// The visibility's `<Select variant="minimal">`.
fn visibility_select(app: &App, t: &Theme, value: Visibility) -> El {
    let options = vec![SelectOption::new("private", "Private"), SelectOption::new("collaborative", "Collaborative")];
    let value = if value == Visibility::Collaborative { "collaborative" } else { "private" };
    setting_select(app, t, "playlist-visibility", options, value, false, set_visibility).label("Visibility")
}

fn checking(d: &Detail) -> bool {
    d.settings.starting_check() || d.quality_check().is_some_and(|q| q.pending > 0)
}

fn check_quality(app: &mut App) {
    let Some(d) = detail::detail(app) else { return };
    let Some(p) = detail::playlist(app, d) else { return };
    if d.saving_auto || checking(d) || p.tidal_auto_download != Some(true)
        || !super::logic::permissions(Some(p), app.me()).can_toggle_tidal_auto_download
    {
        return;
    }
    let Some(client) = app.client.clone() else { return };
    let (id, mount) = (d.id.clone(), d.mount);
    detail_mut(app).unwrap().settings.check = CheckRequest::Starting;
    app.net.run(
        move || crate::api::playlists::check_playlist_tidal_quality(&client, &id),
        move |app, result| {
            if !detail::on_screen(app, mount) {
                return;
            }
            let d = detail_mut(app).unwrap();
            match result {
                Ok(check) => {
                    d.settings.check = if check.total == 0 { CheckRequest::Empty } else { CheckRequest::Idle };
                    d.etag = None;
                    d.download.get_or_insert_default().quality = Some(check);
                    // Poll even if the immediate reload fails. Failed first
                    // downloads can also be due now, even on an empty check.
                    detail::arm_poll(app);
                    detail::load(app, None);
                }
                Err(e) => {
                    d.settings.check = CheckRequest::Failed(if e.status == 404 {
                        "Quality checks are unavailable. Update the server and try again.".into()
                    } else {
                        crate::api::error_message(&e, "Couldn’t start the quality check. Try again.")
                    });
                }
            }
        },
    );
}

fn quality_row(t: &Theme, d: &Detail) -> El {
    let busy = checking(d);
    let disabled = busy || d.saving_auto;
    let button = Btn::new("playlist-quality", if busy { "Checking…" } else { "Check for upgrades" })
        .small()
        .disabled(disabled)
        .build(t);
    let mut desc = "Retry failed downloads and upgrade saved tracks when the server can get better audio.".to_string();
    let mut error = None;
    match &d.settings.check {
        CheckRequest::Starting => desc.push_str("\nStarting check…"),
        CheckRequest::Failed(message) => error = Some(message.as_str()),
        request => {
            let check = d.quality_check().or_else(|| matches!(request, CheckRequest::Empty).then(Default::default));
            if let Some(check) = check {
                desc.push('\n');
                desc.push_str(&tidal_quality_summary(check));
            }
        }
    }
    setting_row(
        t,
        "TIDAL audio quality",
        Some(Desc::Text(desc)),
        Some(if disabled { button } else { button.on_press(check_quality) }),
        None,
        error,
        true,
    )
}

/// `.surface.playlist-settings-card`.
fn card(t: &Theme, rows: El) -> El {
    surface(t, col().w_full().px(16.0).child(rows))
}

pub fn view(app: &App, t: &Theme, d: &Detail, p: &Playlist, perms: &Permissions, auto: bool, queued: u32) -> El {
    let s = &d.settings;
    let f = &app.pages.playlists.fields;
    let mut panel = col().key("playlist-settings").w_full().max_w(720.0);
    let mut first = true;
    let mut add = |panel: El, title: &str, body: El| {
        let sec = crate::ui::blocks::section(t, &format!("playlist-section-{title}"), None, title, None, body);
        let sec = if first { sec } else { sec.mt(28.0) };
        first = false;
        panel.child(sec)
    };
    if perms.can_edit_details {
        let v = values(s, f);
        let dirty = s.edited && saved(app).is_some_and(|saved| !same_details(&v, &saved));
        let custom = p.custom_cover.as_deref().is_some_and(|c| !c.is_empty());
        let mut buttons = row().gap(8.0);
        if custom {
            let remove = Btn::new("playlist-cover-remove", "Remove").small().ghost().disabled(d.saving_cover).build(t);
            buttons = buttons.child(if d.saving_cover { remove } else { remove.on_press(detail::remove_cover) });
        }
        let choose = Btn::new("playlist-cover-choose", if d.saving_cover { "Uploading…" } else { "Choose image" })
            .small()
            .icon(&i::IMAGE_UP)
            .disabled(d.saving_cover)
            .build(t);
        buttons = buttons.child(if d.saving_cover { choose } else { choose.on_press_tx(detail::pick_cover) });
        let name = input_with(t, "playlist-name", &f.name, "", |e| {
            e.label("Name")
                .on_edit(|a: &mut App| &mut a.pages.playlists.fields.name)
                .on_input_change(|a: &mut App, _| edited(a))
                .on_submit(|a: &mut App, _| save(a))
        });
        let description = input_with(t, "playlist-description", &f.description, "Optional", |e| {
            e.label("Description")
                .on_edit(|a: &mut App| &mut a.pages.playlists.fields.description)
                .on_input_change(|a: &mut App, _| edited(a))
                .on_submit(|a: &mut App, _| save(a))
        });
        let mut form = col()
            .w_full()
            .child(setting_row(
                t,
                "Cover",
                Some(Desc::Text(if custom { "Your image. JPEG, PNG or WebP." } else { "The first track's art, until you choose an image." }.into())),
                Some(buttons),
                None,
                None,
                false,
            ))
            .child(setting_row(t, "Name", None, None, Some(name), None, false))
            .child(setting_row(t, "Description", None, None, Some(description), None, false))
            .child(setting_row(
                t,
                "Visibility",
                Some(Desc::Text(
                    if v.visibility == Visibility::Collaborative {
                        "People you invite can see it, and editors can add tracks."
                    } else {
                        "Only you can see it."
                    }
                    .into(),
                )),
                Some(visibility_select(app, t, v.visibility)),
                None,
                None,
                false,
            ));
        if let Some(e) = &s.error {
            form = form.child(error_banner(t, e).mt(12.0));
        }
        let mut actions = row().w_full().justify_end().gap(8.0).pt(12.0).pb(16.0);
        if dirty {
            let discard_btn = Btn::new("playlist-details-discard", "Discard").ghost().disabled(s.busy).build(t);
            actions = actions.child(if s.busy { discard_btn } else { discard_btn.on_press(discard) });
        }
        let save_btn = Btn::new("playlist-details-save", "Save").primary().disabled(!dirty || s.busy).build(t);
        actions = actions.child(if !dirty || s.busy { save_btn } else { save_btn.on_press(save) });
        panel = add(panel, "Details", card(t, form.child(actions)));
    }
    if perms.can_toggle_tidal_auto_download {
        let mut desc = "Downloads this playlist's TIDAL tracks to the server, now and as they're added.".to_string();
        if auto && queued > 0 {
            desc.push_str(&format!(" {} still queued.", pluralize(queued as usize, "track")));
        }
        let label = "Save TIDAL tracks to the library";
        let toggle = switch(t, "playlist-tidal", auto, d.saving_auto || s.starting_check(), detail::toggle_auto_download).label(label);
        let save = setting_row(t, label, Some(Desc::Text(desc)), Some(toggle), None, None, !auto);
        let body = if auto { col().w_full().child(save).child(quality_row(t, d)) } else { save };
        panel = add(panel, "Downloads", card(t, body));
    }
    if perms.can_delete {
        let desc = if p.visibility == Visibility::Collaborative {
            "Removes it for you and everyone you've invited. This can't be undone."
        } else {
            "This can't be undone."
        };
        let delete = Btn::new("playlist-delete", "Delete").danger().small().icon(&i::TRASH_2).build(t).on_press(detail::delete);
        panel = add(panel, "Danger zone", card(t, setting_row(t, "Delete playlist", Some(Desc::Text(desc.into())), Some(delete), None, None, true)));
    }
    panel
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res};
    use crate::api::{Me, Role};
    use crate::app::Session;

    fn open(server: &MockServer) -> App {
        let mut app = App::for_tests(Some(server.client()));
        app.session = Session::SignedIn(Me {
            id: "a".into(), username: "A".into(), role: Role::Admin, must_reset_password: false,
        });
        app.navigate_to("/playlists/p");
        app.settle_sync();
        app
    }

    #[test]
    fn quality_checks_require_auto_download_and_prevent_duplicate_requests() {
        let server = MockServer::with_handler(|req| match req.path.as_str() {
            "/api/playlists/p" => Res::json(r#"{"id":"p","name":"Mix","effective_role":"owner","tidal_auto_download":true}"#),
            "/api/playlists/p/tracks" => Res::json(r#"{"tracks":[]}"#),
            "/api/playlists/p/tidal-auto-download/check-quality" => {
                Res::json(r#"{"total":0,"pending":0,"upgraded":0,"failed":0}"#).status(202)
            }
            _ => Res::json("[]"),
        });
        let mut app = open(&server);
        let d = detail_mut(&mut app).unwrap();
        d.download.as_mut().unwrap().quality = Some(crate::api::TidalQualityCheck {
            total: 3, pending: 1, upgraded: 1, failed: 0,
        });
        check_quality(&mut app);
        let d = detail_mut(&mut app).unwrap();
        assert!(!d.settings.starting_check());
        d.download.as_mut().unwrap().quality = None;
        d.loaded.as_mut().unwrap().tidal_auto_download = Some(false);
        check_quality(&mut app);
        assert!(!checking(detail::detail(&app).unwrap()));
        detail_mut(&mut app).unwrap().loaded.as_mut().unwrap().tidal_auto_download = Some(true);
        check_quality(&mut app);
        check_quality(&mut app);
        assert!(checking(detail::detail(&app).unwrap()));
        app.settle_sync();
        let d = detail::detail(&app).unwrap();
        assert!(!checking(d));
        assert!(matches!(d.settings.check, CheckRequest::Empty));
        assert_eq!(server.requests().iter().filter(|r| r.method == "POST").count(), 1);
    }

    #[test]
    fn errors_stay_with_the_visit_that_started_the_check() {
        let server = MockServer::with_handler(|req| match req.path.as_str() {
            "/api/playlists/p" => Res::json(r#"{"id":"p","name":"Mix","effective_role":"owner","tidal_auto_download":true}"#),
            "/api/playlists/p/tracks" => Res::json(r#"{"tracks":[]}"#),
            _ => Res::new(404),
        });
        let mut app = open(&server);
        check_quality(&mut app);
        app.settle_sync();
        assert!(matches!(&detail::detail(&app).unwrap().settings.check,
            CheckRequest::Failed(message) if message.contains("Update the server")));
        check_quality(&mut app);
        app.navigate_to("/playlists/other");
        app.back();
        app.settle_sync();
        let d = detail::detail(&app).unwrap();
        assert!(matches!(d.settings.check, CheckRequest::Idle));
        assert!(!checking(d));
    }
}
