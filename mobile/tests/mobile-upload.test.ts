import { afterEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@music-library/core";
import { isPickerCopy, uploadReport, uploadSelection } from "../lib/mobile-upload";

function file(id: number, size = 1) {
  return { uri: "file:///" + id, name: "same.mp3", size: size << 20, type: "audio/mpeg" };
}

describe("mobile uploads", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("waits for Retry-After and retries only the current mobile batch", async () => {
    vi.useFakeTimers();
    const files = [file(1, 20), file(2, 20)];
    const added = [{ file: "same.mp3", inserted: true }];
    const send = vi.fn().mockResolvedValueOnce(added)
      .mockRejectedValueOnce(new ApiError(429, "rate limited", 17))
      .mockResolvedValueOnce(added);
    const upload = uploadSelection(files, send, new AbortController().signal);
    await vi.advanceTimersByTimeAsync(16_999);
    expect(send.mock.calls).toEqual([[[files[0]]], [[files[1]]]]);
    await vi.advanceTimersByTimeAsync(1);
    expect(await upload).toEqual({ results: [...added, ...added], pending: [], failure: null });
    expect(uploadReport(await upload, false)).toMatchObject({ heading: "Upload complete", success: true });
    expect(send).toHaveBeenLastCalledWith([files[1]]);
    expect(send).toHaveBeenCalledTimes(3);
  });

  it("aborts a rate limit wait and retains just the unsent selection", async () => {
    vi.useFakeTimers();
    const files = [file(1, 50), file(2, 50), file(3, 50)];
    const run = new AbortController();
    const send = vi.fn().mockResolvedValueOnce([{ file: "same.mp3", inserted: true }])
      .mockRejectedValueOnce(new ApiError(429, "rate limited", 30));
    const upload = uploadSelection(files, send, run.signal);
    await vi.advanceTimersByTimeAsync(1_000);
    run.abort();
    const outcome = await upload;
    expect(outcome.pending).toEqual(files.slice(1));
    expect(outcome.failure).toBe("Upload canceled.");
    expect(uploadReport(outcome, run.signal.aborted)).toMatchObject({ heading: "Upload canceled", success: false });
    expect(vi.getTimerCount()).toBe(0);
    expect(send).toHaveBeenCalledTimes(2);
  });

  it("reports failed files even when the upload request succeeded", async () => {
    const send = vi.fn(async () => [
      { file: "same.mp3", inserted: true },
      { file: "same.mp3", inserted: false, error: "quota" },
    ]);
    const signal = new AbortController().signal;
    const mixed = await uploadSelection([file(1), file(2)], send, signal);
    expect(mixed.failure).toBeNull();
    expect(uploadReport(mixed, false)).toMatchObject({
      success: false, heading: "Some files failed", summary: { added: 1, failed: 1 },
    });
    const oversized = await uploadSelection([file(3, 600)], send, signal);
    expect(uploadReport(oversized, false)).toMatchObject({ success: false, heading: "Upload failed" });
    expect(send).toHaveBeenCalledOnce();
  });

  it("splits large requests and retains failures and unsent entries by identity", async () => {
    const files = [file(1), file(2), file(3), file(4), file(5, 50), file(6, 50)];
    const send = vi.fn().mockResolvedValueOnce([
      { file: "same.mp3", inserted: true },
      { file: "same.mp3", inserted: false },
      { file: "same.mp3", inserted: false, skipped: true },
      { file: "same.mp3", inserted: false, error: "quota" },
    ]).mockRejectedValueOnce(new Error("network"));
    const outcome = await uploadSelection(files, send, new AbortController().signal);
    expect(send.mock.calls).toEqual([[files.slice(0, 4)], [[files[4]]]]);
    expect(outcome.pending).toEqual(files.slice(3));
    expect(outcome.results.map((entry) => entry.error)).toEqual([
      undefined, undefined, undefined, "quota", "Couldn't reach the server.", "Couldn't reach the server.",
    ]);
  });

  it("cancels between batches and keeps oversized rejections in order", async () => {
    const run = new AbortController();
    const files = [file(1, 50), file(2, 600), file(3, 50)];
    const send = vi.fn(async () => {
      run.abort();
      return [{ file: "same.mp3", inserted: true }];
    });
    const outcome = await uploadSelection(files, send, run.signal);
    expect(send).toHaveBeenCalledOnce();
    expect(outcome.pending).toEqual([files[2]]);
    expect(outcome.results[1].error).toBe("file too large");
    expect(outcome.results[2].error).toBe("Upload canceled.");
  });

  it("only releases direct copies under the private document picker cache", () => {
    const cache = "file:///app/cache/";
    expect(isPickerCopy(cache + "DocumentPicker/unique.flac", cache)).toBe(true);
    for (const uri of ["file:///Music/a.mp3", "content://picker/song", cache + "audio/a.mp3",
      cache + "DocumentPicker/../a.mp3", cache + "DocumentPicker/%2e%2e%2fa.mp3"]) {
      expect(isPickerCopy(uri, cache)).toBe(false);
    }
  });
});
