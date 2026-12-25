import { replaceEqualDeep } from "@tanstack/react-query";
import { withFavorite, type TrackListItem } from "@music-library/core";
import { listTag, tagList } from "./list-tags";

const SHELF_SIZE = 12;

export interface FavoriteSummary {
  ids: string[];
  tracks: TrackListItem[];
  seed: string;
}

/** One membership index per shared response, even with hundreds of row observers. */
const indexes = new WeakMap<string[], Set<string>>();
export function favoriteIds({ ids }: FavoriteSummary): Set<string> {
  let index = indexes.get(ids);
  if (!index) {
    index = new Set(ids);
    indexes.set(ids, index);
  }
  return index;
}

function tracksById(rows: readonly TrackListItem[]) {
  const index = new Map<string, TrackListItem>();
  for (const track of rows) index.set(track.id, track);
  return index;
}

/** Structural sharing for both favorites queries. What it returns equals
 * `next`, so the ETag `next` came with is its own. */
export function shareFavorites(previous: unknown, next: unknown): unknown {
  return tagList(shareFavoriteRows(previous, next), listTag(next));
}

/** The query also applies structural sharing to selector results, e.g. booleans. */
export function shareFavoriteRows(previous: unknown, next: unknown): unknown {
  if (
    !Array.isArray(previous) || !Array.isArray(next) ||
    !previous.every(isTrack) || !next.every(isTrack)
  ) return replaceEqualDeep(previous, next);

  let unchanged = previous.length === next.length;
  let byId: Map<string, TrackListItem> | undefined;
  const shared = next.map((row, i) => {
    let old: TrackListItem | undefined = previous[i];
    if (old?.id !== row.id) {
      byId ??= tracksById(previous);
      old = byId.get(row.id);
    }
    const value = replaceEqualDeep(old, row);
    if (value !== previous[i]) unchanged = false;
    return value;
  });
  return unchanged ? previous : shared;
}

function isTrack(value: unknown): value is TrackListItem {
  return typeof value === "object" && !!value && "id" in value && typeof value.id === "string";
}

/** Legacy servers and older persisted caches have only the full list. */
export function summarizeFavorites(rows: TrackListItem[], seed: string): FavoriteSummary {
  // Partial Fisher-Yates: the first twelve draws suffice for a daily shelf.
  let hash = 0;
  for (let i = 0; i < seed.length; i++) hash = (hash * 31 + seed.charCodeAt(i)) | 0;
  const tracks = rows.slice();
  for (let i = 0; i < Math.min(rows.length, SHELF_SIZE); i++) {
    hash = (Math.imul(hash, 1664525) + 1013904223) >>> 0;
    const j = i + Math.floor((hash / 4294967296) * (tracks.length - i));
    [tracks[i], tracks[j]] = [tracks[j], tracks[i]];
  }
  tracks.length = Math.min(tracks.length, SHELF_SIZE);
  return { ids: rows.map((row) => row.id), tracks, seed };
}

export function updateFavoriteSummary(
  summary: FavoriteSummary,
  track: TrackListItem,
  favorite: boolean,
  position = 0,
  shelfPosition = 0,
): FavoriteSummary {
  if (favoriteIds(summary).has(track.id) === favorite) return summary;
  const ids = summary.ids.slice();
  if (favorite) ids.splice(position, 0, track.id);
  else ids.splice(ids.indexOf(track.id), 1);
  // A full shelf stays put until the server supplies the new daily sample.
  const tracks = favorite && (shelfPosition < 0 || summary.tracks.length >= SHELF_SIZE)
    ? summary.tracks
    : withFavorite(summary.tracks, track, favorite, shelfPosition);
  return { ...summary, ids, tracks };
}

/** Join the latest membership order to any available metadata, including
 * downloaded snapshots that are outside Home's twelve-track sample. */
export function knownFavorites(
  summary: Pick<FavoriteSummary, "ids" | "tracks">,
  known: readonly TrackListItem[],
): TrackListItem[] {
  const byId = tracksById(known);
  for (const track of summary.tracks) byId.set(track.id, track);
  const rows: TrackListItem[] = [];
  for (const id of summary.ids) {
    const row = byId.get(id);
    if (row) rows.push(row);
  }
  return rows;
}
