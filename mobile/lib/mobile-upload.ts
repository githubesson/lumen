import {
  errorMessage,
  planUploadBatches,
  sendUploadBatch,
  tooLargeUploadResult,
  uploadResultStatus,
  type UploadResult,
} from "@music-library/core";

export interface PickedFile {
  uri: string;
  name: string;
  type: string;
  size?: number;
}

export function isPickerCopy(uri: string, cache: string) {
  const prefix = cache.replace(/\/*$/, "/") + "DocumentPicker/";
  if (!prefix.startsWith("file:///") || !uri.startsWith(prefix)) return false;
  try {
    const basename = decodeURIComponent(uri.slice(prefix.length));
    return !!basename && basename !== "." && basename !== ".." && !/[/\\]/.test(basename);
  } catch {
    return false;
  }
}

// Match the server's ordered results to the exact picker entries, even if
// several files have the same display name. Stop on a failed request so a
// retry resumes with failed or unsent files, never a successful batch.
export async function uploadSelection(
  files: PickedFile[],
  send: (batch: PickedFile[]) => Promise<UploadResult[]>,
  signal: AbortSignal,
) {
  const { batches, tooLarge } = planUploadBatches(files, (file) => file.size, undefined, 32 << 20);
  const rejected = new Set(tooLarge);
  const completed = new Map<PickedFile, UploadResult>();
  const pending: PickedFile[] = [];
  let failure: string | null = null;
  for (const file of tooLarge) completed.set(file, tooLargeUploadResult(file.name));
  for (const batch of batches) {
    if (signal.aborted) break;
    try {
      // Rate-limit retries belong to this batch. Cancellation also interrupts
      // the Retry-After delay and leaves these picker entries available.
      const results = await sendUploadBatch(() => send(batch), signal);
      if (results.length !== batch.length) throw new Error("Missing upload results.");
      batch.forEach((file, i) => completed.set(file, results[i]));
    } catch (error) {
      failure = errorMessage(error, "Couldn't reach the server.") || "Upload failed.";
      break;
    }
  }
  if (signal.aborted) failure = "Upload canceled.";
  const results = files.map((file) => {
    const result = completed.get(file);
    if (!result || (uploadResultStatus(result) === "failed" && !rejected.has(file))) {
      pending.push(file);
    }
    return result ?? { file: file.name, inserted: false, error: failure ?? "Upload failed." };
  });
  return { results, pending, failure };
}
