import type { TrackArtist } from "./api";

/** Keep individual artists for links. The composer tag is a single display credit. */
export function trackCreditGroups({ artists, composer }: { artists?: TrackArtist[]; composer?: string }) {
  const byRole = (role: string) => (artists ?? []).filter((artist) => artist.role === role);
  return {
    primary: { label: "Primary artist", artists: byRole("primary") },
    featured: { label: "Featured", artists: byRole("featured") },
    producers: {
      label: "Producers",
      value: composer?.trim() || byRole("composer").map((artist) => artist.name).join(", ") || "—",
    },
  };
}
