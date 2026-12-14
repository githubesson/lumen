import { api, type PlaylistTracks } from "@music-library/core";
import { queryOptions } from "@tanstack/react-query";
import { qk } from "./query-keys";

type Snapshot = PlaylistTracks & { etag?: string };

/** A validator is only useful beside the complete answer it describes. Use
 * the same query for foreground reads and download reconciliation so an
 * overlapping request shares the transfer (including its cancellation). */
export function playlistTracksOptions(userId: string | undefined, id: string | undefined) {
  const queryKey = qk.playlistTracks(userId, id);
  return queryOptions({
    queryKey,
    queryFn: async ({ client, signal }): Promise<Snapshot> => {
      const previous = client.getQueryData<Snapshot>(queryKey);
      const etag = Array.isArray(previous?.tracks) ? previous.etag : undefined;
      const result = await api.listPlaylistTracksIfChanged(id!, etag, { signal });
      if (result.data === null) {
        if (previous && etag) return previous;
        return api.listPlaylistTracks(id!, { signal });
      }
      return result.etag ? { ...result.data, etag: result.etag } : result.data;
    },
  });
}
