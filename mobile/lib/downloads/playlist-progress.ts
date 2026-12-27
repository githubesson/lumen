import { useSyncExternalStore } from "react";
import type { TrackListItem } from "@music-library/core";
import { downloadStore, playlistOwner, type DownloadStore } from "./download-store";

export type PlaylistDownloadStatus = "idle" | "downloading" | "downloaded" | "partial";

export interface PlaylistDownloadState {
  status: PlaylistDownloadStatus;
  total: number;
  downloaded: number;
  /** Downloaded rows kept by this playlist, excluding files only saved elsewhere. */
  retained: number;
  active: number;
  ready: boolean;
}

type Source = Pick<DownloadStore, "ready" | "getVersion" | "subscribeChanges" | "isDownloaded" | "isActive">;
type ListSelectors = Map<string | undefined, ReturnType<typeof progress>>;
const selectors = new WeakMap<Source, WeakMap<TrackListItem[], ListSelectors>>();

/** One shared subscription per displayed list. Duplicates contribute their
 * multiplicity to progress, regardless of which playlist owns the download. */
function progress(store: Source, tracks: TrackListItem[], playlistId?: string) {
  const owner = playlistId === undefined ? undefined : playlistOwner(playlistId);
  const counts = new Map<string, number>();
  for (const { id } of tracks) counts.set(id, (counts.get(id) ?? 0) + 1);
  const states = new Map<string, "retained" | "downloaded" | "active">();
  const listeners = new Set<() => void>();
  let snapshot: PlaylistDownloadState;
  let version = -1;
  let unsubscribe: (() => void) | undefined;

  const refresh = (ids: ReadonlySet<string> | null) => {
    version = store.getVersion();
    let downloaded = snapshot?.downloaded ?? 0;
    let retained = snapshot?.retained ?? 0;
    let active = snapshot?.active ?? 0;
    for (const id of ids ?? counts.keys()) {
      const count = counts.get(id);
      if (!count) continue;
      const previous = states.get(id);
      const next = store.isDownloaded(id)
        ? owner && store.isDownloaded(id, owner) ? "retained" : "downloaded"
        : store.isActive(id) ? "active" : undefined;
      if (next === previous) continue;
      if (previous === "retained") retained -= count;
      if (previous === "downloaded" || previous === "retained") downloaded -= count;
      if (previous === "active") active -= count;
      if (next === "retained") retained += count;
      if (next === "downloaded" || next === "retained") downloaded += count;
      if (next === "active") active += count;
      if (next) states.set(id, next);
      else states.delete(id);
    }
    if (snapshot?.downloaded === downloaded && snapshot.retained === retained &&
        snapshot.active === active && snapshot.ready === store.ready) return;
    const total = tracks.length;
    const status = active ? "downloading" : !downloaded ? "idle" : downloaded === total ? "downloaded" : "partial";
    snapshot = { downloaded, retained, active, status, total, ready: store.ready };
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

export function playlistProgress(store: Source, tracks: TrackListItem[], playlistId?: string) {
  let lists = selectors.get(store);
  if (!lists) selectors.set(store, lists = new WeakMap());
  let byPlaylist = lists.get(tracks);
  if (!byPlaylist) lists.set(tracks, byPlaylist = new Map());
  let selector = byPlaylist.get(playlistId);
  if (!selector) byPlaylist.set(playlistId, selector = progress(store, tracks, playlistId));
  return selector;
}

export function usePlaylistDownload(tracks: TrackListItem[], playlistId?: string): PlaylistDownloadState {
  const selector = playlistProgress(downloadStore, tracks, playlistId);
  return useSyncExternalStore(selector.subscribe, selector.read, selector.read);
}
