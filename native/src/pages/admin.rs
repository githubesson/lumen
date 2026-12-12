//! `Admin.tsx` and `pages/admin/*`, at `/admin` (admins only). The active tab lives in `?section=`.
//!
//! The web app mounts one section's components at a time, so a section's
//! forms, sign-in flow and polling reset when it's left; the loaded data
//! (`useApiResource`'s cache) stays. [`enter`] does the same: a fresh visit or
//! a section switch "mounts" the section, and loops (rescan progress, the TIDAL
//! sign-in poll, pin re-scans) stop once their section is gone.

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

use std::cell::Cell;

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
    pub tidal: tidal::State,
    pub auto: auto_download::State,
    pub pins: pins::State,
    pub users: users::State,
    pub invites: invites::State,
    /// The section mounted last, and the commit the page last drew in
    /// (a visit after another page mounts afresh).
    mounted: Option<Section>,
    seen: Cell<u64>,
    /// Bumped on each mount: loops started by an earlier mount stop.
    pub mount_id: u64,
}

impl Default for State {
    fn default() -> Self {
        State {
            section: Section::Library,
            library: Default::default(),
            tidal: Default::default(),
            auto: Default::default(),
            pins: Default::default(),
            users: Default::default(),
            invites: Default::default(),
            mounted: None,
            seen: Cell::new(u64::MAX),
            mount_id: 0,
        }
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

/// A folder or import reply must not clear a draft or report an error in
/// another section that shares the list of roots.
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
    app.location().is("/admin") && st.section == section && st.mount_id == id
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
    let fresh = st.seen.get() != rune::commit_generation();
    st.section = section;
    if fresh || st.mounted != Some(section) {
        st.tidal.login.close();
        st.mounted = Some(section);
        st.mount_id += 1;
        match section {
            Section::Library | Section::Tidal | Section::Imports => library::mount(app, section),
            Section::Users => users::mount(app),
            Section::Invites => invites::mount(app),
        }
    }
}

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    let st = &app.pages.admin;
    st.seen.set(rune::commit_generation());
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

/// Headless scenes: wait for the session (a late `/me` reply re-enters the
/// page and would remount it over the scene's state), then for the loads.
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
