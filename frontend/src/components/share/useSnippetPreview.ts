import { useCallback, useEffect, useRef, useState } from "react";
import type Hls from "hls.js";
import { streamUrl, type TrackDetail } from "../../api";
import { usesNativeHls } from "../../lib/nativeHls";

/**
 * Plays the selected window of a track through a hidden <audio> element, so
 * the share dialog can preview exactly what the embed will play. The caller
 * renders the element and wires `audioRef`, `onTimeUpdate` and `onEnded`.
 */
export function useSnippetPreview({
  open,
  track,
  startSec,
  endSec,
}: {
  open: boolean;
  track: TrackDetail | null;
  startSec: number;
  endSec: number;
}) {
  const [isPlaying, setIsPlaying] = useState(false);
  const [previewError, setPreviewError] = useState<string | null>(null);
  const [currentSec, setCurrentSec] = useState(0);

  const audioRef = useRef<HTMLAudioElement | null>(null);
  const hlsRef = useRef<Hls | null>(null);
  const hlsFailedRef = useRef(false);
  const readyRef = useRef<Promise<void> | null>(null);
  const generationRef = useRef(0);

  const playbackFailed = useCallback(() => {
    generationRef.current++;
    setIsPlaying(false);
    setPreviewError("Couldn't play this preview. Try again.");
  }, []);

  // Attach the preview source. Local tracks are a plain progressive stream;
  // TIDAL tracks stream as HLS, which Chrome/Firefox only play through
  // hls.js (lazy-imported, same as the main player adapter). Safari plays
  // HLS natively via a direct src assignment.
  const previewUrl = track ? streamUrl(track.id) : null;
  const previewIsHls = track?.source === "tidal";
  useEffect(() => {
    const a = audioRef.current;
    if (!a || !previewUrl || !open) return;
    let cancelled = false;
    generationRef.current += 1;
    a.addEventListener("error", playbackFailed);
    if (previewIsHls && !usesNativeHls(a)) {
      readyRef.current = import("hls.js/light")
        .then(({ default: HlsRuntime }) => {
          if (cancelled) return;
          if (HlsRuntime.isSupported()) {
            const hls = new HlsRuntime({ autoStartLoad: false });
            hlsRef.current = hls;
            hls.on(HlsRuntime.Events.ERROR, (_, data) => {
              if (cancelled || !data.fatal) return;
              hlsFailedRef.current = true;
              playbackFailed();
            });
            hls.attachMedia(a);
            hls.loadSource(previewUrl);
          } else {
            a.src = previewUrl;
          }
        })
        .catch(() => {
          if (!cancelled) a.src = previewUrl;
        });
    } else {
      a.src = previewUrl;
    }
    return () => {
      cancelled = true;
      generationRef.current += 1;
      readyRef.current = null;
      a.removeEventListener("error", playbackFailed);
      hlsRef.current?.destroy();
      hlsRef.current = null;
      hlsFailedRef.current = false;
      a.pause();
      a.removeAttribute("src");
      a.load();
    };
  }, [previewUrl, previewIsHls, open, playbackFailed]);

  // Pause any in-flight audio when the dialog unmounts so playback doesn't
  // continue in the background after closing.
  useEffect(() => {
    if (!open) {
      const a = audioRef.current;
      if (a) {
        a.pause();
        a.currentTime = 0;
      }
      // eslint-disable-next-line react-hooks/set-state-in-effect
      setIsPlaying(false);
    }
  }, [open]);

  // When the selected window moves while the preview is playing, snap playback
  // to the new start. Without this the preview would keep running through
  // audio the user has already excluded from the window. Waits for a drag to
  // settle: every seek aborts and restarts the stream's loading.
  useEffect(() => {
    const a = audioRef.current;
    if (!a || !isPlaying) return;
    const timer = setTimeout(() => {
      if (a.currentTime < startSec || a.currentTime >= endSec) {
        a.currentTime = startSec;
      }
    }, 150);
    return () => clearTimeout(timer);
  }, [startSec, endSec, isPlaying]);

  const onTimeUpdate = useCallback(() => {
    const a = audioRef.current;
    if (!a) return;
    setCurrentSec(a.currentTime);
    if (a.currentTime >= endSec) {
      a.pause();
      a.currentTime = startSec;
      setIsPlaying(false);
    }
  }, [endSec, startSec]);

  const onEnded = useCallback(() => setIsPlaying(false), []);

  const togglePlay = async () => {
    const a = audioRef.current;
    if (!a) return;
    setPreviewError(null);
    const generation = generationRef.current;
    if (isPlaying) {
      a.pause();
      setIsPlaying(false);
      return;
    }
    // Start from the window's beginning every time — hearing exactly what
    // the embed will play is the whole point of the preview button.
    try {
      await readyRef.current;
      if (generation !== generationRef.current) return;
      const hls = hlsRef.current;
      // A fatal playlist failure can leave the element error-free, but
      // startLoad alone won't request that playlist again.
      if (hls && previewUrl && (hlsFailedRef.current || a.error)) {
        hls.loadSource(previewUrl);
        if (generation !== generationRef.current) return;
        hlsFailedRef.current = false;
      } else if (a.error) {
        a.load();
      }
      a.currentTime = startSec;
      hls?.startLoad(startSec);
      await a.play();
      if (generation === generationRef.current) setIsPlaying(true);
    } catch {
      if (generation === generationRef.current) playbackFailed();
    }
  };

  const reset = useCallback(() => {
    setIsPlaying(false);
    setPreviewError(null);
    setCurrentSec(0);
  }, []);

  return { audioRef, previewError, isPlaying, currentSec, onTimeUpdate, onEnded, togglePlay, reset };
}
