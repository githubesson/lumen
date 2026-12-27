import { useLayoutEffect, useMemo, useRef, useState } from "react";
import { flushSync } from "react-dom";
import type { TrackListItem } from "../../api";
import { findScrollParent } from "../../lib/useWindowedSlice";

// Keep a single page fully searchable with browser Find.
const WHOLE_GRID_MAX = 100;
const OVERSCAN = 2;

interface GridSize {
  width: number;
  strides: number[];
  badge: number;
  gap: number;
}

// Let CSS Grid size the columns. Their fractional widths (and hence their
// square covers) can differ. The end of the artist line gives the height
// before any badge, even in a row stretched by a neighbour's badge.
function measure(grid: HTMLElement): GridSize {
  const style = getComputedStyle(grid);
  const columns = style.gridTemplateColumns.split(" ").length;
  const cards = grid.querySelectorAll<HTMLElement>(".card");
  const gap = parseFloat(style.rowGap);
  const bottom = parseFloat(getComputedStyle(cards[0]).paddingBottom);
  const strides = Array.from({ length: columns }, (_, i) => {
    const card = cards[i] ?? cards[0];
    const text = card.querySelector(".card-sub")!;
    return text.getBoundingClientRect().bottom - card.getBoundingClientRect().top + bottom + gap;
  });
  const badge = grid.querySelector(".badge")?.parentElement?.getBoundingClientRect().height ?? 0;
  return { width: grid.clientWidth, strides, badge, gap };
}

// Only recomputed for new data or sizing. Each row is as tall as its tallest
// card. The final offset includes one trailing gap, like every other stride.
function rowOffsets(tracks: TrackListItem[], { strides, badge }: GridSize) {
  const offsets = [0];
  for (let i = 0; i < tracks.length; i += strides.length) {
    let height = 0;
    for (let col = 0; col < strides.length && i + col < tracks.length; col++) {
      height = Math.max(height, strides[col] + (tracks[i + col].source === "tidal" ? badge : 0));
    }
    offsets.push(offsets[offsets.length - 1] + height);
  }
  return offsets;
}

function rowAt(offsets: number[], y: number) {
  let lo = 0, hi = offsets.length - 1;
  while (lo + 1 < hi) {
    const mid = Math.floor((lo + hi) / 2);
    if (offsets[mid] <= y) lo = mid;
    else hi = mid;
  }
  return lo;
}

interface ScrollAnchor {
  tracks: TrackListItem[];
  index: number;
  rowY: number;
  viewportTop: number;
}

// Follow a group shifted by insertions or removals above the viewport.
// If an edit moved just this song away from both neighbours, stay at the
// old position with the surrounding songs.
function anchorIndex({ tracks: previous, index }: ScrollAnchor, tracks: TrackListItem[]) {
  const id = previous[index].id;
  if (tracks[index]?.id === id) return index;
  const moved = tracks.findIndex(t => t.id === id);
  if (moved < 0) return index;
  const sameBefore = index > 0 && previous[index - 1].id === tracks[moved - 1]?.id;
  const sameAfter = index + 1 < previous.length && previous[index + 1].id === tracks[moved + 1]?.id;
  return sameBefore || sameAfter ? moved : index;
}

export function useTrackGrid(tracks: TrackListItem[], error: string | null) {
  const ref = useRef<HTMLDivElement>(null);
  const whole = tracks.length <= WHOLE_GRID_MAX || typeof ResizeObserver === "undefined";
  const [size, setSize] = useState<GridSize | null>(null);
  const [viewportHeight, setViewportHeight] = useState(0);
  const anchor = useRef<ScrollAnchor | null>(null);
  const [range, setRange] = useState({ start: 0, end: 0 });
  const [held, hold] = useState<string>();
  const firstId = tracks[0]?.id;
  const firstBadge = useMemo(() => tracks.findIndex(t => t.source === "tidal"), [tracks]);
  const focused = useMemo(() => held ? tracks.findIndex(t => t.id === held) : -1, [tracks, held]);
  const offsets = useMemo(() => size && !whole ? rowOffsets(tracks, size) : null, [tracks, size, whole]);

  // Start measuring only for long grids. Keep the measurements current
  // when a sort temporarily takes us back to one page.
  const needsMeasurement = !whole || size !== null;
  useLayoutEffect(() => {
    const grid = ref.current;
    if (!needsMeasurement || !grid) return;
    const scroller = findScrollParent(grid);
    const update = () => {
      setViewportHeight(scroller?.clientHeight ?? window.innerHeight);
      const next = measure(grid);
      if (!next.strides[0]) return;
      setSize(prev => {
        if (!prev || prev.width !== next.width || prev.badge !== next.badge ||
            prev.gap !== next.gap || prev.strides.length !== next.strides.length) return next;
        return next.strides.every((step, i) => step === prev.strides[i]) ? prev : next;
      });
    };
    update();
    // Commit the new window before the old margins paint in new columns.
    // The scroller and cover size are independent of our row margins.
    // Observing the grid's own height here would cause a resize loop.
    const measureBeforePaint = () => flushSync(update);
    const observer = new ResizeObserver(measureBeforePaint);
    observer.observe(scroller ?? document.documentElement);
    observer.observe(grid.querySelector(".card-art")!);
    // On a phone, density can change just the row gap, leaving both
    // observed boxes the same size.
    const density = new MutationObserver(measureBeforePaint);
    density.observe(document.documentElement, { attributeFilter: ["data-density"] });
    return () => {
      observer.disconnect();
      density.disconnect();
    };
  }, [needsMeasurement, firstBadge, firstId]);

  useLayoutEffect(() => {
    const grid = ref.current;
    // A new sort starts over with one unwindowed page. Never carry the
    // previous order's position into that page or a later page of it.
    if (!grid || !offsets || !size) {
      anchor.current = null;
      return;
    }
    const scroller = findScrollParent(grid);
    const columns = size.strides.length;
    const viewportTop = () => (scroller?.getBoundingClientRect().top ?? 0) - grid.getBoundingClientRect().top;
    // The error banner above the grid can move it even with unchanged data.
    const saved = anchor.current;
    if (scroller && saved) {
      const index = anchorIndex(saved, tracks);
      if (index < tracks.length) {
        const rowY = offsets[Math.floor(index / columns)] - viewportTop();
        if (rowY !== saved.rowY) scroller.scrollTop += rowY - saved.rowY;
        anchor.current = { tracks, index, rowY: saved.rowY, viewportTop: viewportTop() };
      } else {
        anchor.current = null;
      }
    }

    const update = () => {
      const top = viewportTop();
      // Keep the same song through a resize drag, even if it is no longer
      // first in its row. Track the viewport relative to the grid because
      // the toolbar wrapping can change scrollTop without moving the grid.
      if (scroller && top !== anchor.current?.viewportTop) {
        const row = rowAt(offsets, top + size.gap);
        anchor.current = top > 0
          ? { tracks, index: row * columns, rowY: offsets[row] - top, viewportTop: top }
          : null;
      }
      const bottom = top + viewportHeight;
      const start = Math.max(0, rowAt(offsets, top) - OVERSCAN);
      const end = Math.min(offsets.length - 1, rowAt(offsets, bottom) + 1 + OVERSCAN);
      setRange(prev => prev.start === start && prev.end === end ? prev : { start, end });
    };
    update();
    // Like Up next, fill the new viewport before a long jump can paint.
    const scroll = () => {
      // A queued scroll can run after the toolbar wraps but before the
      // resize observer updates the columns. Preserve the last valid anchor.
      if (grid.clientWidth === size.width) flushSync(update);
    };
    const target = scroller ?? window;
    target.addEventListener("scroll", scroll, { passive: true });
    return () => target.removeEventListener("scroll", scroll);
  }, [offsets, size, tracks, viewportHeight, error]);

  // When paging through Grid, leave the first page in place for measurement.
  // Switching from List only needs a sample and enough space to keep its
  // scroll position until the measured rows replace it before paint.
  const [sample] = useState(whole ? WHOLE_GRID_MAX : 20);
  const measuring = !whole && !size;
  if (whole) {
    return { ref, hold, measuring, windowed: false, cards: tracks.map((_, index) => ({ index, skipped: 0 })) };
  }

  // Keep the ends for Tab entry, the first badge to measure, and the focus
  // or menu anchor and its neighbours for Tab and Shift+Tab after a scroll.
  const columns = size?.strides.length ?? 1;
  const rows = new Set<number>([0, Math.floor((tracks.length - 1) / columns)]);
  for (const i of [firstBadge, focused - 1, focused, focused + 1]) {
    if (i >= 0 && i < tracks.length) rows.add(Math.floor(i / columns));
  }
  const { start, end } = offsets ? range : { start: 0, end: sample };
  for (let i = start; i < end; i++) rows.add(i);

  // The same top margin on each card in a row stands in for omitted rows.
  // Keep the cards in one flat, keyed list so resizing doesn't lose focus.
  const cards = [];
  let previous = -1;
  for (const row of [...rows].sort((a, b) => a - b)) {
    const skipped = offsets ? offsets[row] - offsets[previous + 1] : 0;
    for (let i = row * columns; i < Math.min(tracks.length, (row + 1) * columns); i++) {
      cards.push({ index: i, skipped });
    }
    previous = row;
  }
  return { ref, cards, hold, measuring, windowed: true };
}
