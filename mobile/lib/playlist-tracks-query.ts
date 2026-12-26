import {
  api, ApiError, removePlaylistEntry, watchSession, type PlaylistTracks, type PlaylistUpdate,
} from "@music-library/core";
import { queryOptions, replaceEqualDeep, type QueryClient } from "@tanstack/react-query";
import { listTag, tagList } from "./list-tags";
import { qk } from "./query-keys";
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

/** Overlapping queries share the transfer (including its cancellation). */
export function playlistTracksOptions(
  userId: string | undefined,
  id: string | undefined,
  onColdRecheckFailure?: (snapshot: PlaylistSnapshot) => void,
) {
  const queryKey = qk.playlistTracks(userId, id);
  const sessionEnded = watchSession();
  return queryOptions({
    queryKey,
    structuralSharing: sharePlaylist,
    queryFn: async ({ client, signal }) => {
      if (sessionEnded()) throw new Error("Playlist read superseded.");
      const initial = client.getQueryState<PlaylistSnapshot>(queryKey);
      const started = Date.now();
      const read = () => fetchPlaylistSnapshot(
        userId, id!, () => client.getQueryData<PlaylistSnapshot>(queryKey), { signal },
      );
      let result = await read();
      // Invalidation doesn't restart a cold or unobserved query. Recheck
      // once against the original cache, without installing intermediate
      // counts. A write during either read still takes precedence below.
      let latest = client.getQueryState<PlaylistSnapshot>(queryKey);
      if (!initial?.isInvalidated && latest?.isInvalidated && latest.data === initial?.data) {
        if (signal.aborted || sessionEnded()) throw new Error("The playlist request was cancelled");
        try {
          result = await read();
        } catch (error) {
          // A cold CarPlay selection can still display the first answer.
          // Reject the shared query so downloads never reconcile against it.
          if (!initial?.data && !signal.aborted && !sessionEnded() && !isRefusal(error)) {
            onColdRecheckFailure?.(result);
          }
          throw error;
        }
        latest = client.getQueryState<PlaylistSnapshot>(queryKey);
      }
      // A local write during the read wins. Restored data retains the older
      // timestamp of the disk snapshot and must yield to the full answer.
      if (latest && latest.data !== initial?.data && latest.data !== result && latest.dataUpdatedAt >= started) {
        throw new Error("Playlist read superseded.");
      }
      return result;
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
