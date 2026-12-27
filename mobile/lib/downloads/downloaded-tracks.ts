import { useSyncExternalStore } from "react";
import type { TrackListItem } from "@music-library/core";
import { downloadStore, type DownloadStore } from "./download-store";

/** The downloaded songs as the Downloads screen lists them. */
export interface DownloadedTracks {
  /** Each download's track snapshot, newest download first. */
  tracks: TrackListItem[];
  /**
   * Downloads from before records carried a snapshot, with nothing to draw
   * a row from. Opening their playlist online fills it in.
   */
  unlisted: number;
}

type TracksSource = Pick<DownloadStore, "catalog">;

const snapshots = new WeakMap<TracksSource, { version: number; tracks: DownloadedTracks }>();

/**
 * The list for the store as of its last change. The same object comes back
 * until the store changes again, as `useSyncExternalStore` requires.
 */
export function downloadedTracksSnapshot(store: TracksSource): DownloadedTracks {
  const version = store.catalog.getTracksVersion();
  const cached = snapshots.get(store);
  if (cached?.version === version) return cached.tracks;
  const listed: TrackListItem[] = [];
  for (const record of store.catalog.newestFirst()) {
    if (record.track) listed.push(record.track);
  }
  const tracks = { tracks: listed, unlisted: store.catalog.count - listed.length };
  snapshots.set(store, { version, tracks });
  return tracks;
}

/** The live list; re-renders when a download lands or goes. */
export function useDownloadedTracks(): DownloadedTracks {
  // `downloadStore` is swapped on account change, so it's read per render.
  const store = downloadStore;
  const snapshot = () => downloadedTracksSnapshot(store);
  return useSyncExternalStore(store.subscribe, snapshot, snapshot);
}
