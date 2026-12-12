//! `ShelfScroller.tsx` and `lib/useScrollEdges.ts` (`home.css`): a row of
//! cards that scrolls sideways without a scrollbar. Its edges fade wherever
//! there's more to scroll to, and while it's hovered round arrow buttons page
//! through it (most of a screen per press).

use std::cell::{Cell, RefCell};
use std::collections::HashMap;
use std::rc::Rc;

use rune::{Cursor, El, Live, ScrollPos, el, row};

use crate::app::App;
use crate::theme::Theme;
use crate::ui::{ico, icons as i, motion};
use crate::ui::ShadowMd;

/// `--shelf-col`: a card's width in a shelf.
pub const SHELF_COL: f32 = 168.0;
/// `--shelf-fade`.
const FADE: f32 = 48.0;

/// Each shelf's scroll position and edge flags, by key. The scroll
/// callback updates them without a view run; the arrows read them.
#[derive(Default)]
pub struct Shelves {
    map: RefCell<HashMap<String, Edges>>,
}

#[derive(Clone)]
struct Edges {
    /// offset, max, viewport width.
    pos: Rc<Cell<[f32; 3]>>,
    back: Live<f32>,
    forward: Live<f32>,
}

impl Shelves {
    fn edges(&self, key: &str) -> Edges {
        self.map
            .borrow_mut()
            .entry(key.to_string())
            .or_insert_with(|| Edges { pos: Rc::new(Cell::new([0.0; 3])), back: Live::new(0.0), forward: Live::new(0.0) })
            .clone()
    }
}

// Keep at least a page of cards to either side for arrows, key navigation
// and momentum. Change the range only on crossing a page boundary. An old
// scroll position may outlive its artist or a discography filter change.
fn window(count: usize, stride: f32, [offset, _, width]: [f32; 3]) -> std::ops::Range<usize> {
    let page = ((width / stride).ceil() as usize).max(8);
    let first = ((offset / stride) as usize).min(count.saturating_sub(page));
    let block = first / page * page;
    block.saturating_sub(page)..(block + 3 * page).min(count)
}

/// `ShelfScroller`: the artist's discography can be thousands of cards long.
/// Preserve its entire scroll extent without building every offscreen card.
pub fn shelf(app: &App, t: &Theme, key: &str, label: &str, count: usize, build: impl Fn(usize) -> El) -> El {
    let edges = app.widgets.shelves.edges(key);
    let stride = SHELF_COL + t.gap();
    let range = if count > 32 { window(count, stride, edges.pos.get()) } else { 0..count };
    let mut strip = row().gap(t.gap()).pb(8.0).pl(range.start as f32 * stride).pr((count - range.end) as f32 * stride);
    for i in range.clone() {
        let slot = el().w(SHELF_COL).min_w(SHELF_COL);
        let slot = if count > 32 { slot.key(format!("slot-{i}")) } else { slot };
        strip = strip.child(slot.child(build(i)));
    }
    let watch = || {
        let pos = edges.pos.clone();
        let mounted = range.clone();
        move |_: &mut App, _: [f32; 4], tx: &mut rune::Tx| {
            // Rune updates the scroll watcher before reporting layout.
            if mounted == window(count, stride, pos.get()) {
                tx.live_only();
            }
        }
    };
    if count > 32 {
        // The strip moves on scroll, while the viewport changes on resize.
        strip = strip.on_layout_tx(watch());
    }
    let shelf = scroller(t, key, label, strip, SHELF_COL, &edges);
    if count > 32 { shelf.on_layout_tx(watch()) } else { shelf }
}

/// Replay's short shelves use a custom card width and bottom padding.
pub fn shelf_pb(app: &App, t: &Theme, key: &str, label: &str, cards: Vec<El>, col: f32, pad_bottom: f32) -> El {
    let mut strip = row().gap(t.gap()).pb(pad_bottom);
    for c in cards {
        strip = strip.child(el().w(col).min_w(col).child(c));
    }
    scroller(t, key, label, strip, col, &app.widgets.shelves.edges(key))
}

fn scroller(t: &Theme, key: &str, label: &str, strip: El, col: f32, edges: &Edges) -> El {
    let viewport_key = format!("{key}-shelf");
    let feed = edges.clone();
    let viewport = row()
        .key(viewport_key.clone())
        .w_full()
        .scroll_x()
        .scroll_edge_fade(FADE)
        .role("group")
        .label(label)
        .on_scroll_offset(move |at: ScrollPos| {
            // A pixel of slack: fractional sizes stop just short of either end.
            feed.pos.set([at.offset[0], at.max[0], at.viewport[0]]);
            feed.back.set(if at.offset[0] > 1.0 { 1.0 } else { 0.0 });
            feed.forward.set(if at.offset[0] < at.max[0] - 1.0 { 1.0 } else { 0.0 });
        })
        .child(strip);
    let arrow = |dir: f32, live: Live<f32>| {
        let pos = edges.pos.clone();
        let vk = viewport_key.clone();
        let glyph = if dir < 0.0 { &i::CHEVRON_LEFT } else { &i::CHEVRON_RIGHT };
        let b = crate::ui::css_border(el(), 1.0, t.c.border, 999.0)
            .key(format!("{key}-arrow-{}", if dir < 0.0 { "back" } else { "forward" }))
            .size(32.0, 32.0)
            .radius(999.0)
            .fill(t.c.popover)
            .center()
            .shadow_md(t)
            .hover(crate::ui::hover_overlay(t.c.popover, t.c.accent))
            .hover_motion(motion::ease(120.0), motion::ease(120.0))
            .cursor(Cursor::Pointer)
            .a11y_hidden()
            .press_scale(0.95)
            .live_opacity(&live)
            .child(ico(glyph, 16.0, t.c.popover_foreground))
            .on_press_tx(move |_: &mut App, tx| {
                let [offset, max, width] = pos.get();
                let to = (offset + dir * width * 0.8).clamp(0.0, max.max(0.0));
                tx.scroll_to(vk.clone(), to, 0.0);
            });
        // Shown while the scroller is hovered, centred on the covers.
        el().group_opacity(0.0, 1.0).child(b)
    };
    let top = col / 2.0 - 16.0;
    el().key(key)
        .w_full()
        .hover_group()
        .hover_motion(motion::ease(150.0), motion::ease(150.0))
        .child(viewport)
        .child(arrow(-1.0, edges.back.clone()).absolute(4.0, top))
        .child(arrow(1.0, edges.forward.clone()).pin(None, Some(top), Some(4.0), None))
}

#[cfg(test)]
mod tests {
    use super::window;

    #[test]
    fn a_long_shelf_keeps_both_neighboring_pages_and_clamps_stale_offsets() {
        for width in [460.0, 956.0, 1800.0, 4096.0] {
            for offset in (0..184_000).step_by(113) {
                let visible = ((width / 184.0_f32).ceil() as usize).max(1);
                let mounted = window(1000, 184.0, [offset as f32, 0.0, width]);
                let first = (offset / 184).min(1000 - visible);
                assert!(mounted.start <= first.saturating_sub(visible));
                assert!(mounted.end >= (first + 2 * visible).min(1000));
                assert!(mounted.len() <= 4 * visible.max(8));
            }
        }
        assert_eq!(window(0, 184.0, [0.0; 3]), 0..0);
        assert!(window(45, 184.0, [92_000.0, 92_000.0, 900.0]).contains(&44));
    }
}
