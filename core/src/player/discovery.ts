import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api, errorMessage, type DiscoveryMix, type ReleaseCheck, type TrackListItem } from "../api";
import type { PlayOptions } from "./player-core";

/** Avoid repeating the same cover for an album-heavy mix. */
export function mixArtwork(tracks: TrackListItem[]): TrackListItem[] {
  const covers = new Map<string, TrackListItem>();
  for (const track of tracks) {
    if (track.has_cover === false && !track.cover_url) continue;
    const key = track.cover_url || track.album_id || track.id;
    if (!covers.has(key)) covers.set(key, track);
    if (covers.size === 4) return Array.from(covers.values());
  }
  return (covers.size ? Array.from(covers.values()) : tracks).slice(0, 1);
}

export function radioOptions(seed: string, mix: DiscoveryMix): PlayOptions {
  return {
    shuffle: false,
    radio: mix.next_page ? { seed, nextPage: mix.next_page, station: mix.station } : undefined,
  };
}

/** Prefer the local copy. Two tracks from one TIDAL album are one release. */
export function additionalReleases(local: TrackListItem[], remote: TrackListItem[]) {
  const ids = new Set(local.map((t) => t.id));
  const albums = new Set(local.map((t) => t.source_album_id).filter(Boolean));
  return remote.filter((t) => {
    if (t.unavailable || ids.has(t.id) || (t.source_album_id && albums.has(t.source_album_id))) return false;
    ids.add(t.id);
    if (t.source_album_id) albums.add(t.source_album_id);
    return true;
  });
}

// No artist searches leave the server until the listener explicitly asks.
export function useReleaseCheck(base: DiscoveryMix) {
  const [result, setResult] = useState<ReleaseCheck>();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const request = useRef<AbortController | null>(null);
  useEffect(() => () => request.current?.abort(), []);
  const check = useCallback(async () => {
    if (request.current && !request.current.signal.aborted) return;
    const controller = new AbortController();
    request.current = controller;
    setError("");
    setPending(true);
    try {
      const response = await api.checkReleases({ signal: controller.signal });
      if (!controller.signal.aborted) setResult(response);
    } catch (reason) {
      if (!controller.signal.aborted) setError(errorMessage(reason, "Could not check TIDAL. Try again."));
    } finally {
      if (!controller.signal.aborted) {
        setPending(false);
        request.current = null;
      }
    }
  }, []);
  const extra = useMemo(() => result ? additionalReleases(base.tracks, result.tracks) : [], [base.tracks, result]);
  const mix = useMemo(() => extra.length ? { ...base, tracks: [...extra, ...base.tracks] } : base, [extra, base]);
  const warning = error || result?.warnings.join(" ");
  const info = pending ? "Checking TIDAL…"
    : extra.length ? `${extra.length} more ${extra.length === 1 ? "release" : "releases"} from TIDAL`
    : result && !warning ? "No additional releases found on TIDAL." : "";
  return { mix, info, warning, check, pending, radar: base.id === "release-radar" };
}
