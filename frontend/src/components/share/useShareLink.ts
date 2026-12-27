import { useCallback, useLayoutEffect, useRef, useState } from "react";
import { useShareLinkSession } from "@music-library/core/share-link-session";
import { shareClipName } from "@music-library/core/share-snippet";
import { errorMessage, parseTrackShareUrl, trackSharePreviewVideoUrl, type TrackDetail } from "../../api";
import { copyText } from "../../lib/clipboard";
import { useCopiedFlag } from "../../lib/useCopiedFlag";

function downloadVideo(url: string, track: TrackDetail) {
  const ref = parseTrackShareUrl(url);
  if (!ref) throw new Error("Couldn't read the generated share link.");
  const a = document.createElement("a");
  a.href = trackSharePreviewVideoUrl(ref);
  a.download = `${shareClipName(track)}.mp4`;
  a.rel = "noopener";
  document.body.appendChild(a);
  a.click();
  a.remove();
}

export function useShareLink() {
  const { shareUrl, ensureUrl, invalidate: invalidateSession } = useShareLinkSession();
  const [busy, setBusy] = useState<"copy" | "download" | null>(null);
  const { copied, flash: flashCopied, reset: resetCopied } = useCopiedFlag(1800);
  const [actionError, setActionError] = useState<string | null>(null);
  const generation = useRef(0);

  useLayoutEffect(() => () => { generation.current++; }, []);

  const invalidate = useCallback(() => {
    generation.current++;
    invalidateSession();
    setBusy(null);
    resetCopied();
    setActionError(null);
  }, [invalidateSession, resetCopied]);

  const run = async (
    action: "copy" | "download",
    trackId: string,
    track: TrackDetail,
    startSec: number,
    durationSec: number,
  ) => {
    const current = ++generation.current;
    setBusy(action);
    setActionError(null);
    try {
      const url = await ensureUrl(trackId, startSec, durationSec);
      if (current !== generation.current) return;
      if (action === "download") {
        downloadVideo(url, track);
        return;
      }
      const ok = await copyText(url);
      if (current !== generation.current) return;
      if (ok) flashCopied();
      else setActionError("Couldn't copy link — try again or copy the URL manually.");
    } catch (err) {
      if (current !== generation.current) return;
      setActionError(errorMessage(err, action === "copy"
        ? "Couldn't copy link — try again or copy the URL manually."
        : "Couldn't download the video — try again."));
    } finally {
      if (current === generation.current) setBusy(null);
    }
  };

  return { shareUrl, busy, copied, actionError, run, invalidate };
}
