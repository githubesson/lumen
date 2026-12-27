import { api, probeStreamUrl } from "./api";
import type { TrackDetail, TrackListItem } from "./api";
import { utf8ByteLength } from "./utf8";
import { rawFetch } from "./api-transport";

/** Keep room for the audio extension and numbered copies on byte-limited volumes. */
export function sanitizeFilename(name: string): string {
  const clean = name
    // eslint-disable-next-line no-control-regex
    .replace(/[<>:"/\\|?*\u0000-\u001F]/g, "_")
    .replace(/\s+/g, " ");
  let stem = "";
  let bytes = 0;
  for (const char of clean) {
    bytes += utf8ByteLength(char);
    if (bytes > 220 || stem.length + char.length > 180) break;
    stem += char;
  }
  return stem.replace(/[. ]+$/g, "");
}

/**
 * "Artist - Title.ext" for a saved file. `detail` is optional and only
 * improves the result: it carries the full credited-artist list and the
 * canonical title, so a track row alone is enough to produce a usable name.
 */
export function downloadFilename(
  track: TrackListItem,
  detail: TrackDetail | null,
  ext?: string,
): string {
  const artists = detail?.artists?.map((artist) => artist.name).filter(Boolean);
  const artist = artists?.length ? artists.join(", ") : track.artist;
  const base = [artist, detail?.title || track.title].filter(Boolean).join(" - ");
  const name = sanitizeFilename(base) || "track";
  return ext && !name.toLowerCase().endsWith(`.${ext}`) ? `${name}.${ext}` : name;
}

/**
 * File extension for the `format` string the scanner stores on a track. The
 * values are whatever the tagging library reported, so this normalizes
 * punctuation and accepts the several spellings each container shows up under
 * ("ID3v2" and "MPEG audio" both mean MP3).
 */
export function extensionForFormat(format?: string): string | undefined {
  const normalized = format
    ?.toLowerCase()
    .replace(/^\.+/, "")
    .replace(/[_-]+/g, " ")
    .trim();
  if (!normalized) return undefined;
  if (["mp3", "id3", "id3v1", "id3v2", "mpeg", "mpeg audio"].includes(normalized)) {
    return "mp3";
  }
  if (normalized.includes("flac")) return "flac";
  if (["m4a", "mp4", "mp4a", "aac", "alac"].includes(normalized)) return "m4a";
  if (normalized.includes("ogg")) return "ogg";
  if (normalized.includes("opus")) return "opus";
  if (normalized.includes("wav")) return "wav";
  if (normalized.includes("webm")) return "webm";
  if (normalized.includes("quicktime") || normalized === "mov") return "mov";
  return undefined;
}

/** File extension for a response `Content-Type` (parameters stripped). */
export function extensionForContentType(
  contentType?: string,
): string | undefined {
  const type = contentType?.split(";")[0]?.toLowerCase().trim();
  switch (type) {
    case "audio/mpeg":
    case "audio/mp3":
      return "mp3";
    case "audio/flac":
    case "audio/x-flac":
      return "flac";
    case "audio/mp4":
    case "audio/aac":
    case "audio/x-m4a":
      return "m4a";
    case "audio/ogg":
    case "application/ogg":
      return "ogg";
    case "audio/opus":
      return "opus";
    case "audio/wav":
    case "audio/wave":
    case "audio/x-wav":
      return "wav";
    case "audio/webm":
      return "webm";
    case "video/quicktime":
      return "mov";
    default:
      return undefined;
  }
}

/**
 * Ask the server what a track's stream actually is, for tracks whose stored
 * `format` is missing or unrecognized. Tries HEAD first and falls back to a
 * single-byte range request, because some routes register GET without HEAD.
 */
export async function extensionFromStream(
  trackId: string,
): Promise<string | undefined> {
  const url = probeStreamUrl(trackId);
  // A best-effort probe: a 401 here doesn't sign the user out.
  const behavior = { notifyUnauthorized: false };
  try {
    const res = await rawFetch(
      url,
      { method: "HEAD", headers: { Accept: "*/*" } },
      behavior,
    );
    return extensionForContentType(res.headers.get("content-type") ?? undefined);
  } catch {
    // Some servers/routes do not support HEAD; fall through to the range probe.
  }

  try {
    const res = await rawFetch(
      url,
      { headers: { Accept: "*/*", Range: "bytes=0-0" } },
      behavior,
    );
    // Only the headers matter; don't download the byte.
    void res.body?.cancel().catch(() => {});
    return extensionForContentType(res.headers.get("content-type") ?? undefined);
  } catch {
    return undefined;
  }
}

export interface PreparedTrackDownload {
  /** Null when the detail read failed; the download still works without it. */
  detail: TrackDetail | null;
  ext?: string;
  filename: string;
}

/**
 * Everything needed to save a track's file besides the bytes: its detail
 * (best effort, it only improves the name), the extension from the stored
 * format or else from what the stream reports, and the filename.
 */
export async function prepareTrackDownload(
  track: TrackListItem,
): Promise<PreparedTrackDownload> {
  let detail: TrackDetail | null = null;
  try {
    detail = await api.getTrack(track.id);
  } catch {
    // The stream URL is enough; detail just gives the download a nicer name.
  }
  const ext = extensionForFormat(detail?.format) ?? (await extensionFromStream(track.id));
  return { detail, ext, filename: downloadFilename(track, detail, ext) };
}
