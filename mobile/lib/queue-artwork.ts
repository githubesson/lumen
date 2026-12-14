import { Image } from "expo-image";
import { isApiOrigin, trackArtUrl, type TrackListItem } from "@music-library/core";
import { downloadStore, sessionCookieHeader } from "./downloads";
import { offlineStore } from "./offline-mode";

const LOOKAHEAD = 4;
const MAX_REMEMBERED_URLS = 64;

/** One instance per queue. The list supplies the first index past its visible rows. */
export function createQueueArtPrefetcher(queue: readonly TrackListItem[]) {
  const seen = new Set<string>();
  const pending = new Set<string>();

  return async (start: number, pixels: number, signal: AbortSignal) => {
    if (signal.aborted || !offlineStore.canPrefetch()) return;
    const next = new Set<string>();
    for (let i = start; i < Math.min(queue.length, start + LOOKAHEAD); i++) {
      const track = queue[i];
      if (downloadStore.coverUriFor(track.id) || downloadStore.albumCoverUriFor(track.album_id)) continue;
      const url = trackArtUrl(track, pixels);
      // The session cookie must never reach an external artwork host.
      if (url && /^https?:\/\//i.test(url) && isApiOrigin(url) && !seen.has(url) && !pending.has(url)) {
        next.add(url);
      }
    }
    if (next.size === 0) return;
    // expo-image's native prefetch does not share the fetch cookie jar. A
    // missing cookie can cache a 401 for a row that is about to become visible.
    const headers = await sessionCookieHeader();
    if (signal.aborted || !headers.Cookie || !offlineStore.canPrefetch()) return;
    const urls = Array.from(next).filter((url) => isApiOrigin(url) && !seen.has(url) && !pending.has(url));
    if (!urls.length || pending.size + urls.length > MAX_REMEMBERED_URLS) return;
    for (const url of urls) pending.add(url);
    try {
      if (await Image.prefetch(urls, { cachePolicy: "memory-disk", headers })) {
        for (const url of urls) {
          seen.add(url);
          if (seen.size > MAX_REMEMBERED_URLS) {
            const oldest = seen.values().next().value;
            if (oldest) seen.delete(oldest);
          }
        }
      }
    } catch {
      // A failed preload must leave the visible row free to retry.
    } finally {
      for (const url of urls) pending.delete(url);
    }
  };
}
