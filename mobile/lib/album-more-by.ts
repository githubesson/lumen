import { useMemo } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, useAuth } from "@music-library/core";
import {
  libraryArtistReleases,
  releasesBesides,
  tidalArtistReleases,
  type ArtistRelease,
} from "@music-library/core/artist-releases";
import { isRefusal, QUERY_STALE_TIME } from "./query-policy";
import { useTidalReleases } from "./release-versions";
import { qk } from "./query-keys";

/** At most this many tiles: the artist's page lists the rest. */
const MORE_BY_LIMIT = 12;

/**
 * A TIDAL album page's "More by": the other releases of the TIDAL artist the
 * page lists versions from, one tile per release. It shares that artist's
 * release query with the version picker. A cached artist profile supplies
 * the name for compilations whose own artist line is "Various Artists".
 */
export function useTidalMoreBy(
  artistId: string | undefined,
  albumId: string | undefined,
): { name: string; releases: ArtistRelease[] } {
  const { albums, name } = useTidalReleases(artistId);
  return useMemo(
    () => ({
      name,
      releases:
        albums && albumId
          ? releasesBesides(tidalArtistReleases(albums), albumId).slice(0, MORE_BY_LIMIT)
          : [],
    }),
    [name, albums, albumId],
  );
}

/**
 * The iOS shelf asks for one extra release so every album by this artist
 * can share the preview. Keep observing the artist page's tracks too, for
 * navigation from that page, offline restores and later full refreshes.
 */
export function useLibraryMoreBy(
  artistId: string | undefined,
  albumId: string | undefined,
  wanted: boolean,
): ArtistRelease[] {
  const { me } = useAuth();
  const client = useQueryClient();
  const trackKey = qk.artistTracks(me?.id, artistId);
  const enabled = !!me && !!artistId && wanted;
  const ios = process.env.EXPO_OS === "ios";
  const staleTime = QUERY_STALE_TIME.libraryList;
  const tracks = useQuery({
    queryKey: trackKey,
    queryFn: ({ signal }) => api.listArtistTracks(artistId!, { signal }),
    enabled: enabled && !ios,
    staleTime,
  });
  // Check again at refetch time: an edit can invalidate both queries
  // while the shelf is mounted and the full observer is disabled.
  const needsPreview = () => {
    const full = client.getQueryState(trackKey);
    return !full?.data || full.isInvalidated || Date.now() - full.dataUpdatedAt >= staleTime;
  };
  const preview = useQuery({
    queryKey: qk.artistReleasePreview(me?.id, artistId),
    queryFn: async ({ signal }) => {
      const before = client.getQueryState(trackKey);
      const result = await api.getArtistReleasePreview(artistId!, { signal });
      if (!Array.isArray(result)) return result.releases;
      // Only a legacy server's complete response can warm the artist page.
      // Don't overwrite a concurrent refresh or repopulate a cleared cache.
      if (!signal.aborted && before === client.getQueryState(trackKey)) {
        client.setQueryData(trackKey, result);
      }
      return libraryArtistReleases(result).slice(0, MORE_BY_LIMIT + 1);
    },
    enabled: enabled && ios && !tracks.isFetching && needsPreview,
    staleTime,
  });
  // Newest successful read wins, including stale data offline. A later
  // refusal applies to both representations of this same resource.
  const refused = (isRefusal(preview.error) && preview.errorUpdatedAt >= tracks.dataUpdatedAt) ||
    (isRefusal(tracks.error) && tracks.errorUpdatedAt >= preview.dataUpdatedAt);
  const full = tracks.data;
  const releases = preview.data;
  const preferTracks = full && (!releases || tracks.dataUpdatedAt > preview.dataUpdatedAt);
  return useMemo(() => {
    if (refused) return [];
    const albums = preferTracks ? libraryArtistReleases(full) : releases;
    return albums?.filter((release) => release.id !== albumId).slice(0, MORE_BY_LIMIT) ?? [];
  }, [refused, preferTracks, full, releases, albumId]);
}
