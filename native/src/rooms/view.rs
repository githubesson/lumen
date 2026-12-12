//! `ListeningRoomButton.tsx` including the JoinRoom and ActiveRoom views.

use rune::{Cx, El, Tx, col, row, text};

use crate::app::App;
use crate::theme::Theme;
use crate::ui::forms::{field, input_box, text_field};
use crate::ui::kit::{Dialog, error_banner, scroll_area_fit};
use crate::ui::tooltip::TipExt;
use crate::ui::{self, Btn, BtnState, font, iconbtn, icons as i, mono, with_lh};

use super::{Role, Session, Status, close, leave, open, resync, start};

pub fn button_title(app: &App) -> &'static str {
    match app.rooms.session.as_ref().map(|s| s.role) {
        Some(Role::Host) => "Hosting a listening room",
        Some(Role::Guest) => "In a listening room",
        None => "Listening room",
    }
}

pub fn button(app: &App, t: &Theme) -> El {
    let title = button_title(app);
    let state = BtnState { active: app.rooms.session.is_some(), disabled: false };
    iconbtn(t, "listening-room-button", &i::USERS_ROUND, 16.0, state).label(title).tip("listening-room-button", title).on_press(open)
}

pub fn view(app: &App, t: &Theme, cx: &mut Cx<App>) -> Option<El> {
    if !app.rooms.open {
        return None;
    }
    let win = crate::overlays::window_size(cx);
    let mut body = col().key("room-body").gap(16.0).padding(16.0).w_full();
    body = match &app.rooms.session {
        Some(s) => active_room(app, t, s, body),
        None => join_room(app, t, body),
    };
    if let Some(error) = app.rooms.error {
        body = body.child(error_banner(t, error));
    }
    let scroll = scroll_area_fit(t, "room-scroll", body, false, Some((win[1] * 0.8 - 59.0).max(0.0)));
    Some(Dialog::new("listening-room", scroll).title("Listening room").max_width(400.0).build(t, win, close))
}

fn note(t: &Theme, label: &'static str) -> El {
    let style = with_lh(font(14.0, 400.0), 20.0);
    ui::snug_lines("room-note", text(label).font(style).color(t.c.muted_foreground).wrap(), 20.0)
}

fn join(app: &mut App) {
    if !app.rooms.input.text.trim().is_empty() {
        start(app, Role::Guest);
    }
}

fn join_room(app: &App, t: &Theme, body: El) -> El {
    let edit = &app.rooms.input;
    let input = text_field(t, "room-code", edit, mono(14.0, 400.0), "8 characters")
        .label("Room code")
        .min_w(0.0)
        .on_edit(|app: &mut App| &mut app.rooms.input)
        .on_input_change(|app: &mut App, _| {
            let edit = &mut app.rooms.input;
            let code: String = edit.text.chars().take(12).collect::<String>().to_uppercase();
            if code != edit.text {
                edit.replace_text(code);
            }
        })
        .on_submit(|app: &mut App, _| join(app));
    let control = input_box(t, "room-code", edit.focused, input).min_w(0.0);
    let form = row()
        .w_full()
        .items_end()
        .gap(8.0)
        .child(field(t, "Room code", control, None, None).grow(1.0).w(0.0).min_w(0.0))
        .child(Btn::new("room-join", "Join").disabled(edit.text.trim().is_empty()).build(t).on_press(join));
    let create = Btn::new("room-start", "Start a room")
        .primary()
        .icon(&i::HEADPHONES)
        .icon_size(16.0)
        .build(t)
        .w_full()
        .on_press(|app: &mut App| start(app, Role::Host));
    body.child(note(t, "Play music together on this server. The host chooses each song and controls playback.")).child(create).child(form)
}

fn status(s: &Session) -> String {
    match s.status {
        Status::Connecting => "Connecting…".into(),
        Status::Reconnecting => "Reconnecting…".into(),
        Status::Connected if !s.state.host_online => "Waiting for the host to reconnect…".into(),
        Status::Connected if s.paused_locally => "Paused on this device".into(),
        Status::Connected => {
            let activity = if s.role == Role::Host { "Hosting" } else { "Listening together" };
            let n = s.state.count;
            let unit = if n == 1 { "person" } else { "people" };
            format!("{activity} · {n} {unit}")
        }
    }
}

fn copy(app: &mut App, tx: &mut Tx) {
    if let Some(room) = &app.rooms.session {
        tx.copy(room.state.code.clone());
        ui::flash::flash(app, |app| &mut app.rooms.copied, 1800);
    }
}

fn active_room(app: &App, t: &Theme, s: &Session, body: El) -> El {
    let host = s.role == Role::Host;
    let mut body = body.child(text(status(s)).font(with_lh(font(14.0, 500.0), 20.0)).color(t.c.popover_foreground).role("status"));
    if host && !s.state.code.is_empty() {
        let copied = app.rooms.copied.on();
        let copy_button = Btn::new("room-copy", if copied { "Copied" } else { "Copy code" })
            .icon(if copied { &i::CHECK } else { &i::COPY })
            .icon_size(16.0)
            .build(t)
            .on_press_tx(copy);
        let code = text(s.state.code.clone()).font(with_lh(mono(20.0, 400.0), 28.0)).color(t.c.popover_foreground).selectable(true);
        body = body
            .child(note(t, "Share this code with people on your server. Use the player as usual. Personal uploads stay private."))
            .child(row().w_full().items_center().justify_between().gap(8.0).child(code).child(copy_button));
    } else if !host && s.status == Status::Connected {
        body = body.child(note(t, "The host controls playback. You can pause on this device and catch up when you’re ready."));
    }
    let label = if s.status == Status::Connecting {
        "Cancel"
    } else if host && s.status == Status::Reconnecting {
        "Stop reconnecting"
    } else if host {
        "End room"
    } else {
        "Leave room"
    };
    let mut actions = row().w_full().justify_end().gap(8.0).child(Btn::new("room-leave", label).build(t).on_press(leave));
    if !host && s.state.host_online {
        actions = actions.child(Btn::new("room-sync", "Catch up").primary().build(t).on_press(resync));
    }
    body.child(actions)
}
