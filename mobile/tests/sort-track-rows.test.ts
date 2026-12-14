import { expect, it, vi } from "vitest";
import { compareSortableTracks, sortForDisplay } from "@music-library/core";
import { sortTrackRows } from "../lib/sort-track-rows";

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
