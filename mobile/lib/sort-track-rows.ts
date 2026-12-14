import {
  compareSortableTracks,
  sortForDisplay,
  sortTitleKey,
  type SortableTrack,
  type SortKey,
} from "@music-library/core";

/** Normalize once per track per sort, and only for comparisons that need titles. */
export function sortTrackRows<Row>(
  rows: Row[],
  key: SortKey,
  asc: boolean,
  trackOf: (row: Row) => SortableTrack,
): Row[] {
  if (key === "custom") return rows;
  const titles = new Map<SortableTrack, string>();
  function titleKeyOf(track: SortableTrack): string {
    let title = titles.get(track);
    if (title === undefined) {
      title = sortTitleKey(track.title);
      titles.set(track, title);
    }
    return title;
  }
  return sortForDisplay(rows, key, asc, (a, b) =>
    compareSortableTracks(trackOf(a), trackOf(b), key, titleKeyOf),
  );
}
