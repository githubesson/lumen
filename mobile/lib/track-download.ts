import { File } from "expo-file-system";

// Byte-level validation of downloaded streams, which only the mobile client
// does: it persists streams to disk, so it must never write an error page out
// as a .mp3. The filename and audio-format helpers live in
// `core/src/audio-format.ts`.

/** Validate the prefix and type before writing into the user-selected folder.
 * URLSession streams straight to a temporary file on iOS. Other platforms
 * consume the Expo response stream with bounded memory. */
export async function downloadStreamToFile(url: string, destination: File) {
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
    await temp.copy(destination, { overwrite: true });
    return destination;
  } finally {
    try { temp?.delete(); } catch { /* The cache sweeper will retry. */ }
  }
}

export function isRejectedStreamContentType(contentType?: string) {
  const type = contentType?.split(";")[0]?.toLowerCase().trim();
  return (
    !!type &&
    (type.startsWith("text/") ||
      type.includes("mpegurl") || // an HLS playlist, not the song
      type === "application/json" ||
      type === "application/problem+json" ||
      type === "application/xml")
  );
}

export function looksLikeMediaBytes(bytes: Uint8Array, contentType?: string) {
  if (bytes.length < 4) return false;
  const type = contentType?.split(";")[0]?.toLowerCase().trim();
  if (type?.startsWith("audio/") || type?.startsWith("video/")) return true;
  if (type === "application/octet-stream" || !type) {
    return extensionForMediaBytes(bytes) !== undefined;
  }
  return true;
}

/** Sniff the audio container from magic bytes (the first 16 are enough).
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
  return undefined;
}
