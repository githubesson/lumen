import {
  api, ApiError, removePlaylistEntry, watchSession, type PlaylistTracks, type PlaylistUpdate,
} from "@music-library/core";
import { queryOptions, replaceEqualDeep, type QueryClient } from "@tanstack/react-query";
import { listTag, tagList } from "./list-tags";
import { qk } from "./query-keys";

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
  if (data === null) {
    return previous?.etag && strong(etag) === strong(previous.etag) ? previous : undefined;
  }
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

/** Use the same query for foreground reads and download reconciliation so an
 * overlapping request shares the transfer (including its cancellation). */
export function playlistTracksOptions(userId: string | undefined, id: string | undefined) {
  const queryKey = qk.playlistTracks(userId, id);
  const sessionEnded = watchSession();
  return queryOptions({
    queryKey,
    structuralSharing: sharePlaylist,
    queryFn: async ({ client, signal }): Promise<PlaylistSnapshot> => {
      const previous = client.getQueryData<PlaylistSnapshot>(queryKey);
      const checkCurrent = () => {
        if (signal.aborted || sessionEnded() || client.getQueryData(queryKey) !== previous) {
          throw new Error("Playlist read superseded.");
        }
      };
      checkCurrent();
      if (userId) {
        const cached = typeof previous?.etag === "string" && Array.isArray(previous.tracks) ? previous : undefined;
        const base = cached?.etag && marker(listTag(cached));
        const result = await api.playlistTracksUpdate(id!, userId, cached?.etag, base, { signal })
          .catch((error: unknown) => {
            if (error instanceof SyntaxError || (error instanceof ApiError && error.status === 200)) return;
            throw error;
          });
        checkCurrent();
        const next = result && snapshot(result, cached, base);
        if (next) return next;
      }
      // An unusable vector or a 304 without its snapshot gets one plain read.
      const full = await api.listPlaylistTracks(id!, { signal });
      checkCurrent();
      return full;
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
