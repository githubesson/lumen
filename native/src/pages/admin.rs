//! `Admin.tsx` and `pages/admin/*`, at `/admin` (admins only). The active tab lives in `?section=`.
//!
//! Forms and pin timers belong to one tab. A library rescan and a TIDAL
//! sign-in belong to the whole Admin visit, including history navigation.

mod analysis;
mod auto_download;
mod delete_user;
mod format;
mod invites;
mod library;
mod navigation;
mod parts;
mod pins;
mod remove_folder;
mod table;
mod tidal;
mod users;

use rune::{Cx, El, col, text};

use crate::api::Client;
use crate::app::App;
use crate::route::Location;
use crate::theme::Theme;
use crate::ui::{font, kit};
pub use navigation::Section;

/// What this page keeps between visits.
pub struct State {
    pub section: Section,
    pub library: library::State,
    analysis: analysis::State,
    pub tidal: tidal::State,
    pub auto: auto_download::State,
    pub pins: pins::State,
    pub users: users::State,
    pub invites: invites::State,
    /// Replaced only on entering Admin from another page.
    visit: Option<u64>,
    /// Replaced on every tab change, including Back.
    pub mount_id: u64,
}

impl Default for State {
    fn default() -> Self {
        State {
            section: Section::Library,
            library: Default::default(),
            analysis: Default::default(),
            tidal: Default::default(),
            auto: Default::default(),
            pins: Default::default(),
            users: Default::default(),
            invites: Default::default(),
            visit: None,
            mount_id: 0,
        }
    }
}

impl State {
    pub fn leave(&mut self) {
        if self.visit.take().is_none() {
            return;
        }
        self.tidal.login.reset();
        library::leave(&mut self.library);
    }
}

pub use crate::api::error_message;

/// Run `work` off the UI thread with the client, then `done` with its result.
pub fn call<T: Send + 'static>(
    app: &mut App,
    work: impl FnOnce(&Client) -> T + Send + 'static,
    done: impl FnOnce(&mut App, T) + Send + 'static,
) {
    let Some(client) = app.client.clone() else { return };
    app.net.run(move || work(&client), done);
}

/// A long-running action can finish on a different tab, but must never
/// update a later visit or a different signed-in session.
fn visit_call<T: Send + 'static>(
    app: &mut App,
    work: impl FnOnce(&Client) -> T + Send + 'static,
    done: impl FnOnce(&mut App, T) + Send + 'static,
) {
    let Some(visit) = app.pages.admin.visit else { return };
    call(app, work, move |app, result| {
        if app.pages.admin.visit == Some(visit) {
            done(app, result);
        }
    });
}

/// A tab-local reply must not clear a draft or show an error on a later mount.
fn section_call<T: Send + 'static>(
    app: &mut App,
    work: impl FnOnce(&Client) -> T + Send + 'static,
    done: impl FnOnce(&mut App, T) + Send + 'static,
) {
    let section = app.pages.admin.section;
    let mount = app.pages.admin.mount_id;
    call(app, work, move |app, result| {
        if still_mounted(app, section, mount) {
            done(app, result);
        }
    });
}

/// [`call`] for a long wait (a rescan's progress, a TIDAL sign-in): it runs
/// on a thread of its own, so it doesn't hold one of the request workers for
/// minutes. Headless scenes run it inline, as their requests.
pub fn call_long<T: Send + 'static>(
    app: &mut App,
    name: &str,
    work: impl FnOnce(&Client) -> T + Send + 'static,
    done: impl FnOnce(&mut App, T) + Send + 'static,
) {
    if app.net.is_sync() {
        call(app, work, done);
        return;
    }
    let Some(client) = app.client.clone() else { return };
    let sender = app.net.sender();
    std::thread::Builder::new()
        .name(name.into())
        .spawn(move || {
            let result = work(&client);
            sender.send(move |app| done(app, result));
        })
        .expect("spawn admin poll");
}

/// Whether the page still shows `section` from mount `id` (a loop of an
/// unmounted section stops).
pub fn still_mounted(app: &App, section: Section, id: u64) -> bool {
    let st = &app.pages.admin;
    st.visit.is_some() && st.section == section && st.mount_id == id
}

/// Runs on each navigation to the page: start its requests.
pub fn enter(app: &mut App, loc: &Location) {
    // The old per-section paths.
    let redirect = match loc.path.as_str() {
        "/admin/invites" => Some("/admin?section=invites"),
        "/admin/users" => Some("/admin?section=users"),
        "/admin/library" => Some("/admin"),
        _ => None,
    };
    if let Some(to) = redirect {
        app.navigate_replace(Location::parse(to));
        return;
    }
    if app.me().is_some_and(|me| me.role != crate::api::Role::Admin) {
        app.navigate_replace(Location::parse("/"));
        return;
    }
    let section = Section::parse(loc.get("section"));
    let st = &mut app.pages.admin;
    if st.visit.is_some() && st.section == section {
        return;
    }
    // Dismiss messages the user has seen. An off-tab result is still shown
    // when they first return to TIDAL.
    if st.section == Section::Tidal {
        st.tidal.login.notice = None;
        st.tidal.login.clear_error();
    }
    st.visit.get_or_insert_with(crate::resource::ticket);
    st.section = section;
    st.mount_id = crate::resource::ticket();
    match section {
        Section::Library | Section::Tidal | Section::Imports => library::mount(app, section),
        Section::Users => users::mount(app),
        Section::Invites => invites::mount(app),
    }
}

/// Analysis counts follow uploads, rescans and removed tracks while Folders is open.
pub fn library_changed(app: &mut App) {
    if app.pages.admin.visit.is_some() && app.pages.admin.section == Section::Library {
        analysis::library_changed(app);
    }
}

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    let st = &app.pages.admin;
    let pad = t.pad();
    let width = cx.layout_size("admin-view").map_or(956.0, |s| s[0] - 2.0 * pad);
    let section = match st.section {
        Section::Library | Section::Tidal | Section::Imports => library::view(app, t, width),
        Section::Users => users::view(app, t, width),
        Section::Invites => invites::view(app, t, width),
    };
    if st.section == Section::Library {
        if let Some(d) = remove_folder::view(app, t, cx) {
            kit::portal(d);
        }
    }
    if st.section == Section::Users {
        if let Some(d) = delete_user::view(app, t, cx) {
            kit::portal(d);
        }
    }
    let title = font(30.0, 600.0).tracking(-0.6);
    col()
        .key("admin-view")
        .w_full()
        .min_w(0.0)
        .padding(pad)
        .gap(20.0)
        .child(parts::line_box(text("Admin").font(title).color(t.c.foreground), title))
        .child(navigation::tabs(t, st.section, width))
        .child(section.key("admin-section-wrap").min_w(0.0).w(width))
}

/// Headless scenes wait for the session and the page's data before interacting.
fn scene_ready(app: &mut App) {
    let start = std::time::Instant::now();
    while matches!(app.session, crate::app::Session::Loading) && start.elapsed() < std::time::Duration::from_secs(5) {
        std::thread::sleep(std::time::Duration::from_millis(5));
        crate::net::Net::drain(app);
    }
    app.settle_sync();
}

/// Scenes: set state the way an interaction would, after the page loaded.
pub mod scenes {
    /// Wait for the session and the page's data (`scene_ready`).
    pub fn ready(app: &mut crate::app::App) {
        super::scene_ready(app);
    }
    pub use super::delete_user::scene_open as delete_user;
    pub use super::invites::scene_created as invite_created;
    pub use super::library::{scene_errors_open as errors_open, scene_remove_folder as remove_folder};
    pub use super::tidal::{scene_flow as tidal_flow, scene_unlink as tidal_unlink};
    pub use super::auto_download::scene_downloads_open as downloads_open;
    pub use super::invites::{scene_past_open as invites_past, scene_revoke as revoke_invite};
    pub use super::users::scene_disable as disable_user;
    pub use super::pins::scene_history as pin_history;
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res};
    use crate::api::tidal::TidalAuthStart;

    #[test]
    fn back_remounts_the_tab_but_only_leaving_admin_cancels_the_login() {
        let mut app = App::for_tests(None);
        app.navigate_to("/admin?section=tidal");
        let mounted = app.pages.admin.mount_id;
        let login = &mut app.pages.admin.tidal.login;
        assert!(login.start());
        let flow = TidalAuthStart {
            flow_id: "one".into(),
            verification_url: "https://link.tidal.com/ABCD".into(),
            user_code: None,
            expires_at: "2099-01-01T00:00:00Z".into(),
        };
        let job = login.started(Ok(flow), 0).unwrap().poll;
        login.open_failed(None);
        assert!(login.error.is_some());
        app.navigate_to("/admin?section=imports");
        app.back();
        assert_eq!(app.pages.admin.section, Section::Tidal);
        assert_ne!(app.pages.admin.mount_id, mounted);
        assert!(!job.cancel.is_cancelled());
        assert!(app.pages.admin.tidal.login.error.is_none());
        assert_eq!(app.pages.admin.tidal.login.flow.as_ref().unwrap().flow_id, "one");
        app.navigate_to("/");
        assert!(job.cancel.is_cancelled());
        app.back();
        assert!(app.pages.admin.tidal.login.flow.is_none());
    }

    #[test]
    fn late_replies_belong_to_their_tab_or_visit() {
        let server = MockServer::start(vec![Res::json("[]")]);
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/admin?section=imports");
        section_call(&mut app, |_| (), |_, _| panic!("old import form updated after Back"));
        visit_call(&mut app, |_| (), |app, _| app.pages.admin.tidal.login.notice = Some("linked".into()));
        app.navigate_to("/admin?section=users");
        app.back();
        app.settle_sync();
        assert_eq!(app.pages.admin.tidal.login.notice.as_deref(), Some("linked"));

        visit_call(&mut app, |_| (), |_, _| panic!("old account reply reached another visit"));
        app.navigate_to("/invites");
        app.back();
        app.settle_sync();
        assert!(app.pages.admin.tidal.login.notice.is_none());
    }
}
