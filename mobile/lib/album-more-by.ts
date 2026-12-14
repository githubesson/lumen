import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { api, useAuth } from "@music-library/core";
import {
  libraryArtistReleases,
  releasesBesides,
  tidalArtistReleases,
  type ArtistRelease,
} from "@music-library/core/artist-releases";
import { QUERY_STALE_TIME } from "./query-policy";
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
 * A library album page's "More by": the album artist's other albums in the
 * library, from the same track listing the artist page loads. That listing
 * is the artist's every track, so it's only asked for once `wanted` (the
 * page has scrolled near its end) and kept fresh like a library list. Empty
 * without an artist page to ask, until it loads, and on failure.
 */
export function useLibraryMoreBy(
  artistId: string | undefined,
  albumId: string | undefined,
  wanted: boolean,
): ArtistRelease[] {
  const { me } = useAuth();
  const { data } = useQuery({
    queryKey: qk.artistTracks(me?.id, artistId),
    queryFn: ({ signal }) => api.listArtistTracks(artistId!, { signal }),
    enabled: !!me && !!artistId && wanted,
    staleTime: QUERY_STALE_TIME.libraryList,
  });
  return useMemo(
    () =>
      data
        ? libraryArtistReleases(data)
            .filter((release) => release.id !== albumId)
            .slice(0, MORE_BY_LIMIT)
        : [],
    [data, albumId],
  );
}
