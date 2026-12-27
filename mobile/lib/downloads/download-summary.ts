import { useSyncExternalStore } from "react";
import type { TrackListItem } from "@music-library/core";
import {
  downloadStore,
  type DownloadRecord,
  type DownloadStore,
} from "./download-store";

/** What Settings shows about the music kept on this device. */
export interface DownloadSummary {
  /** False until the store has read its index; the figures read 0 until then. */
  ready: boolean;
  /** Downloaded songs. */
  count: number;
  /** Bytes of downloaded audio. Covers are left out: one file serves a whole
   *  album, and they're small next to the audio. */
  bytes: number;
  /** Recently downloaded songs with distinct artwork, newest first. */
  recent: DownloadedCover[];
}

export interface DownloadedCover {
  trackId: string;
  /** The record's track snapshot; records older than that field have none. */
  track?: TrackListItem;
}

/** How many covers the Settings downloads stack fans out. */
export const RECENT_COVER_LIMIT = 4;

type SummarySource = Pick<
  DownloadStore,
  "catalog" | "ready" | "coverAlbums" | "albumCoverRecord" | "storedCoverCount"
>;

/** Prefer stored covers and order albums by their newest download. */
function recentCovers(store: SummarySource): DownloadedCover[] {
  const { catalog, coverAlbums, storedCoverCount } = store;
  type Candidate = { record: Readonly<DownloadRecord>; latest: number };
  const local = new Map<string, Candidate>();
  const remote = new Map<string, Candidate>();
  for (const record of catalog.newestFirst()) {
    const { coverFilename, track, trackId, downloadedAt } = record;
    if (!coverFilename && track?.has_cover === false) continue;
    // Records that predate track snapshots can still share an album cover.
    const album = track?.album_id || (coverFilename && coverAlbums.get(coverFilename));
    const key = album ? `album:${album}`
      : coverFilename ? `cover:${coverFilename}` : `track:${trackId}`;
    if (local.has(key) || remote.has(key)) continue;
    const stored = coverFilename ? record : album ? store.albumCoverRecord(album) : undefined;
    if (stored) local.set(key, { record: stored, latest: downloadedAt });
    else if (remote.size < RECENT_COVER_LIMIT) remote.set(key, { record, latest: downloadedAt });
    if (
      local.size >= RECENT_COVER_LIMIT ||
      (local.size >= storedCoverCount && local.size + remote.size >= RECENT_COVER_LIMIT)
    ) break;
  }
  return [...local.values(), ...remote.values()]
    .slice(0, RECENT_COVER_LIMIT)
    .sort((a, b) => b.latest - a.latest)
    .map(({ record }) => ({ trackId: record.trackId, track: record.track }));
}

const snapshots = new WeakMap<SummarySource, { version: number; summary: DownloadSummary }>();

/**
 * The summary for the store as of its last change. The same object comes
 * back until the store changes again, as `useSyncExternalStore` requires.
 */
export function downloadSummarySnapshot(store: SummarySource): DownloadSummary {
  const version = store.catalog.getVersion();
  const cached = snapshots.get(store);
  if (cached?.version === version) return cached.summary;
  const summary = {
    ready: store.ready,
    count: store.catalog.count,
    bytes: store.catalog.totalBytes,
    recent: recentCovers(store),
  };
  snapshots.set(store, { version, summary });
  return summary;
}

/** The live download summary; re-renders when a download lands or goes. */
export function useDownloadSummary(): DownloadSummary {
  // `downloadStore` is swapped on account change, so it's read per render.
  const store = downloadStore;
  const snapshot = () => downloadSummarySnapshot(store);
  return useSyncExternalStore(store.subscribe, snapshot, snapshot);
}
