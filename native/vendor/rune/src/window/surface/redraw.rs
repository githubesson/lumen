//! When each window's next frame is asked for, and painted. A frame a window asks for while it
//! paints is asked for at the end of the loop's turn (`Windows::about_to_wait`); on Windows a
//! window whose asked-for paint the system keeps putting off is painted there.
//!
//! Windows makes up a `WM_PAINT` for one window at a time, the top one first, and winit ends its
//! message pass after each paint. A window in front that asks again inside its paint, or from a
//! timer or a wake each turn, is painted every turn, and one behind it, its frame asked for by
//! the same stream event, waited until the front one rested: a second and a half after a short
//! reply, the whole reply while one streams.

use crate::time::Instant;
use std::time::Duration;

/// How long a window's asked-for paint may wait while the loop turns before the loop paints it
/// itself: about a frame.
#[cfg_attr(not(target_os = "windows"), allow(dead_code))]
pub(in crate::window) const STARVE: Duration = Duration::from_millis(16);

/// One window's next frame.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(in crate::window) enum Redraw {
    /// No frame is on its way, and none is wanted.
    Idle,
    /// Lumen patch: only pointer motion wants a frame. AppKit hasn't been asked
    /// to paint it, so any real paint or redraw request takes precedence.
    #[cfg(target_os = "macos")]
    Pointer,
    /// The system was asked for a paint at `at`, which hasn't come yet.
    Asked { at: Instant },
    /// The window paints, and nothing has asked for another frame since it started.
    Painting,
    /// The window paints, and wants the next frame.
    PaintingAgain,
    /// The window painted and wants the next frame, which the turn's end asks for.
    Wants,
}

#[derive(Clone, Copy, Debug)]
pub(in crate::window) enum RedrawEvent {
    /// Something asks for a frame: an input, a wake, a timer, the frame that just drew.
    Ask(Instant),
    /// Lumen patch: defer only the move's own frame, never a system paint.
    #[cfg(target_os = "macos")]
    PointerMoved,
    #[cfg(target_os = "macos")]
    AppKitPaint,
    /// A paint starts.
    Paint,
    /// The paint ends.
    Painted,
    /// The loop's turn ends. `paints`: the window is on screen, and Windows puts its paint off
    /// behind the others'.
    TurnEnds { now: Instant, paints: bool },
}

/// What the window does for a step.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(in crate::window) enum RedrawEffect {
    None,
    /// `Window::request_redraw`.
    Request,
    /// Paint now, and drop the system's paint still on its way.
    PaintNow,
}

impl Redraw {
    // Lumen patch: a display tick may draw a frame while a real paint is
    // still queued. Only consume the move the tick is standing in for.
    #[cfg(target_os = "macos")]
    pub(in crate::window) fn take_pointer(state: &std::cell::Cell<Self>) -> bool {
        if state.get() != Self::Pointer { return false; }
        state.set(Self::Idle);
        true
    }

    pub(in crate::window) fn step(self, event: RedrawEvent) -> (Redraw, RedrawEffect) {
        use {Redraw::*, RedrawEffect as E, RedrawEvent::*};
        match (self, event) {
            // Lumen patch: only a pending pointer frame can be compared before
            // acquiring a drawable. AppKit never holds asks made during a paint.
            #[cfg(target_os = "macos")]
            (Idle, PointerMoved) => (Pointer, E::None),
            #[cfg(target_os = "macos")]
            (state, PointerMoved) => (state, E::None),
            #[cfg(target_os = "macos")]
            (_, AppKitPaint) => (Idle, E::None),
            // Asked inside the paint: winit would ask the system again before the paint returns.
            (Painting | PaintingAgain, Ask(_)) => (PaintingAgain, E::None),
            // The first ask's time is how long it has waited.
            (Asked { at }, Ask(_)) => (Asked { at }, E::Request),
            #[cfg(target_os = "macos")]
            (Pointer, Ask(now)) => (Asked { at: now }, E::Request),
            (Idle | Wants, Ask(now)) => (Asked { at: now }, E::Request),
            (_, Paint) => (Painting, E::None),
            (Painting, Painted) => (Idle, E::None),
            (PaintingAgain, Painted) => (Wants, E::None),
            (state, Painted) => (state, E::None),
            (Wants, TurnEnds { now, .. }) => (Asked { at: now }, E::Request),
            (Asked { at }, TurnEnds { now, paints: true }) if now >= at + STARVE => (Painting, E::PaintNow),
            (state, TurnEnds { .. }) => (state, E::None),
        }
    }
}

#[cfg(all(test, target_os = "macos"))]
mod mac_pointer_tests {
    use super::{Redraw, RedrawEffect, RedrawEvent::*};
    use std::cell::Cell;

    #[test]
    fn moves_coalesce_and_only_a_display_wait_needs_to_requeue_one() {
        let state = Cell::new(Redraw::Idle);
        for _ in 0..2 {
            for _ in 0..8 {
                let (next, effect) = state.get().step(PointerMoved);
                assert_eq!((next, effect), (Redraw::Pointer, RedrawEffect::None));
                state.set(next);
            }
            assert!(Redraw::take_pointer(&state));
            assert_eq!(state.get(), Redraw::Idle);
            assert!(!Redraw::take_pointer(&state));
        }
    }

    #[test]
    fn requested_and_unsolicited_paints_win_in_either_order() {
        let now = crate::time::now();
        let asked = Redraw::Asked { at: now };
        assert_eq!(Redraw::Pointer.step(Ask(now)), (asked, RedrawEffect::Request));
        assert_eq!(asked.step(PointerMoved), (asked, RedrawEffect::None));
        let state = Cell::new(asked);
        assert!(!Redraw::take_pointer(&state));
        assert_eq!(state.get(), asked);
        for pending in [Redraw::Idle, Redraw::Pointer, asked] {
            let (next, effect) = pending.step(AppKitPaint);
            assert_eq!((next, effect), (Redraw::Idle, RedrawEffect::None));
            assert_eq!(next.step(Ask(now)), (asked, RedrawEffect::Request));
            assert_eq!(next.step(PointerMoved), (Redraw::Pointer, RedrawEffect::None));
        }
    }
}
