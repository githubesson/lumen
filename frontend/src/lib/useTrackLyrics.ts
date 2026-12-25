import { useEffect, useRef, useState } from "react";
import type { TrackListItem } from "@music-library/core";
import {
  LYRICS_NOT_FOUND_MESSAGE,
  PROVISIONAL_LYRICS_RETRY_MS,
  lyricsErrorMessage,
} from "@music-library/core/lyrics";
import type { LyricsResult } from "../api";
import {
  fetchLyricsCached,
  lyricsCacheKey,
  peekLyricsCache,
} from "./lyricsCache";

/**
 * Lyrics for `track`, through the lyrics cache. Loads only while `enabled`,
 * so a closed lyrics view costs no request.
 */
export function useTrackLyrics(track: TrackListItem | null, enabled: boolean) {
  const [lyrics, setLyrics] = useState<LyricsResult | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // Keyed on what the lyrics depend on, not the track object: while another
  // device is controlled, every device snapshot delivers a new object.
  const key = track ? lyricsCacheKey(track) : null;
  const trackRef = useRef(track);
  useEffect(() => {
    trackRef.current = track;
  });

  useEffect(() => {
    const track = trackRef.current;
    if (!enabled || !track || key === null) {
      // Closing the view or clearing the external player track resets its
      // resource state before the next open.
      setLyrics(null);
      setError(null);
      setLoading(false);
      return;
    }

    let cancelled = false;
    let retry: ReturnType<typeof setTimeout> | undefined;
    const cached = peekLyricsCache(key);

    if (cached) {
      // A cached answer for the new track replaces the previous track's.
      if (cached.status === "hit") {
        // eslint-disable-next-line react-hooks/set-state-in-effect
        setLyrics(cached.lyrics);
        setError(null);
      } else {
        setLyrics(null);
        setError(LYRICS_NOT_FOUND_MESSAGE);
      }
      setLoading(false);
      return;
    }

    setLoading(true);
    setError(null);
    setLyrics(null);

    void fetchLyricsCached(track)
      .then((entry) => {
        if (cancelled) return;
        if (entry.status === "hit") {
          setLyrics(entry.lyrics);
          setError(null);
          if (!entry.lyrics.provisional) return;
          retry = setTimeout(() => {
            fetchLyricsCached(track).then(
              (later) => {
                if (cancelled || later.status !== "hit" || later.lyrics.provisional) return;
                setLyrics(later.lyrics);
              },
              () => {}, // The lyrics on screen will do.
            );
          }, PROVISIONAL_LYRICS_RETRY_MS);
        } else {
          setLyrics(null);
          setError(LYRICS_NOT_FOUND_MESSAGE);
        }
      })
      .catch((err) => {
        if (cancelled) return;
        console.error("Failed to fetch lyrics:", err);
        setLyrics(null);
        setError(lyricsErrorMessage(err));
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });

    return () => {
      cancelled = true;
      clearTimeout(retry);
    };
  }, [enabled, key]);

  return { lyrics, loading, error };
}

/** The track length the lyrics view times words against, in seconds. */
export { lyricsTimingDuration as lyricsDurationSeconds } from "@music-library/core/lyrics";
