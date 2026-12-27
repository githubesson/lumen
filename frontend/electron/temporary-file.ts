import * as fsp from "node:fs/promises";
import * as path from "node:path";

// Keep unfinished writes in a private directory on the destination filesystem.
// Only the caller decides how a finished file takes its final name.
export async function withTemporaryFile(folder: string, write: (file: string) => Promise<void>): Promise<void> {
  const dir = await fsp.mkdtemp(path.join(folder, ".lumen-"));
  const file = path.join(dir, "pending");
  try {
    await write(file);
  } finally {
    try {
      await fsp.rm(file, { force: true });
      await fsp.rmdir(dir);
    } catch (error) {
      // A cleanup error mustn't mask a failed write or undo a successful one.
      console.warn("[files] could not remove temporary file", error);
    }
  }
}
