//! Rune clamps resize requests to the normal window's 640×480 minimum.
//! Resize the borderless NSWindow directly so the frame and constraints
//! change together, without relaxing that minimum for ordinary resizes.

use objc2::{MainThreadMarker, rc::Retained};
use objc2_app_kit::{NSApplication, NSWindow};
use objc2_foundation::{NSPoint, NSRect, NSSize};

use super::{
    MINI_PLAYER_PANEL_SIZE, MINI_PLAYER_SIZE, PanelAnchor, Rect, bounds_around_center, panel_anchor, panel_bounds,
    physical, with,
};

pub(super) struct Normal {
    frame: NSRect,
    min: NSSize,
    max: NSSize,
}

fn window() -> Option<Retained<NSWindow>> {
    let number = with(|s| s.handle.as_ref()?.window_number())?;
    NSApplication::sharedApplication(MainThreadMarker::new()?).windowWithWindowNumber(number as isize)
}

// AppKit uses bottom-up points. The shared placement helpers use top-down
// pixels. Flip both rectangles around the same origin, including on screens
// to the left of or below the primary display.
fn pixels(frame: NSRect, scale: f64) -> Rect {
    let (w, h) = physical((frame.size.width, frame.size.height), scale);
    Rect { x: (frame.origin.x * scale).round() as i32, y: -(frame.origin.y * scale).round() as i32 - h, w, h }
}

fn points(rect: Rect, scale: f64) -> NSRect {
    NSRect::new(
        NSPoint::new(rect.x as f64 / scale, -(rect.y + rect.h) as f64 / scale),
        NSSize::new(rect.w as f64 / scale, rect.h as f64 / scale),
    )
}

fn geometry(win: &NSWindow) -> Option<(Rect, Rect, f64)> {
    let scale = win.backingScaleFactor();
    Some((pixels(win.frame(), scale), pixels(win.screen()?.visibleFrame(), scale), scale))
}

fn apply(win: &NSWindow, frame: NSRect, min: NSSize, max: NSSize) {
    // Drop the old lower limit first. Either dimension may be shrinking
    // while the other grows, e.g. entering mini from a narrow window.
    win.setContentMinSize(NSSize::ZERO);
    win.setContentMaxSize(max);
    win.setContentMinSize(min);
    win.setFrame_display(frame, false);
}

pub(super) fn set_mini(enabled: bool) -> Option<()> {
    let win = window()?;
    if enabled {
        let (bounds, area, scale) = geometry(&win)?;
        let frame = points(bounds_around_center(bounds, physical(MINI_PLAYER_SIZE, scale), area), scale);
        let normal = Normal { frame: win.frame(), min: win.contentMinSize(), max: win.contentMaxSize() };
        with(|s| s.normal_bounds = Some(normal));
        apply(&win, frame, frame.size, frame.size);
    } else {
        let normal = with(|s| s.normal_bounds.take())?;
        apply(&win, normal.frame, normal.min, normal.max);
    }
    Some(())
}

pub(super) fn anchor() -> Option<PanelAnchor> {
    let win = window()?;
    let (bounds, area, scale) = geometry(&win)?;
    Some(panel_anchor(bounds, physical(MINI_PLAYER_PANEL_SIZE, scale).1, area))
}

pub(super) fn resize_mini(size: (f64, f64), anchor: PanelAnchor, open: bool) -> Option<()> {
    let win = window()?;
    let (bounds, area, scale) = geometry(&win)?;
    let frame = points(panel_bounds(bounds, physical(size, scale), anchor, area, open), scale);
    apply(&win, frame, frame.size, frame.size);
    Some(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn mini_panel_grows_up_from_the_bottom_of_a_retina_display() {
        let screen = NSRect::new(NSPoint::new(-1440.0, -900.0), NSSize::new(1440.0, 875.0));
        let mini = NSRect::new(NSPoint::new(-1100.5, -890.0), NSSize::new(780.0, 184.0));
        let area = pixels(screen, 2.0);
        let bar = pixels(mini, 2.0);
        let panel = physical(MINI_PLAYER_PANEL_SIZE, 2.0);
        let anchor = panel_anchor(bar, panel.1, area);
        assert_eq!(anchor, PanelAnchor::Bottom);
        let expanded = panel_bounds(bar, panel, anchor, area, true);
        assert_eq!(points(expanded, 2.0), NSRect::new(mini.origin, NSSize::new(780.0, 344.0)));
        let closed = panel_bounds(expanded, physical(MINI_PLAYER_SIZE, 2.0), anchor, area, false);
        assert_eq!(points(closed, 2.0), mini);
    }
}
