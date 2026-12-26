import { fetchLyrics, lyricsContent, lyricsRequest } from "@music-library/core/lyrics";
import type { LyricsResult } from "../api";

export type LyricsCacheEntry =
  // `later` is there while the lyrics are provisional, and gives what replaces them.
  | { status: "hit"; lyrics: LyricsResult; later?: Promise<LyricsCacheEntry> }
  | { status: "miss" };

const MAX_ENTRIES = 64;
const cache = new Map<string, LyricsCacheEntry>();
const inflight = new Map<string, Promise<LyricsCacheEntry>>();

export function lyricsCacheKey(track: {
  id: string;
  title: string;
  artist?: string;
  album_title?: string;
  duration_ms?: number;
}): string {
  return [
    track.id,
    track.title,
    track.artist ?? "",
    track.album_title ?? "",
    track.duration_ms ?? "",
  ].join("\0");
}

export function peekLyricsCache(key: string): LyricsCacheEntry | undefined {
  return cache.get(key);
}

function store(key: string, entry: LyricsCacheEntry): LyricsCacheEntry {
  cache.set(key, entry);
  while (cache.size > MAX_ENTRIES) {
    const oldest = cache.keys().next().value;
    if (oldest === undefined) break;
    cache.delete(oldest);
  }
  return entry;
}

// An instrumental result has no text but is still an answer; counting it as a
// miss showed "No lyrics found" instead of "Instrumental".
function toEntry(lyrics: LyricsResult): LyricsCacheEntry {
  return lyricsContent(lyrics).kind === "none" ? { status: "miss" } : { status: "hit", lyrics };
}

export async function fetchLyricsCached(track: {
  id: string;
  title: string;
  artist?: string;
  album_title?: string;
  duration_ms?: number;
}): Promise<LyricsCacheEntry> {
  const key = lyricsCacheKey(track);
  const hit = cache.get(key);
  if (hit) return hit;

  const pending = inflight.get(key);
  if (pending) return pending;

  const promise = fetchLyrics(lyricsRequest(track))
    .then(({ lyrics, later }) => {
      if (!later) return store(key, toEntry(lyrics));
      return store(key, {
        status: "hit",
        lyrics,
        later: later.then((found) => {
          if (!found.provisional) return store(key, toEntry(found));
          cache.delete(key);
          return { status: "hit", lyrics: found };
        }),
      });
    })
    .finally(() => {
      inflight.delete(key);
    });

  inflight.set(key, promise);
  return promise;
}
