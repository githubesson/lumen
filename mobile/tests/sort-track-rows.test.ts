import { act, createElement, useState } from "react";
import { expect, it, vi } from "vitest";
import { compareSortableTracks, sortForDisplay, type SortKey } from "@music-library/core";
import { sortTrackRows, useSortedTrackRows, useSortedTracks } from "../lib/sort-track-rows";
import { mountHeadless } from "./fixtures/headless-root";

const tracks = ["🔥 Song 10", "🎵", "Song 2", "Écho", "Echo", "Song 1"].map((title, i) => ({
  title, duration_ms: i % 2, play_count: i % 3,
}));

it("matches display ordering for emoji, accents, numbers and secondary ties", () => {
  for (const key of ["title", "duration", "plays"] as const) {
    for (const asc of [false, true]) {
      const expected = sortForDisplay(tracks, key, asc, (a, b) => compareSortableTracks(a, b, key));
      expect(sortTrackRows(tracks, key, asc, (track) => track)).toEqual(expected);
    }
  }
});

it("skips custom order and normalizes titles only once and only when needed", () => {
  const title = vi.fn((i: number) => String(i));
  const rows = tracks.map((_, i) => ({ duration_ms: i, get title() { return title(i); } }));
  const unwrap = vi.fn((track: typeof rows[number]) => track);
  expect(sortTrackRows(rows, "custom", true, unwrap)).toBe(rows);
  expect(unwrap).not.toHaveBeenCalled();
  sortTrackRows(rows, "duration", false, unwrap);
  expect(title).not.toHaveBeenCalled();
  sortTrackRows(rows, "title", true, unwrap);
  expect(title).toHaveBeenCalledTimes(rows.length);
});

it("reuses just the current ascending order and reverses ties without mutating either array", async () => {
  const a = { id: "a", title: "Same", duration_ms: 2 };
  const b = { id: "b", title: "Same", duration_ms: 1 };
  const c = { id: "c", title: "First", duration_ms: 3 };
  const original = [a, b, c];
  const wrapped = original.map((entry) => ({ entry }));
  const unwrap = vi.fn((row: typeof wrapped[number]) => row.entry);
  type View = { rows: typeof original; key: SortKey; asc: boolean };
  let update!: (view: View) => void;
  let displayed!: typeof original;
  let playlist!: typeof wrapped;
  function List() {
    const [{ rows, key, asc }, setView] = useState<View>({ rows: original, key: "title", asc: true });
    update = setView;
    displayed = useSortedTracks(rows, key, asc);
    playlist = useSortedTrackRows(wrapped, key, asc, unwrap);
    return null;
  }
  const show = (key: SortKey, asc: boolean, rows = original) => act(() => update({ rows, key, asc }));
  const unmount = await mountHeadless(createElement(List));
  try {
    const ascending = displayed;
    expect(ascending).toEqual([c, a, b]);
    expect(unwrap).toHaveBeenCalled();
    unwrap.mockClear();
    await show("title", false);
    expect(displayed).toEqual([b, a, c]);
    expect(playlist).toEqual([wrapped[1], wrapped[0], wrapped[2]]);
    expect(ascending).toEqual([c, a, b]);
    await show("title", true);
    expect(displayed).toBe(ascending);
    expect(unwrap).not.toHaveBeenCalled();

    await show("duration", false);
    expect(unwrap).toHaveBeenCalled();
    expect(displayed).toEqual([c, a, b]);
    const edited = { ...b, duration_ms: 4 };
    await show("duration", false, [a, edited, c]);
    expect(displayed).toEqual([edited, c, a]);

    await show("custom", false);
    expect(displayed).toBe(original);
    expect(playlist).toBe(wrapped);
    expect(original).toEqual([a, b, c]);
  } finally {
    await unmount();
    vi.unstubAllGlobals();
  }
});
