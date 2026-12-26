import { useMemo } from "react";
import {
  compareSortableTracks,
  sortForDisplay,
  sortTitleKey,
  type SortableTrack,
  type SortKey,
  type TrackListItem,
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

/** Keep one ascending order per list. Pass a stable accessor so a direction
 * change only reverses a copy, including ties, and never touches Custom. */
export function useSortedTrackRows<Row>(
  rows: Row[] | undefined,
  key: SortKey,
  asc: boolean,
  trackOf: (row: Row) => SortableTrack,
): Row[] {
  const ascending = useMemo(
    () => sortTrackRows(rows ?? [], key, true, trackOf),
    [rows, key, trackOf],
  );
  return useMemo(
    () => (key === "custom" || asc ? ascending : ascending.slice().reverse()),
    [ascending, key, asc],
  );
}

const trackItself = (track: TrackListItem) => track;

export function useSortedTracks(tracks: TrackListItem[] | undefined, key: SortKey, asc: boolean) {
  return useSortedTrackRows(tracks, key, asc, trackItself);
}
