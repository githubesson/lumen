//! A window's memory at rest. Between frames the renderer keeps what the next one may reuse:
//! spare layer targets (`render::layers`, up to 32 MiB) and `El::cache` textures no layer drew
//! last frame (up to the cache budget), which the screen on show doesn't use; and the scratch
//! targets of its layers, its backdrop copies and blur pyramid, and returned staging chunks (up to
//! 4 MiB), which each of its frames uses again.
//!
//! A settled view unchanged for [`REST_AFTER`] (or [`PRESSED_AFTER`] while the system says
//! memory is low) gives back the first kind. Live clock repaints can continue meanwhile.
//!
//! A window that can't be seen (hidden, minimised, covered whole) gives back both: the frame that
//! shows it again makes its targets afresh.
//!
//! Either way the runtime's caches go back to what the screen on show uses: text layouts the last
//! two commits didn't use and their glyph runs (`TextSystem::rest`), images no element showed in
//! the last frame and the CPU copies of pages left empty (`ImageAtlas::rest`). Then the app's
//! `App::on_rest` runs, for its own caches.

use std::time::Duration;

use crate::machine::Effects;
use crate::time::Instant;

/// How long a view stays settled before it gives back what its screen doesn't use.
pub(in crate::window) const REST_AFTER: Duration = Duration::from_secs(10);
/// The same while the system says memory is low.
pub(in crate::window) const PRESSED_AFTER: Duration = Duration::from_secs(1);

/// What the renderer may hold that a rest gives back.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(in crate::window) enum Rest {
    /// Nothing: nothing drawn since the window opened, or since it went out of sight.
    #[default]
    Rested,
    /// Gives back what the screen doesn't use at `due`, unless the view changes first.
    Drawing { due: Instant },
    /// Gave that back; holds only what the screen on show draws into.
    Idle,
}

/// What happened to the window.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(in crate::window) enum RestEvent {
    /// A frame reached the screen at `now`; `low` is the system saying memory is low.
    Drew { now: Instant, low: bool },
    /// Lumen patch: two settled frames with no intervening view commit.
    Repainted { now: Instant, low: bool },
    /// Hidden, minimised, or covered whole.
    Unseen,
    /// The loop woke at `now`.
    Woke { now: Instant },
}

/// What a transition asks for (`Host::give_back`).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(in crate::window) enum RestEffect {
    /// What the screen on show doesn't use.
    GiveBackUnused,
    /// Everything the renderer keeps between frames.
    GiveBackAll,
}

impl Rest {
    /// When the loop must wake to give back.
    pub(in crate::window) fn deadline(self) -> Option<Instant> {
        match self {
            Rest::Drawing { due } => Some(due),
            Rest::Rested | Rest::Idle => None,
        }
    }
}

/// A new view or animation sets the deadline afresh. Passing the deadline gives back
/// what the screen doesn't use, once; going out of sight gives back everything, once.
pub(in crate::window) fn step(state: &mut Rest, event: RestEvent) -> Effects<RestEffect> {
    use RestEvent as E;
    match (*state, event) {
        (Rest::Idle, E::Repainted { .. }) => Effects::none(),
        (Rest::Drawing { due }, E::Repainted { now, low }) => {
            if low { *state = Rest::Drawing { due: due.min(now + PRESSED_AFTER) }; }
            Effects::none()
        }
        (_, E::Drew { now, low }) | (Rest::Rested, E::Repainted { now, low }) => {
            *state = Rest::Drawing { due: now + if low { PRESSED_AFTER } else { REST_AFTER } };
            Effects::none()
        }
        (Rest::Drawing { due }, E::Woke { now }) if now >= due => { *state = Rest::Idle; Effects::one(RestEffect::GiveBackUnused) }
        (Rest::Drawing { .. } | Rest::Idle, E::Unseen) => { *state = Rest::Rested; Effects::one(RestEffect::GiveBackAll) }
        (Rest::Drawing { .. } | Rest::Idle | Rest::Rested, E::Woke { .. }) | (Rest::Rested, E::Unseen) => Effects::none(),
    }
}

/// Whether the system says memory is low (Windows' low-memory resource notification).
#[cfg(target_os = "windows")]
#[allow(unsafe_code)]
pub(in crate::window) fn low_memory() -> bool {
    use windows_sys::Win32::System::Memory::{CreateMemoryResourceNotification, LowMemoryResourceNotification, QueryMemoryResourceNotification};
    static EVENT: std::sync::OnceLock<usize> = std::sync::OnceLock::new();
    // SAFETY: the notification handle is made once and never closed; the query writes one BOOL.
    let event = *EVENT.get_or_init(|| unsafe { CreateMemoryResourceNotification(LowMemoryResourceNotification) } as usize);
    let mut low = 0;
    // SAFETY: as above.
    event != 0 && unsafe { QueryMemoryResourceNotification(event as _, &mut low) } != 0 && low != 0
}

#[cfg(not(target_os = "windows"))]
pub(in crate::window) fn low_memory() -> bool { false }

#[test]
fn clock_repaints_let_the_view_rest_once_and_a_new_view_rearms_it() {
    let start = crate::time::now();
    let mut state = Rest::default();
    let _ = step(&mut state, RestEvent::Drew { now: start, low: false });
    for secs in 1..=12 {
        let now = start + Duration::from_secs(secs);
        assert!(step(&mut state, RestEvent::Repainted { now, low: false }).is_empty());
        let effects = step(&mut state, RestEvent::Woke { now });
        if secs == REST_AFTER.as_secs() {
            assert_eq!(effects, Effects::one(RestEffect::GiveBackUnused));
        } else {
            assert!(effects.is_empty());
        }
    }
    let now = start + Duration::from_secs(13);
    let _ = step(&mut state, RestEvent::Drew { now, low: false });
    assert_eq!(state.deadline(), Some(now + REST_AFTER));
    let _ = step(&mut state, RestEvent::Repainted { now, low: true });
    assert_eq!(state.deadline(), Some(now + PRESSED_AFTER));
    assert_eq!(step(&mut state, RestEvent::Unseen), Effects::one(RestEffect::GiveBackAll));
    assert!(step(&mut state, RestEvent::Unseen).is_empty());
}
