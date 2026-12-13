//! Playback progress without re-running the view: the seek bar's fill and
//! thumb and the times beside it are Rune live values, published from the
//! player's poll. The view only runs again for a real change (a track,
//! play/pause, a label growing a digit, a drag).
//!
//! The player samples the clock in 0.25 s steps. Rune's live bindings repaint
//! the full window when they change, so the native bar publishes at the
//! visible one-second clock cadence and snaps immediately for seeks, track
//! changes, and play/pause.

use rune::{El, Live, LiveText, Tx, el, text};

use crate::app::App;
use crate::format::fmt_duration_sec;
use crate::theme::Theme;
use crate::ui::{font, tnum};

/// The live values the seek bar and its times are bound to.
#[derive(Clone)]
pub struct Progress {
    /// The fill's rect in the track, `[x, y, w, h]`.
    fill: Live<[f32; 4]>,
    /// The thumb's offset along the track.
    thumb: Live<[f32; 2]>,
    pub elapsed: LiveText,
    /// The track's length ("4:12").
    pub total: LiveText,
    /// The mini player's countdown ("-3:57").
    pub remaining: LiveText,
    /// The seek bar's laid-out size.
    size: [f32; 2],
    /// The value the fill shows now.
    shown: f32,
    /// The last track sent to the live bar.
    last_track: Option<String>,
    /// Position at the previous poll, even if it didn't change the display.
    last_sample: Option<f64>,
    last_duration: Option<f64>,
    last_playing: Option<bool>,
    /// Displayed whole seconds and whether the label has a minus sign.
    /// The countdown can change on a different tick than elapsed time.
    labels: [(u64, bool); 3],
}

impl Default for Progress {
    fn default() -> Self {
        Progress {
            fill: Live::new([0.0; 4]),
            thumb: Live::new([0.0; 2]),
            elapsed: LiveText::new("0:00"),
            total: LiveText::new("0:00"),
            remaining: LiveText::new("0:00"),
            size: [0.0; 2],
            shown: 0.0,
            last_track: None,
            last_sample: None,
            last_duration: None,
            last_playing: None,
            labels: [(0, false); 3],
        }
    }
}

impl std::fmt::Debug for Progress {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Progress").field("size", &self.size).finish()
    }
}

impl PartialEq for Progress {
    fn eq(&self, other: &Self) -> bool {
        self.size == other.size
    }
}

/// The clock as the bar shows it: position, length, and the share played.
fn clock(app: &App) -> (f64, f64, f32) {
    let p = &app.player;
    let duration = p.duration.unwrap_or(0.0);
    let v = if duration > 0.0 { (p.position / duration).clamp(0.0, 1.0) as f32 } else { 0.0 };
    (p.position, duration, v)
}

impl Progress {
    fn rects(&self, v: f32) -> ([f32; 4], [f32; 2]) {
        let [w, h] = self.size;
        ([0.0, 0.0, v * w, h], [v * w, 0.0])
    }

    fn show(&mut self, v: f32) {
        self.shown = v;
        let (fill, thumb) = self.rects(v);
        self.fill.snap(fill);
        self.thumb.snap(thumb);
    }

    /// Land the fill and thumb at `v` at once (a release after a drag, a
    /// resize).
    pub fn snap(&mut self, v: f32) {
        self.show(v);
    }
}

/// Every frame, after the player's poll: publish the clock. True when the
/// view has to run again: a label changed its length (its box is sized from
/// the text the view last saw).
pub fn publish(app: &mut App, _now: f64, _tx: &mut Tx) -> bool {
    let (position, duration, v) = clock(app);
    let p = &mut app.ui.player.progress;
    let track = app.player.current().map(|t| t.id.as_str());
    let track_changed = p.last_track.as_deref() != track;
    let state_changed = track_changed
        || p.last_duration != app.player.duration
        || p.last_playing != Some(app.player.playing);
    // Detect jumps between consecutive samples. Accumulating three normal
    // 250 ms ticks would look like a seek right before the label changes.
    let position_changed = p.last_sample.replace(position).is_none_or(|last| {
        (!app.player.playing && (position != last || p.shown != v))
            || position.floor() != last.floor() || (position - last).abs() >= 0.75
    });
    let clock_changed = state_changed || position_changed;
    if clock_changed && app.ui.seek_drag.as_ref().is_none_or(|(k, _)| k != "seek") {
        // Rune's live bindings composite the full window on every change. A
        // direct snap at the visible clock cadence keeps the bar accurate
        // while avoiding a second animation loop between player ticks.
        p.snap(v);
    }
    if clock_changed {
        if track_changed {
            p.last_track = track.map(str::to_owned);
        }
        p.last_duration = app.player.duration;
        p.last_playing = Some(app.player.playing);
    }
    let mut relayout = false;
    let remaining = if duration > 0.0 { (duration - position).max(0.0) } else { 0.0 };
    let times = [(position, false), (duration, false), (remaining, duration > 0.0)];
    for ((live, last), (seconds, negative)) in [&p.elapsed, &p.total, &p.remaining].into_iter().zip(&mut p.labels).zip(times) {
        let next = (if seconds.is_finite() { seconds as u64 } else { 0 }, negative);
        if *last == next {
            continue;
        }
        *last = next;
        let mut label = fmt_duration_sec(seconds);
        if negative {
            label.insert(0, '-');
        }
        relayout |= live.get().len() != label.len();
        live.set(label);
    }
    relayout
}

/// The seek bar was laid out at `w`×`h`.
pub fn resized(app: &mut App, w: f32, h: f32) {
    if app.ui.player.progress.size != [w, h] {
        app.ui.player.progress.size = [w, h];
        let (_, _, clock_value) = clock(app);
        let v = app.ui.seek_drag.as_ref().filter(|(k, _)| k == "seek").map_or(clock_value, |(_, v)| *v);
        app.ui.player.progress.snap(v);
    }
}

/// The played part of the seek bar, bound to the live clock.
pub fn fill(app: &App, t: &Theme) -> El {
    el().key("seek-fill").absolute(0.0, 0.0).size(0.0, 0.0).radius(999.0).fill(t.c.primary).inert().live_rect(&app.ui.player.progress.fill)
}

/// The seek bar's thumb (12 px, centred on the value), bound to the live
/// clock; grown 1.25× while dragged (`.bar.dragging .bar-thumb`). `h` is
/// the track's height.
pub fn thumb(app: &App, t: &Theme, h: f32, dragging: bool) -> El {
    el().key("seek-thumb").absolute(-6.0, (h - 12.0) / 2.0)
        .size(12.0, 12.0)
        .radius(999.0)
        .fill(t.c.background)
        .border(1.0, t.c.primary)
        .inert()
        .scale(if dragging { 1.25 } else { 1.0 })
        .group_opacity(if dragging { 1.0 } else { 0.0 }, 1.0)
        .live_offset(&app.ui.player.progress.thumb)
}

/// A tabular 12 px time bound to `live`: its box is the text the view saw,
/// which every later value of the same length fills exactly.
pub fn time_text(t: &Theme, live: &LiveText) -> (El, String) {
    let s = live.get().to_string();
    (text(s.clone()).font(tnum(font(12.0, 400.0))).color(t.c.muted_foreground).live_text(live), s)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn normal_quarter_second_samples_move_the_bar_with_the_clock() {
        let mut app = App::for_tests(None);
        app.player.playing = true;
        app.player.duration = Some(100.0);
        let mut tx = Tx::default();
        resized(&mut app, 100.0, 4.0);
        for quarter in 0..=12 {
            let position = 12.0 + quarter as f64 * 0.25;
            app.player.position = position;
            publish(&mut app, position, &mut tx);
            let progress = &app.ui.player.progress;
            assert_eq!(progress.shown, (position.floor() / 100.0) as f32);
            assert_eq!(&*progress.elapsed.get(), fmt_duration_sec(position));
        }
    }

    #[test]
    fn a_seek_or_pause_within_a_second_updates_the_bar_immediately() {
        let mut app = App::for_tests(None);
        app.player.duration = Some(100.0);
        let mut tx = Tx::default();
        for (playing, position) in [(true, 20.0), (true, 20.9), (true, 20.1), (false, 20.25)] {
            app.player.playing = playing;
            app.player.position = position;
            publish(&mut app, 0.0, &mut tx);
            assert_eq!(app.ui.player.progress.shown, (position / 100.0) as f32);
        }
    }

    #[test]
    fn clock_labels_change_independently_and_relayout_only_on_width_changes() {
        let mut app = App::for_tests(None);
        let mut tx = Tx::default();
        assert!(!publish(&mut app, 0.0, &mut tx));
        app.player.playing = true;
        app.player.duration = Some(620.0);
        app.player.position = 599.0;
        assert!(publish(&mut app, 0.0, &mut tx));
        assert_eq!(&*app.ui.player.progress.total.get(), "10:20");
        assert_eq!(&*app.ui.player.progress.remaining.get(), "-0:21");
        app.player.position = 599.25;
        assert!(!publish(&mut app, 0.0, &mut tx));
        assert_eq!(&*app.ui.player.progress.elapsed.get(), "9:59");
        assert_eq!(&*app.ui.player.progress.remaining.get(), "-0:20");
        app.player.position = 600.0;
        assert!(publish(&mut app, 0.0, &mut tx));
        assert_eq!(&*app.ui.player.progress.elapsed.get(), "10:00");
        assert!(!publish(&mut app, 0.0, &mut tx));
        app.player.duration = None;
        assert!(publish(&mut app, 0.0, &mut tx));
        assert_eq!(&*app.ui.player.progress.remaining.get(), "0:00");
    }

    #[test]
    fn a_paused_clock_respects_a_drag_and_recovers_on_release() {
        let mut app = App::for_tests(None);
        app.player.duration = Some(100.0);
        app.player.position = 25.0;
        let mut tx = Tx::default();
        publish(&mut app, 0.0, &mut tx);
        app.ui.seek_drag = Some(("seek".into(), 0.75));
        resized(&mut app, 200.0, 4.0);
        publish(&mut app, 0.0, &mut tx);
        assert_eq!(app.ui.player.progress.thumb.get(), [150.0, 0.0]);
        app.ui.seek_drag = None;
        publish(&mut app, 0.0, &mut tx);
        assert_eq!(app.ui.player.progress.thumb.get(), [50.0, 0.0]);
        app.player.position = 25.25;
        publish(&mut app, 0.0, &mut tx);
        assert_eq!(app.ui.player.progress.thumb.get(), [50.5, 0.0]);
    }
}
