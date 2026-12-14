import { useMemo } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, useAuth, type TidalArtist } from "@music-library/core";
import {
  releaseVersionsOf,
  tidalArtistReleases,
  type ArtistRelease,
} from "@music-library/core/artist-releases";
import { qk } from "./query-keys";

/** The version picker and More by share one release-only request. Reuse an
 * artist page's profile and releases when it was the route into the album. */
export function useTidalReleases(artistId: string | undefined) {
  const { me } = useAuth();
  const client = useQueryClient();
  const cached = client.getQueryData<TidalArtist>(qk.tidalArtist(me?.id, artistId));
  const { data } = useQuery<Pick<TidalArtist, "albums" | "artist">>({
    queryKey: qk.tidalReleases(me?.id, artistId),
    queryFn: ({ signal }) => api.getTidalReleases(artistId!, { signal }),
    initialData: cached && { albums: cached.albums, artist: cached.artist },
    initialDataUpdatedAt: () => client.getQueryState(qk.tidalArtist(me?.id, artistId))?.dataUpdatedAt,
    staleTime: 10 * 60_000,
    enabled: !!me && !!artistId,
  });
  return { albums: data?.albums, name: data?.artist?.name ?? cached?.artist?.name ?? "" };
}

/**
 * The versions of TIDAL album `id` (explicit, clean, Dolby Atmos), found
 * among the releases of TIDAL artist `artistId`. Coming from the artist's
 * page they're already cached, so the switcher is there on the first frame.
 * Null when there's no artist to ask or the album has no other version.
 */
export function useReleaseVersions(
  artistId: string | undefined,
  id: string | undefined,
): ArtistRelease[] | null {
  const { albums } = useTidalReleases(artistId);
  return useMemo(
    () =>
      albums && id
        ? releaseVersionsOf(tidalArtistReleases(albums), id)
        : null,
    [albums, id],
  );
}
