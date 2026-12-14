import { useSyncExternalStore } from "react";
import type { TrackListItem } from "@music-library/core";
import { downloadStore, type DownloadStore } from "./download-store";

export type PlaylistDownloadStatus = "idle" | "downloading" | "downloaded" | "partial";

export interface PlaylistDownloadState {
  status: PlaylistDownloadStatus;
  total: number;
  downloaded: number;
  active: number;
  ready: boolean;
}

type Source = Pick<DownloadStore, "ready" | "getVersion" | "subscribeChanges" | "isDownloaded" | "isActive">;
const selectors = new WeakMap<Source, WeakMap<TrackListItem[], ReturnType<typeof progress>>>();

/** One shared subscription per displayed list. Duplicates contribute their
 * multiplicity to progress, regardless of which playlist owns the download. */
function progress(store: Source, tracks: TrackListItem[]) {
  const counts = new Map<string, number>();
  for (const { id } of tracks) counts.set(id, (counts.get(id) ?? 0) + 1);
  const states = new Map<string, "downloaded" | "active">();
  const listeners = new Set<() => void>();
  let snapshot: PlaylistDownloadState;
  let version = -1;
  let unsubscribe: (() => void) | undefined;

  const refresh = (ids: ReadonlySet<string> | null) => {
    version = store.getVersion();
    let downloaded = snapshot?.downloaded ?? 0;
    let active = snapshot?.active ?? 0;
    for (const id of ids ?? counts.keys()) {
      const count = counts.get(id);
      if (!count) continue;
      const previous = states.get(id);
      const next = store.isDownloaded(id) ? "downloaded" : store.isActive(id) ? "active" : undefined;
      if (next === previous) continue;
      if (previous === "downloaded") downloaded -= count;
      if (previous === "active") active -= count;
      if (next === "downloaded") downloaded += count;
      if (next === "active") active += count;
      if (next) states.set(id, next);
      else states.delete(id);
    }
    if (snapshot?.downloaded === downloaded && snapshot.active === active && snapshot.ready === store.ready) return;
    const total = tracks.length;
    const status = active ? "downloading" : !downloaded ? "idle" : downloaded === total ? "downloaded" : "partial";
    snapshot = { downloaded, active, status, total, ready: store.ready };
    for (const listener of listeners) listener();
  };

  return {
    subscribe(listener: () => void) {
      unsubscribe ??= store.subscribeChanges(refresh);
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
        if (!listeners.size) {
          unsubscribe?.();
          unsubscribe = undefined;
        }
      };
    },
    read() {
      if (version !== store.getVersion()) refresh(null);
      return snapshot;
    },
  };
}

export function playlistProgress(store: Source, tracks: TrackListItem[]) {
  let lists = selectors.get(store);
  if (!lists) selectors.set(store, lists = new WeakMap());
  let selector = lists.get(tracks);
  if (!selector) lists.set(tracks, selector = progress(store, tracks));
  return selector;
}

export function usePlaylistDownload(tracks: TrackListItem[]): PlaylistDownloadState {
  const selector = playlistProgress(downloadStore, tracks);
  return useSyncExternalStore(selector.subscribe, selector.read, selector.read);
}
