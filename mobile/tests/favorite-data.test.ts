import { expect, it } from "vitest";
import { favoriteIds, knownFavorites, shareFavoriteRows, summarizeFavorites, updateFavoriteSummary } from "../lib/favorite-data";

const tracks = Array.from({ length: 5000 }, (_, i) => ({
  id: String(i), title: "Song " + i, duration_ms: i,
}));

it("retains unchanged favorites by ID across a prepend, removal and reorder", () => {
  const added = { id: "new", title: "New", duration_ms: 10 };
  const copies = tracks.map((track) => ({ ...track }));
  const prepended = shareFavoriteRows(tracks, [added, ...copies]) as typeof tracks;
  expect(tracks.every((track, i) => prepended[i + 1] === track)).toBe(true);
  const reordered = shareFavoriteRows(prepended, [copies[100], copies[50]]) as typeof tracks;
  expect(reordered[0]).toBe(tracks[100]);
  expect(reordered[1]).toBe(tracks[50]);
  expect(shareFavoriteRows(tracks, copies)).toBe(tracks);
});

it("preserves metadata edits and handles selector results", () => {
  const renamed = { ...tracks[0], title: "Renamed" };
  const updated = shareFavoriteRows(tracks, [renamed, tracks[1]]) as typeof tracks;
  expect(updated[0].title).toBe("Renamed");
  expect(updated[1]).toBe(tracks[1]);
  expect(shareFavoriteRows(false, true)).toBe(true);
  expect(shareFavoriteRows(["a"], ["b"])).toEqual(["b"]);
});

it("derives a deterministic legacy shelf and indexes membership once per snapshot", () => {
  const summary = summarizeFavorites(tracks, "today");
  expect(summary.tracks).toHaveLength(12);
  expect(summary.tracks).toEqual(summarizeFavorites(tracks, "today").tracks);
  expect(summary.tracks).not.toEqual(summarizeFavorites(tracks, "tomorrow").tracks);
  expect(favoriteIds(summary)).toBe(favoriteIds(summary));
  expect(favoriteIds(summary).size).toBe(5000);
  const added = updateFavoriteSummary(summary, { ...tracks[0], id: "new" }, true);
  expect(added.ids[0]).toBe("new");
  expect(added.tracks).toBe(summary.tracks);
  expect(favoriteIds(added).has("new")).toBe(true);
  expect(favoriteIds(summary).has("new")).toBe(false);
});

it("joins offline download snapshots with sampled tracks in favorite order", () => {
  const known = knownFavorites(
    { ids: ["2", "0", "3", "7"], tracks: [tracks[0]] },
    [tracks[3], tracks[2], tracks[4]],
  );
  expect(known).toEqual([tracks[2], tracks[0], tracks[3]]);
});
