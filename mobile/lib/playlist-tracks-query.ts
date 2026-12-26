import {
  api, ApiError, removePlaylistEntry, watchSession, type PlaylistTracks, type PlaylistUpdate,
} from "@music-library/core";
import { useSyncExternalStore } from "react";
import { hashKey, queryOptions, replaceEqualDeep, type Query, type QueryClient, type QueryKey } from "@tanstack/react-query";
import { listTag, tagList } from "./list-tags";
import { invalidatePlaylistTracks, qk, watchPlaylistEdits } from "./query-keys";
import { isRefusal } from "./query-policy";

export type PlaylistSnapshot = PlaylistTracks & { etag?: string };

// The full ETag stays on the snapshot for edits. The count marker follows
// only the exact object that came from the server, so a spread for a local
// removal or quality update cannot copy it. React Query can reuse equal rows.
function sharePlaylist(previous: unknown, next: unknown) {
  return tagList(replaceEqualDeep(previous, next), listTag(next));
}

const marker = (value?: string) => typeof value === "string" && /^[a-f0-9]{64}$/.test(value) ? value : undefined;
const strong = (tag?: string) => tag?.replace(/^W\//, "");

/** Only install a complete snapshot. Count indices refer to visible rows,
 * not positions (a hidden upload can leave a gap) or distinct track IDs. */
function snapshot(
  result: PlaylistUpdate, previous: PlaylistSnapshot | undefined, base: string | undefined,
): PlaylistSnapshot | undefined {
  const { data, etag } = result;
  if (!data) return;
  if ("tracks" in data) {
    if (!Array.isArray(data.tracks) || "counts" in data) return;
    return etag ? tagList({ ...data, etag }, marker(result.base)) : data;
  }
  if (!previous || !base || data.base !== base || data.etag === strong(previous.etag)) return;
  if (typeof data.etag !== "string" || !/^"[a-f0-9]{64}"$/.test(data.etag)) return;
  const { counts } = data;
  if (!Array.isArray(counts) || counts.length !== previous.tracks.length) return;
  // user_track_stats.play_count is a PostgreSQL integer.
  if (!counts.every((n) => Number.isInteger(n) && n >= 0 && n <= 0x7fffffff)) return;

  const tracks = previous.tracks.map((row, i) => row.play_count === counts[i]
    ? row : { ...row, play_count: counts[i] });
  return tagList({ ...previous, tracks, etag: data.etag }, marker(result.base));
}

/** Siri owns its request deadline, but validates the same snapshot as the
 * playlist screen, CarPlay and download reconciliation. */
export async function fetchPlaylistSnapshot(
  userId: string | undefined,
  id: string,
  current: () => PlaylistSnapshot | undefined,
  options?: Pick<RequestInit, "signal">,
  client: Pick<typeof api, "playlistTracksUpdate" | "listPlaylistTracks"> = api,
): Promise<PlaylistSnapshot> {
  const sessionEnded = watchSession();
  const checkSession = () => {
    if (sessionEnded()) throw new Error("The session has ended");
    if (options?.signal?.aborted) throw new Error("Playlist read superseded.");
  };
  const previous = current();
  const etag = typeof previous?.etag === "string" && Array.isArray(previous.tracks) ? previous.etag : undefined;
  const base = etag && marker(listTag(previous));
  if (userId) {
    const result = await client.playlistTracksUpdate(id, userId, etag, base, options)
      .catch((error: unknown) => {
        if (error instanceof SyntaxError || (error instanceof ApiError && error.status === 200)) return;
        throw error;
      });
    checkSession();
    // A full answer stands on its own, even if an older list was restored
    // mid-request. A 304 has no rows and must not resurrect a removed copy.
    if (result?.data === null && etag && (!result.etag || strong(result.etag) === strong(etag))) {
      const latest = current();
      if (!latest) throw new Error("The playlist is no longer cached");
      if (latest !== previous && strong(latest.etag) !== strong(etag)) throw new Error("Playlist read superseded.");
      return latest;
    }
    if (result?.data) {
      // Only a vector depends on the exact object that sent the marker.
      if (!("tracks" in result.data) && current() !== previous) throw new Error("Playlist read superseded.");
      const next = snapshot(result, previous, base);
      if (next) return next;
    }
  }
  // An unusable vector or a 304 without its snapshot gets one plain read.
  const full = await client.listPlaylistTracks(id, options);
  checkSession();
  return full;
}

/** Keep display and playback rows for the lifetime of the exact query and session.
 * A retry or the last observer leaving can interrupt validation. Downloads
 * and persistence only see the query's authoritative data. */
type PlaylistQuery = Query<PlaylistSnapshot>;
type Listener = (rows: PlaylistSnapshot | undefined) => void;
const previews = new WeakMap<PlaylistQuery, ReturnType<typeof createPreview>>();

function createPreview(client: QueryClient, query: PlaylistQuery) {
  const listeners = new Set<Listener>();
  let first: PlaylistSnapshot | undefined;
  let sessionEnded: (() => boolean) | undefined;
  let stop: (() => void) | undefined;
  return {
    current: () => sessionEnded?.() ? undefined : first,
    subscribe(listener: Listener) {
      listeners.add(listener);
      return () => { listeners.delete(listener); };
    },
    show(data: PlaylistSnapshot, ended: () => boolean, startedAt: number) {
      first = data;
      sessionEnded = ended;
      stop?.();
      // Only listen while there's a preview. Neither a cancelled refetch
      // nor a late restore of older disk data supersedes the first answer.
      const previous = query.state.data;
      stop = client.getQueryCache().subscribe((event) => {
        if (event.query !== query) return;
        const action = event.type === "updated" ? event.action : undefined;
        const refused = action?.type === "error" && isRefusal(action.error);
        const replaced = action?.type === "success"
          ? !action.manual || query.state.dataUpdatedAt >= startedAt
          : action?.type === "setState" && query.state.data !== previous && query.state.dataUpdatedAt >= startedAt;
        if (!replaced && !refused && event.type !== "removed" && !ended()) return;
        stop?.();
        stop = undefined;
        first = undefined;
        for (const listener of listeners) listener(replaced && !ended() ? query.state.data : undefined);
      });
      for (const listener of listeners) listener(data);
    },
  };
}

export function playlistPreview(client: QueryClient, key: QueryKey) {
  const query = client.getQueryCache().get<PlaylistSnapshot>(hashKey(key));
  if (!query) return;
  let preview = previews.get(query);
  if (!preview) {
    preview = createPreview(client, query);
    previews.set(query, preview);
  }
  return preview;
}

/** Called after useQuery has created this screen's playlist query. */
export function usePlaylistPreview(client: QueryClient, key: QueryKey) {
  "use no memo";
  // Eviction can replace the query (and its subscription) under the same key.
  const preview = playlistPreview(client, key)!;
  return useSyncExternalStore(preview.subscribe, preview.current);
}

/** Overlapping queries share the transfer (including its cancellation). */
export function playlistTracksOptions(userId: string | undefined, id: string | undefined) {
  const queryKey = qk.playlistTracks(userId, id);
  const sessionEnded = watchSession();
  return queryOptions({
    queryKey,
    structuralSharing: sharePlaylist,
    queryFn: async ({ client, signal }) => {
      if (sessionEnded()) throw new Error("Playlist read superseded.");
      const startedAt = Date.now();
      const initial = client.getQueryState<PlaylistSnapshot>(queryKey);
      const current = () => client.getQueryData<PlaylistSnapshot>(queryKey);
      // A local write during either read wins. A disk restore retains the
      // older snapshot timestamp and must yield to the server's answer.
      const checkWrite = (result: PlaylistSnapshot) => {
        const latest = client.getQueryState<PlaylistSnapshot>(queryKey);
        if (latest && latest.data !== initial?.data && latest.data !== result && latest.dataUpdatedAt >= startedAt) {
          throw new Error("Playlist read superseded.");
        }
        return latest;
      };

      const edited = watchPlaylistEdits(client, queryKey);
      const result = await fetchPlaylistSnapshot(userId, id!, current, { signal });
      const latest = checkWrite(result);
      const invalidated = !initial?.isInvalidated && latest?.isInvalidated && latest.data === initial?.data;
      if (!edited() && !invalidated) return result;
      if (signal.aborted || sessionEnded()) throw new Error("The playlist request was cancelled");

      // Keep the first answer display-only until a single recheck confirms it.
      const preview = playlistPreview(client, queryKey)!;
      preview.show(result, sessionEnded, startedAt);
      const editedAgain = watchPlaylistEdits(client, queryKey);
      const checked = await fetchPlaylistSnapshot(userId, id!, () => preview.current() ?? current(), { signal });
      if (editedAgain()) throw new Error("Playlist changed during recheck.");
      checkWrite(checked);
      return checked;
    },
  });
}

/** The server refuses an edit to entries it no longer has: an order without
 * all of them (400), a removal where there's none (404) or another one (409).
 * Reads the list again before that's reported, or trying again would fail too. */
async function editEntries<T>(
  client: QueryClient, userId: string | undefined, id: string, edit: Promise<T>,
): Promise<T> {
  try {
    return await edit;
  } catch (error) {
    if (error instanceof ApiError && [400, 404, 409].includes(error.status)) {
      await invalidatePlaylistTracks(client, qk.playlistTracks(userId, id));
    }
    throw error;
  }
}

export async function reorderPlaylist(client: QueryClient, userId: string | undefined, id: string, trackIds: string[]) {
  await editEntries(client, userId, id, api.reorderPlaylist(id, trackIds));
  void client.invalidateQueries({ queryKey: qk.playlists(userId) });
  return invalidatePlaylistTracks(client, qk.playlistTracks(userId, id));
}

/** Removes the entry at `position` of `shown`. The same edit to the cached
 * copy is enough if the server confirms it; otherwise the list is read again. */
export async function removeFromPlaylist(
  client: QueryClient,
  userId: string | undefined,
  id: string,
  shown: PlaylistSnapshot,
  position: number,
) {
  // Someone else's edit may have moved the entries since: say which is meant.
  const track = shown.tracks.find((entry) => entry.position === position)?.db_track_id;
  const receipt = await editEntries(
    client, userId, id, api.removePlaylistTrack(id, position, { base: shown.etag, track }),
  );
  const queryKey = qk.playlistTracks(userId, id);
  const cached = client.getQueryState<PlaylistSnapshot>(queryKey);
  if (!receipt || cached?.data !== shown || cached.fetchStatus !== "idle") {
    return invalidatePlaylistTracks(client, queryKey);
  }
  client.setQueryData<PlaylistSnapshot>(queryKey, {
    ...shown,
    etag: receipt.etag,
    tracks: removePlaylistEntry(shown.tracks, position),
  });
}
