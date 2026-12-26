//! `Playlists.tsx`: every playlist as a card, at `/playlists`, and the
//! bookkeeping of `usePlaylists()` (`context/Playlists.tsx`).

use rune::{Cx, El, col, el, row};

use crate::app::App;
use crate::pages::library::cards::grid;
use crate::theme::Theme;
use crate::ui::blocks::data_state;
use crate::ui::cards::playlist_card;
use crate::ui::kit::empty_state;
use crate::ui::{Btn, icons as i};

use super::logic::pluralize;

/// The page shows the sidebar's list at once and refreshes it behind.
pub fn enter(app: &mut App) {
    app.load_playlists();
}

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> El {
    let rows = app.playlists.data.as_deref();
    let count = rows.map_or("—".to_string(), |r| pluralize(r.len(), "list"));
    let new = Btn::new("playlists-new", "New playlist")
        .primary()
        .icon(&i::PLUS).icon_size(16.0)
        .build(t)
        .role("link")
        .on_press(|app: &mut App| app.navigate_to("/playlists/new"));
    let import = Btn::new("playlists-import", "Import playlist")
        .icon(&i::LIST_MUSIC).icon_size(16.0)
        .build(t)
        .role("link")
        .on_press(|app: &mut App| app.navigate_to("/playlists/import"));
    let actions = row().gap(8.0).flex_wrap().child(import).child(new);
    let mut page = col().key("playlists-view").w_full().padding(t.pad()).child(crate::ui::blocks::page_header(t, "Playlists", Some(&count), Some(actions)));
    let error = app.playlists.error.as_deref();
    let empty = el().w_full().mt(28.0).child(empty_state(t, None, "No playlists yet.", Some("Create a playlist or import one from a link."), None));
    let state = data_state(t, rows, error, None, Some((rows.is_some_and(|r| r.is_empty()), empty)), |list| {
        let width = cx.layout_size("playlists-grid").map_or(960.0, |s| s[0]);
        grid(app, t, "playlists-grid", width, list.len(), |app, t, i, w| {
            let Some(p) = app.playlists.data.as_ref().and_then(|list| list.get(i)) else { return el() };
            el().w(w).child(playlist_card(app, t, p, w))
        }).mt(20.0)
    });
    page = page.child(state);
    page
}
