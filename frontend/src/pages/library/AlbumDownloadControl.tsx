import { useEffect, useState } from "react";
import { Download as DownloadIcon, X as XIcon } from "lucide-react";
import { api, errorMessage } from "../../api";
import { Button } from "../../components/Button";
import { ALBUM_DOWNLOAD_REFRESH_MS, type AlbumDownloadState } from "@music-library/core/track";

/**
 * Admin control that saves a TIDAL release into the library: the whole album
 * when nothing is saved yet, otherwise the tracks still missing. While tracks
 * are queued it shows progress and a cancel button.
 */
export function AlbumDownloadControl({
  tidalAlbumId,
  state,
  onChanged,
  onError,
}: {
  tidalAlbumId: string;
  state: AlbumDownloadState;
  onChanged: () => void;
  onError: (message: string | null) => void;
}) {
  const [busy, setBusy] = useState(false);

  const queuedCount = state.kind === "queued" ? state.queued : 0;
  // While tracks are queued, refresh so rows flip to their library copies.
  useEffect(() => {
    if (queuedCount === 0) return;
    const timer = window.setInterval(onChanged, ALBUM_DOWNLOAD_REFRESH_MS);
    return () => window.clearInterval(timer);
  }, [queuedCount, onChanged]);

  const run = async (action: () => Promise<unknown>, failure: string) => {
    setBusy(true);
    onError(null);
    try {
      await action();
      onChanged();
    } catch (err) {
      onError(errorMessage(err, failure));
    } finally {
      setBusy(false);
    }
  };

  if (state.kind === "queued") {
    // Cancel is an icon, like Shuffle beside Play all: with its label the
    // pair fills the album column, and a longer count would wrap it onto a
    // second row.
    return (
      <>
        <Button disabled leadingIcon={<DownloadIcon className="size-4" />}>
          {state.label}
        </Button>
        <button
          type="button"
          className="iconbtn"
          aria-label="Cancel download"
          title="Cancel download"
          disabled={busy}
          onClick={() =>
            void run(() => api.cancelTidalAlbumDownload(tidalAlbumId), "Could not cancel the download.")
          }
        >
          <XIcon className="size-4" />
        </button>
      </>
    );
  }
  if (state.kind === "none") return null;
  return (
    <Button
      disabled={busy}
      onClick={() =>
        void run(() => api.downloadTidalAlbum(tidalAlbumId), "Could not start the album download.")
      }
      title="Save these TIDAL tracks into the server library"
      leadingIcon={<DownloadIcon className="size-4" />}
    >
      {state.label}
    </Button>
  );
}
