use super::*;
use crate::{Cursor, PointerPress, el, text};

#[test]
fn same_region_preserves_the_point_and_cursor_but_never_skips_capture_or_an_invalidation() {
    let cursor = Cursor::Image(crate::cursor::CELL);
    let mut rt = Runtime::new((), |_, _| {
        el().w_full().h_full().cursor(Cursor::Image(crate::cursor::CELL)).on_press(|_: &mut ()| {})
            .child(el().size(40.0, 40.0).hover(Color::WHITE).hover_alone())
    }, (100.0, 100.0), Env::new(true, 1.0));
    rt.frame(0.0);
    assert!(!rt.core().same_pointer_region(20.0, 20.0));
    rt.pointer_move(20.0, 20.0);
    rt.frame(0.0);
    assert!(rt.core().same_pointer_region(39.99, 20.0));
    assert!(!rt.core().same_pointer_region(40.0, 20.0), "paint-only hover edge");
    assert!(!rt.core().same_pointer_region(-1.0, 20.0));
    rt.pointer_move(30.0, 20.0);
    assert!(rt.rests());
    assert_eq!(rt.pointer(), Some((30.0, 20.0)));
    assert_eq!(rt.cursor(), cursor);
    rt.pointer_down(30.0, 20.0);
    rt.frame(0.0);
    assert!(!rt.core().same_pointer_region(32.0, 20.0));
    rt.pointer_up(30.0, 20.0);
    rt.frame(0.0);
    rt.pointer_move(31.0, 20.0);
    rt.frame(0.0);
    assert!(rt.core().same_pointer_region(32.0, 20.0));
    rt.set_viewport((110.0, 100.0), 1.0);
    assert!(!rt.core().same_pointer_region(32.0, 20.0));
}

#[test]
fn shared_hover_must_settle_and_have_no_completion_to_deliver() {
    for token in [0, 7] {
        let mut rt = Runtime::new(token, |&token, _| {
            let enter = Anim { token, ..Anim::new(rune_motion::Curve::linear(0.12)) };
            el().w_full().h_full().hover_motion_within(enter, Anim::INSTANT)
                .child(el().size(40.0, 40.0).hover_group_shared("row"))
        }, (100.0, 100.0), Env::new(true, 1.0));
        rt.frame(0.0);
        rt.pointer_move(20.0, 20.0);
        rt.frame(0.01);
        assert!(!rt.core().same_pointer_region(21.0, 20.0), "the hover is still moving");
        rt.frame(0.5);
        assert!(rt.rests());
        assert_eq!(rt.core().same_pointer_region(21.0, 20.0), token == 0);
        assert!(!rt.core().same_pointer_region(41.0, 20.0), "left the shared group");
    }
}

#[test]
fn a_move_inside_the_same_hit_can_still_queue_work() {
    let mut rt = Runtime::new(Vec::<PointerPress>::new(), |_, _| {
        el().on_pointer_move(|seen: &mut Vec<PointerPress>, p| seen.push(p))
    }, (100.0, 100.0), Env::new(true, 1.0));
    rt.frame(0.0);
    rt.pointer_move(20.0, 20.0);
    rt.frame(0.0);
    assert!(rt.core().same_pointer_region(30.0, 20.0));
    rt.pointer_move(30.0, 20.0);
    assert!(!rt.rests(), "the host must still request a frame after delivery");
    rt.frame(0.0);
    assert_eq!(rt.state, [PointerPress { x: 20.0, y: 20.0 }, PointerPress { x: 30.0, y: 20.0 }]);
}

#[test]
fn links_inside_one_selectable_hit_have_distinct_hover_paint() {
    let mut rt = Runtime::new((), |_, _| {
        text("first second").selectable(true)
            .link(crate::Link::new(0..5, "a")).link(crate::Link::new(6..12, "b"))
            .on_link(|_: &mut (), _, _| {})
    }, (200.0, 100.0), Env::new(true, 1.0));
    rt.frame(0.0);
    let i = rt.tree.nodes.iter().position(|n| n.text.is_some()).unwrap();
    let boxes = rt.link_boxes(i, rt.drawn_box(i));
    let center = |r: [f32; 4]| ((r[0] + r[2]) * 0.5, (r[1] + r[3]) * 0.5);
    let (x, y) = center(boxes[0].1);
    let (x2, y2) = center(boxes[1].1);
    rt.pointer_move(x, y);
    rt.frame(0.0);
    assert!(rt.core().same_pointer_region(x + 1.0, y));
    assert!(!rt.core().same_pointer_region(x2, y2));
}

#[test]
fn help_waits_and_live_updates_need_frames() {
    let mut rt = Runtime::new((), |_, _| {
        el().w_full().h_full().child(el().size(40.0, 20.0).help("Copy"))
    }, (200.0, 100.0), Env::new(true, 1.0));
    rt.frame(0.0);
    rt.pointer_move(70.0, 10.0);
    rt.frame(0.0);
    assert!(rt.core().same_pointer_region(80.0, 10.0));
    assert!(!rt.core().same_pointer_region(10.0, 10.0));
    rt.pointer_move(10.0, 10.0);
    rt.frame(0.0);
    assert!(!rt.core().same_pointer_region(11.0, 10.0));
    rt.frame(rt.help_delay + 0.5);
    assert!(rt.help_tooltip().is_some());
    rt.frame(0.5);
    assert!(rt.core().same_pointer_region(11.0, 10.0));
    rt.live_notifier()();
    assert!(!rt.core().same_pointer_region(11.0, 10.0));
}
