import { api, ApiError, removePlaylistEntry, watchSession, type PlaylistTracks } from "@music-library/core";
import { hashKey, queryOptions, type Query, type QueryClient, type QueryKey } from "@tanstack/react-query";
import { qk } from "./query-keys";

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
  return latest;
}

/** A display-only answer while a second read checks for an intervening edit.
 * Keep it on the pending query, outside the cache used for downloads. */
type PlaylistPreview = { ready: Promise<void>; current: () => PlaylistSnapshot | undefined };
const previews = new WeakMap<Query<PlaylistSnapshot>, PlaylistPreview>();

function playlistQuery(client: QueryClient, key: QueryKey) {
  return client.getQueryCache().get<PlaylistSnapshot>(hashKey(key));
}

export function pendingPlaylistPreview(client: QueryClient, queryKey: QueryKey) {
  const query = playlistQuery(client, queryKey);
  return query && previews.get(query);
}

/** Overlapping queries share the transfer (including its cancellation). */
export function playlistTracksOptions(userId: string | undefined, id: string | undefined) {
  const queryKey = qk.playlistTracks(userId, id);
  return queryOptions({
    queryKey,
    queryFn: async ({ client, signal }) => {
      const sessionEnded = watchSession();
      const query = playlistQuery(client, queryKey)!;
      const startedAt = Date.now();
      const initial = query.state;
      let first: PlaylistSnapshot | undefined;
      let notify!: () => void;
      const preview = {
        ready: new Promise<void>((resolve) => { notify = resolve; }),
        current: () => {
          if (!first || signal.aborted || sessionEnded()) return undefined;
          // Keep a newer local edit on 304 or failure, but don't let a
          // late restore from disk displace the rows we just received.
          const { data, dataUpdatedAt } = query.state;
          return data !== initial.data && dataUpdatedAt >= startedAt ? data : first;
        },
      };
      previews.set(query, preview);
      try {
        const result = await fetchPlaylistSnapshot(id!, () => query.state.data, { signal });
        // Invalidation doesn't restart a cold or unobserved query. Hydrating
        // older rows replaces the data and mustn't displace a full response.
        if (initial.isInvalidated || !query.state.isInvalidated || query.state.data !== initial.data) return result;
        if (signal.aborted || sessionEnded()) throw new Error("The playlist request was cancelled");

        first = result;
        notify();
        // Validate the first answer once. A failed recheck must still
        // reject the shared query so downloads can't reconcile against it.
        return await fetchPlaylistSnapshot(id!, preview.current, { signal });
      } finally {
        if (previews.get(query) === preview) previews.delete(query);
      }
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
      await client.invalidateQueries({ queryKey: qk.playlistTracks(userId, id) });
    }
    throw error;
  }
}

export function reorderPlaylist(client: QueryClient, userId: string | undefined, id: string, trackIds: string[]) {
  return editEntries(client, userId, id, api.reorderPlaylist(id, trackIds));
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
    return client.invalidateQueries({ queryKey });
  }
  client.setQueryData<PlaylistSnapshot>(queryKey, {
    ...shown,
    etag: receipt.etag,
    tracks: removePlaylistEntry(shown.tracks, position),
  });
}
