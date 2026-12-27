import { type Directory, File } from "expo-file-system";

// Byte-level validation of downloaded streams, which only the mobile client
// does: it persists streams to disk, so it must never write an error page out
// as a .mp3. The filename and audio-format helpers live in
// `core/src/audio-format.ts`.

/** Validate the prefix and type before writing into the user-selected folder.
 * URLSession streams straight to a temporary file on iOS. Other platforms
 * consume the Expo response stream with bounded memory. */
export async function downloadStreamToFile(url: string, directory: Directory, filename: string, ext?: string) {
  const { mediaTempFile, writeResponse } = await import("./media-files");
  const native = process.env.EXPO_OS === "ios" ? await import("../modules/lumen-transfers") : null;
  let temp: File | undefined;
  try {
    let contentType: string | undefined;
    if (native?.transfer) {
      const result = await native.transfer(url, []);
      if (!result.file) throw new Error(result.text || "Download failed.");
      contentType = result.contentType;
      temp = new File(result.file);
    } else {
      const response = await fetch(url, { credentials: "include" });
      contentType = response.headers.get("content-type") ?? undefined;
      if (!response.ok || isRejectedStreamContentType(contentType)) {
        await response.body?.cancel().catch(() => {});
        throw new Error(response.ok ? "Expected an audio stream." : `Download failed (${response.status}).`);
      }
      temp = mediaTempFile();
      await writeResponse(response, temp);
    }
    const reader = temp.open();
    try {
      if (isRejectedStreamContentType(contentType) || !looksLikeMediaBytes(reader.readBytes(16), contentType)) {
        throw new Error("Downloaded stream was not a valid audio file.");
      }
    } finally {
      reader.close();
    }
    if (directory.uri.startsWith("content://")) {
      // Android document providers allocate the child URI. Appending a
      // filename to the picked tree URI can still resolve to the folder.
      const entries = directory.list();
      const names = new Set(entries.map(entry => entry.name));
      const name = availableName(filename, ext, candidate => names.has(candidate));
      const type = contentType?.split(";")[0]?.trim() || "application/octet-stream";
      const created = directory.createFile(name, type);
      if (created.uri === directory.uri || entries.some(entry => entry.uri === created.uri)) {
        throw new Error("The selected folder did not provide a new file.");
      }
      await temp.readableStream().pipeTo(created.writableStream());
      return created;
    }
    const name = availableName(filename, ext, candidate => new File(directory, candidate).exists);
    const target = new File(directory, name);
    if (process.env.EXPO_OS === "android") {
      // Android's local copy can replace a file after checking for it.
      target.create({ overwrite: false });
      await temp.readableStream().pipeTo(target.writableStream());
      return target;
    }
    await temp.copy(target, { overwrite: false });
    return target;
  } finally {
    try { temp?.delete(); } catch { /* The cache sweeper will retry. */ }
  }
}

function availableName(name: string, ext: string | undefined, taken: (name: string) => boolean) {
  if (!taken(name)) return name;
  // With no known audio format, even a suffix like ".abc" belongs to the title.
  const extension = ext && name.toLowerCase().endsWith(`.${ext}`) ? name.slice(-ext.length - 1) : "";
  const stem = name.slice(0, name.length - extension.length);
  for (let suffix = 1; ; suffix += 1) {
    const candidate = `${stem} (${suffix})${extension}`;
    if (!taken(candidate)) return candidate;
  }
}

export function isRejectedStreamContentType(contentType?: string) {
  const type = contentType?.split(";")[0]?.toLowerCase().trim();
  return (
    !!type &&
    (type.startsWith("text/") ||
      type === "application/json" ||
      type === "application/problem+json" ||
      type === "application/xml")
  );
}

export function looksLikeMediaBytes(bytes: Uint8Array, contentType?: string) {
  if (bytes.length < 4) return false;
  // An HLS playlist, not the song. The type can't tell: the server goes by the
  // file's name.
  if (String.fromCharCode(...bytes.slice(0, 7)) === "#EXTM3U") return false;
  const type = contentType?.split(";")[0]?.toLowerCase().trim();
  if (type?.startsWith("audio/") || type?.startsWith("video/")) return true;
  if (type === "application/octet-stream" || !type) {
    return extensionForMediaBytes(bytes) !== undefined;
  }
  return true;
}

/** Sniff the audio container from magic bytes (the first 16 are enough, except
 *  for an MP3 that starts with junk: {@link MP3_PROBE_BYTES}).
 *  Used for validation and when the transport gives no usable content type
 *  (e.g. background downloads finalized after restart). */
export function extensionForMediaBytes(
  bytes: Uint8Array,
): "mp3" | "flac" | "ogg" | "wav" | "m4a" | undefined {
  const ascii = (offset: number, length: number) =>
    String.fromCharCode(...bytes.slice(offset, offset + length));

  if (ascii(0, 3) === "ID3") return "mp3";
  if (bytes.length >= 2 && bytes[0] === 0xff && (bytes[1] & 0xe0) === 0xe0) {
    return "mp3";
  }
  if (ascii(0, 4) === "fLaC") return "flac";
  if (ascii(0, 4) === "OggS") return "ogg";
  if (ascii(0, 4) === "RIFF") return "wav";
  if (ascii(4, 4) === "ftyp") return "m4a";
  // Some MP4 files start with another box. Its size comes first, and no text
  // starts with a byte that low.
  if (bytes[0] < 9 && ["free", "skip", "wide", "mdat", "moov"].includes(ascii(4, 4))) return "m4a";
  if (hasMp3Frames(bytes)) return "mp3";
  return undefined;
}

/** Enough of a file to find the first frames of an MP3 that starts with junk,
 *  such as padding or a tag players skip. */
export const MP3_PROBE_BYTES = 64 * 1024;

/** Three MP3 frames in a row, each where the one before says it ends. An error
 *  page can't pass for that: UTF-8 text has no 0xFF byte. */
function hasMp3Frames(bytes: Uint8Array): boolean {
  for (let start = 0; start + 4 <= bytes.length; start += 1) {
    let at = start;
    let frames = 0;
    while (frames < 3) {
      const length = mp3FrameLength(bytes, at);
      // Version, layer and sample rate hold for the whole file.
      if (!length || bytes[at + 1] !== bytes[start + 1] || (bytes[at + 2] ^ bytes[start + 2]) & 0x0c) break;
      at += length;
      frames += 1;
    }
    if (frames === 3) return true;
  }
  return false;
}

const MP3_KBPS = [0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320];
const MP3_KBPS_LOW = [0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160];

/** Length of the MPEG layer III frame at `at`, or 0 when there is none. */
function mp3FrameLength(bytes: Uint8Array, at: number): number {
  if (at + 4 > bytes.length || bytes[at] !== 0xff || (bytes[at + 1] & 0xe6) !== 0xe2) return 0;
  const version = (bytes[at + 1] >> 3) & 3; // 3: MPEG 1, 2: MPEG 2, 0: MPEG 2.5
  const rate = [44100, 48000, 32000][(bytes[at + 2] >> 2) & 3];
  const kbps = (version === 3 ? MP3_KBPS : MP3_KBPS_LOW)[bytes[at + 2] >> 4];
  if (version === 1 || !rate || !kbps) return 0;
  const hz = version === 3 ? rate : version === 2 ? rate / 2 : rate / 4;
  const padding = (bytes[at + 2] >> 1) & 1;
  return Math.floor(((version === 3 ? 144 : 72) * kbps * 1000) / hz) + padding;
}
