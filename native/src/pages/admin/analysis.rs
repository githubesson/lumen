//! `pages/admin/AnalysisSection.tsx` (`admin.css`), at the end of Folders.

use std::time::Duration;

use rune::{El, col, row, text};

use super::{Section, parts, section_call, still_mounted};
use crate::api::admin::{self as api, AnalysisAction as Action, AnalysisMode as Mode, AnalysisStatus as Status};
use crate::app::App;
use crate::format::group_thousands;
use crate::resource::{self, Res};
use crate::theme::Theme;
use crate::ui::{Btn, font, tnum};

#[derive(Default)]
pub(super) struct State {
    /// A successful read of None is an older server without audio analysis.
    status: Res<Option<Status>>,
    busy: bool,
    awaiting_status: bool,
    failure: Option<String>,
    timer: Option<u64>,
}

fn st(app: &mut App) -> &mut State {
    &mut app.pages.admin.analysis
}

pub(super) fn mount(app: &mut App) {
    *st(app) = State::default();
    reload(app);
}

pub(super) fn library_changed(app: &mut App) {
    if !matches!(st(app).status.data, Some(None)) {
        reload(app);
    }
}

fn reload(app: &mut App) {
    st(app).timer = None;
    let read = st(app).status.begin();
    section_call(app, api::analysis_status, move |app, result| {
        let state = st(app);
        if state.status.settle(read, result, "Couldn’t load audio analysis.") {
            // Only a read started after the POST can unlock the controls.
            if state.awaiting_status {
                state.awaiting_status = false;
                state.busy = false;
            }
            schedule(app);
        }
    });
}

fn pending(s: &Status) -> u64 {
    s.total.saturating_sub(s.completed).saturating_sub(s.failed)
}

fn poll_delay(s: &Status) -> Option<Duration> {
    if !s.ffmpeg || !matches!(s.mode, Mode::Sample | Mode::Running) {
        return None;
    }
    let seconds = if pending(s) > 0 || s.mode == Mode::Sample { 2 } else { 60 };
    Some(Duration::from_secs(seconds))
}

/// Start the timer after the reply, so a slow request never overlaps its
/// next poll. Synchronous scenes deliver timers immediately and cannot loop.
fn schedule(app: &mut App) {
    let mount = app.pages.admin.mount_id;
    if app.net.is_sync() {
        return;
    }
    let state = st(app);
    if state.busy || state.status.loading {
        return;
    }
    let Some(delay) = state.status.data.as_ref().and_then(Option::as_ref).and_then(poll_delay) else {
        return;
    };
    let id = resource::ticket();
    state.timer = Some(id);
    app.net.after(delay, move |app| {
        if still_mounted(app, Section::Library, mount) && st(app).timer == Some(id) {
            reload(app);
        }
    });
}

fn control(app: &mut App, action: Action) {
    let state = st(app);
    if state.busy {
        return;
    }
    state.timer = None;
    state.busy = true;
    state.failure = None;
    section_call(
        app,
        move |client| api::control_analysis(client, action),
        |app, result| {
            let state = st(app);
            if let Err(err) = result {
                state.failure = Some(super::error_message(&err, "Couldn’t update audio analysis."));
            }
            state.awaiting_status = true;
            reload(app);
        },
    );
}

fn duration(seconds: u64) -> String {
    if seconds < 60 {
        return "under a minute".into();
    }
    let minutes = seconds.div_ceil(60);
    match (minutes / 60, minutes % 60) {
        (0, _) => format!("about {minutes} min"),
        (h, 0) => format!("about {h} hr"),
        (h, m) => format!("about {h} hr {m} min"),
    }
}

fn tracks(count: u64) -> String {
    if count == 1 { "1 track".into() } else { format!("{} tracks", group_thousands(count)) }
}

fn summary(s: &Status) -> String {
    if !s.ffmpeg {
        return "Install FFmpeg on the server and restart Lumen to analyze audio.".into();
    }
    let left = pending(s);
    let state = match s.mode {
        Mode::Sample if left == 0 => return "Finishing the sample…".into(),
        Mode::Sample => return format!("Testing up to {}. Lumen will stop after the test.", tracks(s.sample_left.min(left))),
        Mode::Running if left == 0 => return "Watching for new and changed tracks.".into(),
        Mode::Running => {
            let label = if s.concurrency > 1 {
                format!("Analyzing up to {} tracks at a time", s.concurrency)
            } else {
                "Analyzing one track at a time".into()
            };
            return if s.estimate_seconds == 0 {
                format!("{label}…")
            } else {
                format!("{label} · {} left", duration(s.estimate_seconds))
            };
        }
        Mode::Paused => "Paused",
        Mode::Off => "Off",
    };
    if s.total == 0 {
        return "Add local music to test analysis.".into();
    }
    if left == 0 {
        return format!("{state} · Enable analysis to include new music.");
    }
    if s.estimate_seconds > 0 {
        return format!("{state} · The remaining {} should take {}.", tracks(left), duration(s.estimate_seconds));
    }
    format!("{state} · Test up to {} to estimate the time for this library.", tracks(s.sample_limit.min(left)))
}

fn controls(t: &Theme, state: &State, status: Option<&Status>) -> El {
    let button = |key: &str, label: &str, action: Action| {
        let b = Btn::new(key, label).small().disabled(state.busy).build(t);
        if state.busy { b } else { b.on_press(move |app: &mut App| control(app, action)) }
    };
    let mut buttons = row().gap(8.0).flex_wrap().items_center();
    if state.status.error.is_some() {
        buttons = buttons.child(Btn::new("analysis-refresh", "Refresh").small().build(t).on_press(reload));
    }
    let Some(s) = status else { return buttons };
    if s.failed > 0 && s.ffmpeg {
        buttons = buttons.child(button("analysis-retry", "Requeue failed", Action::Retry));
    }
    if matches!(s.mode, Mode::Running | Mode::Sample) {
        let label = if s.mode == Mode::Sample { "Stop test" } else { "Pause analysis" };
        buttons = buttons.child(button("analysis-pause", label, Action::Pause));
    } else if s.ffmpeg {
        if pending(s) > 0 {
            buttons = buttons.child(button("analysis-sample", "Test sample", Action::Sample));
        }
        let label = if s.mode == Mode::Paused { "Resume analysis" } else { "Enable analysis" };
        buttons = buttons.child(button("analysis-enable", label, Action::Enable));
    }
    buttons
}

pub(super) fn view(app: &App, t: &Theme, width: f32) -> Option<El> {
    let state = &app.pages.admin.analysis;
    if matches!(state.status.data, Some(None)) {
        return None;
    }
    let status = state.status.data.as_ref().and_then(Option::as_ref);
    let inner = (width - 34.0).max(0.0);
    let heading = row()
        .gap(12.0)
        .flex_wrap()
        .items_center()
        .justify_between()
        .child(parts::title(t, "Audio analysis"))
        .child(controls(t, state, status));
    let hint = "Lumen uses short excerpts to estimate tempo, energy and brightness for recommendations. Enabling analysis includes existing and future tracks. Your files stay unchanged.";
    let mut card = parts::surface(t, 16.0)
        .key("admin-analysis")
        .role("region")
        .label("Audio analysis")
        .child(heading)
        .child(parts::intro(t, hint, vec![], inner).mt(6.0));
    if let Some(error) = state.failure.as_deref().or(state.status.error.as_deref()) {
        card = card.child(parts::banner(t, error));
    }
    if let Some(s) = status {
        let stat = |label: &str, n: u64| {
            let caption = font(13.0, 400.0);
            let value = tnum(font(18.0, 600.0));
            col()
                .gap(2.0)
                .items_start()
                .child(parts::line_box(text(label).font(caption).color(t.c.muted_foreground), caption))
                .child(parts::line_box(text(group_thousands(n)).font(value).color(t.c.foreground), value))
        };
        let stats = vec![stat("Analyzed", s.completed), stat("Remaining", pending(s)), stat("Failed", s.failed)];
        card = card
            .child(parts::auto_fit(stats, inner, 96.0, 12.0, false).mt(12.0))
            .child(parts::intro(t, &summary(s), vec![], inner).role("status").mt(6.0));
    }
    Some(card)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::testing::{MockServer, Res as Reply};
    use serde_json::json;

    const ROUTE: &str = "/api/admin/analysis";
    const OFF: &str =
        r#"{"ffmpeg":true,"mode":"off","total":22000,"completed":0,"failed":0,"sample_limit":16,"sample_left":0,"estimate_seconds":0}"#;

    #[test]
    fn sample_estimate_pause_and_idle_polling() {
        let mut s: Status = serde_json::from_str(OFF).unwrap();
        assert_eq!(poll_delay(&s), None);
        assert_eq!(summary(&s), "Off · Test up to 16 tracks to estimate the time for this library.");
        s.mode = Mode::Sample;
        s.sample_left = 1;
        assert_eq!(summary(&s), "Testing up to 1 track. Lumen will stop after the test.");
        assert_eq!(poll_delay(&s), Some(Duration::from_secs(2)));
        s.mode = Mode::Off;
        s.completed = 16;
        s.estimate_seconds = 6780;
        assert_eq!(summary(&s), "Off · The remaining 21,984 tracks should take about 1 hr 53 min.");
        s.mode = Mode::Running;
        assert_eq!(summary(&s), "Analyzing one track at a time · about 1 hr 53 min left");
        s.concurrency = 4;
        assert_eq!(
            summary(&s),
            "Analyzing up to 4 tracks at a time · about 1 hr 53 min left"
        );
        s.estimate_seconds = 0;
        assert_eq!(summary(&s), "Analyzing up to 4 tracks at a time…");
        s.mode = Mode::Paused;
        assert_eq!(poll_delay(&s), None);
        s.mode = Mode::Running;
        s.failed = 3;
        s.completed = 21997;
        assert_eq!(summary(&s), "Watching for new and changed tracks.");
        assert_eq!(poll_delay(&s), Some(Duration::from_secs(60)));
        s.ffmpeg = false;
        assert_eq!(poll_delay(&s), None);
        assert_eq!(summary(&s), "Install FFmpeg on the server and restart Lumen to analyze audio.");
        assert_eq!(duration(15), "under a minute");
        assert_eq!(duration(65), "about 2 min");
        assert_eq!(duration(3600), "about 1 hr");
    }

    #[test]
    fn no_analysis_on_an_old_server_and_no_repeat_reads_until_remount() {
        let server = MockServer::with_handler(|req| match req.path.as_str() {
            ROUTE => Reply::new(404),
            "/api/admin/library/roots" => Reply::json("[]"),
            _ => Reply::json("{}"),
        });
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/admin");
        app.settle_sync();
        assert_eq!(st(&mut app).status.data, Some(None));
        assert!(st(&mut app).status.error.is_none());
        super::super::library_changed(&mut app);
        app.navigate_to("/admin?section=users");
        super::super::library_changed(&mut app);
        app.settle_sync();
        assert_eq!(server.requests().iter().filter(|req| req.path == ROUTE).count(), 1);
    }

    #[test]
    fn replies_and_timers_belong_to_one_folders_visit() {
        let server = MockServer::with_handler(|req| match req.path.as_str() {
            ROUTE if req.method == "POST" => Reply::json(&OFF.replace("off", "running")),
            ROUTE => Reply::json(OFF),
            "/api/admin/library/roots" => Reply::json("[]"),
            _ => Reply::json("{}"),
        });
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/admin");
        app.settle_sync();
        let first = app.pages.admin.mount_id;
        control(&mut app, Action::Enable);
        app.navigate_to("/admin?section=imports");
        app.back();
        app.settle_sync();
        let state = st(&mut app);
        assert!(!state.busy);
        assert!(state.timer.is_none());
        assert_eq!(state.status.data.as_ref().unwrap().as_ref().unwrap().mode, Mode::Off);
        assert!(!still_mounted(&app, Section::Library, first));
        super::super::library_changed(&mut app);
        app.settle_sync();
        assert_eq!(server.requests().iter().filter(|req| req.path == ROUTE && req.method == "GET").count(), 3);
    }

    #[test]
    fn control_posts_once_and_a_conflict_refreshes_the_actual_state() {
        use std::sync::atomic::{AtomicBool, Ordering};
        let sampling = AtomicBool::new(false);
        let server = MockServer::with_handler(move |req| match req.path.as_str() {
            ROUTE if req.method == "POST" => {
                let body = req.json();
                let action = body["action"].as_str();
                sampling.store(action == Some("sample"), Ordering::SeqCst);
                if action == Some("pause") {
                    Reply::new(409).body("Analysis already stopped.")
                } else {
                    Reply::new(204)
                }
            }
            ROUTE if sampling.load(Ordering::SeqCst) => Reply::json(&OFF.replace("off", "sample")),
            ROUTE => Reply::json(OFF),
            "/api/admin/library/roots" => Reply::json("[]"),
            _ => Reply::json("{}"),
        });
        let mut app = App::for_tests(Some(server.client()));
        app.navigate_to("/admin");
        app.settle_sync();
        control(&mut app, Action::Sample);
        control(&mut app, Action::Enable);
        app.settle_sync();
        let mode = |app: &mut App| st(app).status.data.as_ref().unwrap().as_ref().unwrap().mode;
        assert_eq!(mode(&mut app), Mode::Sample);
        control(&mut app, Action::Pause);
        app.settle_sync();
        assert_eq!(mode(&mut app), Mode::Off);
        assert_eq!(st(&mut app).failure.as_deref(), Some("Analysis already stopped."));
        assert!(!st(&mut app).busy);
        control(&mut app, Action::Retry);
        app.settle_sync();
        control(&mut app, Action::Enable);
        app.settle_sync();
        let actions: Vec<_> =
            server.requests().iter().filter(|req| req.path == ROUTE && req.method == "POST").map(|req| req.json()).collect();
        assert_eq!(actions, ["sample", "pause", "retry", "enable"].map(|action| json!({"action":action})));
    }
}
