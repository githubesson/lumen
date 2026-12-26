import { api, ApiError, removePlaylistEntry, watchSession, type PlaylistTracks } from "@music-library/core";
import { queryOptions, type QueryClient } from "@tanstack/react-query";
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

  // Another reader may have replaced this snapshot or lost access to it
  // while the request was out. Never put the old rows back on a late 304.
  const latest = current();
  if (latest !== previous) {
    if (!latest) throw new Error("The playlist is no longer cached");
    return latest;
  }
  if (result.data === null) {
    if (previous && etag) return previous;
    return client.listPlaylistTracks(id, options);
  }
  return result.etag ? { ...result.data, etag: result.etag } : result.data;
}

/** Overlapping queries share the transfer (including its cancellation). */
export function playlistTracksOptions(userId: string | undefined, id: string | undefined) {
  const queryKey = qk.playlistTracks(userId, id);
  return queryOptions({
    queryKey,
    queryFn: ({ client, signal }) =>
      fetchPlaylistSnapshot(id!, () => client.getQueryData<PlaylistSnapshot>(queryKey), { signal }),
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
