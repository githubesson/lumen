import { useCallback, useSyncExternalStore } from "react";

// Only albums with locally edited art need a cache-busting URL parameter.
const revisions = new Map<string, number>();
const listeners = new Map<string, Set<() => void>>();

export function updateAlbumCover(id: string) {
  const revision = Math.max(Date.now(), (revisions.get(id) ?? 0) + 1);
  revisions.set(id, revision);
  listeners.get(id)?.forEach((notify) => notify());
  return revision;
}

export function clearAlbumCovers() {
  const changed = [...revisions.keys()];
  revisions.clear();
  for (const id of changed) listeners.get(id)?.forEach((notify) => notify());
}

export function useAlbumCoverRevision(id?: string) {
  const subscribe = useCallback((notify: () => void) => {
    if (!id) return () => {};
    const set = listeners.get(id) ?? new Set();
    listeners.set(id, set);
    set.add(notify);
    return () => {
      set.delete(notify);
      if (!set.size) listeners.delete(id);
    };
  }, [id]);
  return useSyncExternalStore(subscribe, () => id ? revisions.get(id) ?? 0 : 0, () => 0);
}
