import { downloadStreamUrl, type TrackListItem } from "../api";
import { prepareTrackDownload } from "@music-library/core/audio-format";
import { exportTrackFiles, canExportTrackFiles } from "./platform";
import { runLimited } from "./trackMenu";

export function triggerDownload(track: TrackListItem, filename: string) {
  const a = document.createElement("a");
  a.href = downloadStreamUrl(track.id);
  a.download = filename;
  a.rel = "noopener";
  document.body.appendChild(a);
  a.click();
  a.remove();
}

export interface BatchExportResult {
  canceled: boolean;
  exported: number;
  failed: number;
  folder?: string;
  errors: string[];
  usedFolderPicker: boolean;
}

export async function exportTracksAsFiles(
  tracks: TrackListItem[],
): Promise<BatchExportResult> {
  if (tracks.length === 0) {
    return {
      canceled: false,
      exported: 0,
      failed: 0,
      errors: [],
      usedFolderPicker: false,
    };
  }

  let failed = 0;
  const errors: string[] = [];
  const results: Array<{ track: TrackListItem; filename: string }> = new Array(tracks.length);
  await runLimited(tracks, 4, async (track, index) => {
    try {
      const { filename } = await prepareTrackDownload(track);
      results[index] = { track, filename };
    } catch (e) {
      failed += 1;
      if (errors.length < 5) {
        errors.push(`${track.title}: ${(e as Error).message}`);
      }
    }
  });
  const prepared = results.filter(Boolean);

  if (!prepared.length) {
    return { canceled: false, exported: 0, failed, errors, usedFolderPicker: false };
  }

  if (canExportTrackFiles()) {
    const res = await exportTrackFiles(
      prepared.map(({ track, filename }) => ({
        url: downloadStreamUrl(track.id),
        filename,
      })),
    );
    if (res?.canceled) {
      return {
        canceled: true,
        exported: 0,
        failed,
        folder: res.folder,
        errors,
        usedFolderPicker: true,
      };
    }
    if (!res) {
      return {
        canceled: false,
        exported: 0,
        failed: failed + prepared.length,
        errors: [...errors, "Desktop export is unavailable."],
        usedFolderPicker: true,
      };
    }
    return {
      canceled: false,
      exported: res.saved ?? 0,
      failed: failed + (res.failed ?? (res.ok ? 0 : prepared.length - (res.saved ?? 0))),
      folder: res.folder,
      errors: [...(res.error ? [res.error] : []), ...errors, ...(res.errors ?? [])],
      usedFolderPicker: true,
    };
  }

  for (const { track, filename } of prepared) {
    triggerDownload(track, filename);
    await sleep(150);
  }
  return {
    canceled: false,
    exported: prepared.length,
    failed,
    errors,
    usedFolderPicker: false,
  };
}

function sleep(ms: number) {
  return new Promise((resolve) => window.setTimeout(resolve, ms));
}
