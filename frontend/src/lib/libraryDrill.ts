import type { EntityTarget } from "@music-library/core/entity-target";

export const albumHref = (target: EntityTarget) =>
  `/library?view=albums&${target.kind === "tidal" ? "tidalAlbum" : "album"}=${encodeURIComponent(target.id)}`;

/** The search params that open an album or artist page over the library list. */
const DRILL_PARAMS = ["album", "artist", "tidalAlbum", "tidalArtist"] as const;

/** An empty value (`?album=`) opens nothing, as on the Library page. */
export function hasLibraryDrill(params: URLSearchParams): boolean {
  return DRILL_PARAMS.some((key) => Boolean(params.get(key)));
}

/** The library list (tab and search) the album or artist page was opened from. */
export function withoutLibraryDrill(params: URLSearchParams): URLSearchParams {
  const next = new URLSearchParams(params);
  for (const key of [...DRILL_PARAMS, "artistName"]) next.delete(key);
  return next;
}
