import { api, isTidalTrack, resolveTrackAlbumTarget, searchEntityID, type TrackListItem } from "@music-library/core";
import { artistHref } from "../components/TopArtist";

/** The album page a track opens, or null when it has none. */
export async function trackAlbumHref(track: TrackListItem): Promise<string | null> {
  const target = await resolveTrackAlbumTarget(track);
  if (!target) return null;
  const param = target.kind === "tidal" ? "tidalAlbum" : "album";
  return `/library?view=albums&${param}=${encodeURIComponent(target.id)}`;
}

/**
 * Match the clicked name in the track's credits. TIDAL's credits supply
 * the public artist IDs, while its stored library copy has hidden IDs.
 */
export async function trackArtistHref(track: TrackListItem, name: string): Promise<string> {
  const search = `/library?view=artists&q=${encodeURIComponent(name)}`;
  if (isTidalTrack(track)) {
    const info = await api.getTidalTrack(searchEntityID(track));
    const key = name.toLowerCase();
    const artist = info.artists.find((a) => a.id && a.name.trim().toLowerCase() === key);
    return artist?.id
      ? `/library?view=artists&tidalArtist=${encodeURIComponent(artist.id)}&artistName=${encodeURIComponent(artist.name)}`
      : search;
  }
  const detail = await api.getTrack(track.id);
  const artist = detail.artists.find((a) => a.role !== "composer" && a.name === name);
  return artist ? artistHref(artist.id) : search;
}

/** The names in a track's comma-joined artist line. */
export function artistNames(artist: string | undefined): string[] {
  return (artist ?? "").split(", ").map((n) => n.trim()).filter(Boolean);
}
