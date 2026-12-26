import { api, ApiError, removePlaylistEntry, watchSession, type PlaylistTracks } from "@music-library/core";
import { useSyncExternalStore } from "react";
import { hashKey, queryOptions, type Query, type QueryClient, type QueryKey } from "@tanstack/react-query";
import { invalidatePlaylistTracks, qk, watchPlaylistEdits } from "./query-keys";
import { isRefusal } from "./query-policy";

export type PlaylistSnapshot = PlaylistTracks & { etag?: string };

/** Siri owns its request deadline, but validates the same snapshot as the
 * playlist screen, CarPlay and download reconciliation. */
export async function fetchPlaylistSnapshot(
  id: string,
  current: () => PlaylistSnapshot | undefined,
  options?: Pick<RequestInit, "signal">,
  client: Pick<typeof api, "listPlaylistTracksIfChanged" | "listPlaylistTracks"> = api,
): Promise<PlaylistSnapshot> {
  const sessionEnded = watchSession();
  const previous = current();
  const etag = Array.isArray(previous?.tracks) ? previous.etag : undefined;
  const result = await client.listPlaylistTracksIfChanged(id, etag, options);
  if (sessionEnded()) throw new Error("The session has ended");

  // A full answer stands on its own. The cache may have changed because
  // older rows were restored from disk while this request was in flight.
  if (result.data !== null) {
    return result.etag ? { ...result.data, etag: result.etag } : result.data;
  }
  if (!etag) {
    const data = await client.listPlaylistTracks(id, options);
    if (sessionEnded()) throw new Error("The session has ended");
    return data;
  }

  // A 304 has no rows. Don't resurrect a removed or replaced snapshot.
  const latest = current();
  if (!latest) throw new Error("The playlist is no longer cached");
  if (latest !== previous && latest.etag !== etag) throw new Error("Playlist read superseded.");
  return latest;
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
  return queryOptions({
    queryKey,
    queryFn: async ({ client, signal }) => {
      const sessionEnded = watchSession();
      const startedAt = Date.now();
      const initial = client.getQueryState<PlaylistSnapshot>(queryKey);
      const current = () => client.getQueryData<PlaylistSnapshot>(queryKey);
      const edited = watchPlaylistEdits(client, queryKey);
      const result = await fetchPlaylistSnapshot(id!, current, { signal });
      // Invalidation doesn't restart a cold or unobserved query. Hydrating
      // older rows replaces the data and mustn't displace a full response.
      const latest = client.getQueryState<PlaylistSnapshot>(queryKey);
      const invalidated = !initial?.isInvalidated && latest?.isInvalidated && latest.data === initial?.data;
      if (!edited() && !invalidated) return result;
      if (signal.aborted || sessionEnded()) throw new Error("The playlist request was cancelled");

      const preview = playlistPreview(client, queryKey)!;
      preview.show(result, sessionEnded, startedAt);
      // A 304 validates the first answer. A failed recheck still rejects
      // the shared query so downloads can't reconcile against that answer.
      const editedAgain = watchPlaylistEdits(client, queryKey);
      const checked = await fetchPlaylistSnapshot(id!, () => preview.current() ?? current(), { signal });
      if (editedAgain()) throw new Error("Playlist changed during recheck.");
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
