import { Directory, File, Paths } from "expo-file-system";

// Share targets may continue reading after the share sheet dismisses.
// Clean only our own old exports, once per launch, outside an interaction.
const EXPORT_DIRS = ["instagram-stories", "share-videos", "media-transfers"];
const EXPIRY_MS = 24 * 60 * 60 * 1000;

export async function expireMediaFiles(now = Date.now()) {
  const fs = await import("expo-file-system/legacy");
  for (const name of EXPORT_DIRS) {
    const dir = new Directory(Paths.cache, name);
    const files = await fs.readDirectoryAsync(dir.uri).catch(() => []);
    for (const filename of files) {
      try {
        const file = new File(dir, filename);
        const info = await fs.getInfoAsync(file.uri);
        if (info.exists && !info.isDirectory && info.modificationTime * 1000 < now - EXPIRY_MS) {
          await fs.deleteAsync(file.uri, { idempotent: true });
        }
      } catch {
        // Eviction, active transfers and unavailable files are harmless.
      }
    }
  }
}

export function mediaTempFile() {
  const dir = new Directory(Paths.cache, "media-transfers");
  dir.create({ intermediates: true, idempotent: true });
  return new File(dir, `${Date.now()}-${Math.random().toString(36).slice(2)}.download`);
}

// Expo fetch exposes a native response stream. Keep a compatibility fallback
// for the old multipart XHR path, which does not implement ReadableStream.
export async function writeResponse(response: Response, file: File) {
  file.create({ intermediates: true, overwrite: true });
  if (response.body?.getReader) {
    await response.body.pipeTo(file.writableStream());
  } else {
    file.write(new Uint8Array(await response.arrayBuffer()));
  }
  return file;
}
