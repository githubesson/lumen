import { useLayoutEffect, useMemo, useRef, useState } from "react";
import { flushSync } from "react-dom";
import type { TrackListItem } from "../../api";
import { findScrollParent } from "../../lib/useWindowedSlice";

// Keep a single page fully searchable with browser Find.
const WHOLE_GRID_MAX = 100;
const OVERSCAN = 2;

interface GridSize {
  strides: number[];
  badge: number;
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
  return { strides, badge };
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

export function useTrackGrid(tracks: TrackListItem[]) {
  const ref = useRef<HTMLDivElement>(null);
  const whole = tracks.length <= WHOLE_GRID_MAX || typeof ResizeObserver === "undefined";
  const [size, setSize] = useState<GridSize | null>(null);
  const [range, setRange] = useState({ start: 0, end: 0 });
  const [held, hold] = useState<string>();
  const firstBadge = useMemo(() => tracks.findIndex(t => t.source === "tidal"), [tracks]);
  const focused = useMemo(() => held ? tracks.findIndex(t => t.id === held) : -1, [tracks, held]);
  const offsets = useMemo(() => size && !whole ? rowOffsets(tracks, size) : null, [tracks, size, whole]);

  useLayoutEffect(() => {
    const grid = ref.current;
    if (whole || !grid) return;
    const update = () => {
      const next = measure(grid);
      if (!next.strides[0]) return;
      setSize(prev => {
        if (!prev || prev.badge !== next.badge || prev.strides.length !== next.strides.length) return next;
        return next.strides.every((step, i) => step === prev.strides[i]) ? prev : next;
      });
    };
    update();
    const observer = new ResizeObserver(update);
    observer.observe(grid);
    observer.observe(grid.querySelector(".card")!);
    return () => observer.disconnect();
  }, [whole, firstBadge]);

  useLayoutEffect(() => {
    const grid = ref.current;
    if (!grid || !offsets) return;
    const scroller = findScrollParent(grid);
    const update = () => {
      const top = (scroller?.getBoundingClientRect().top ?? 0) - grid.getBoundingClientRect().top;
      const bottom = top + (scroller?.clientHeight ?? window.innerHeight);
      const start = Math.max(0, rowAt(offsets, top) - OVERSCAN);
      const end = Math.min(offsets.length - 1, rowAt(offsets, bottom) + 1 + OVERSCAN);
      setRange(prev => prev.start === start && prev.end === end ? prev : { start, end });
    };
    update();
    // Like Up next, fill the new viewport before a long jump can paint.
    const scroll = () => flushSync(update);
    const target = scroller ?? window;
    target.addEventListener("scroll", scroll, { passive: true });
    const observer = new ResizeObserver(update);
    observer.observe(scroller ?? document.documentElement);
    return () => {
      target.removeEventListener("scroll", scroll);
      observer.disconnect();
    };
  }, [offsets]);

  // When paging through Grid, leave the first page in place for measurement.
  // Switching from List only needs a sample and enough space to keep its
  // scroll position until the measured rows replace it before paint.
  const [sample] = useState(whole ? WHOLE_GRID_MAX : 20);
  const measuring = !whole && !size;
  if (whole) {
    return { ref, hold, measuring, cards: tracks.map((_, index) => ({ index, skipped: 0 })) };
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
  return { ref, cards, hold, measuring };
}
