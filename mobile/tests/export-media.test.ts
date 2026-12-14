import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { File } from "expo-file-system";
import { downloadStreamToFile } from "../lib/track-download";

const mock = vi.hoisted(() => ({
  transfer: vi.fn(),
  copy: vi.fn(),
  close: vi.fn(),
  remove: vi.fn(),
  read: vi.fn(),
}));
vi.mock("../modules/lumen-transfers", () => ({ transfer: mock.transfer }));
vi.mock("expo-file-system", () => ({
  File: class {
    open() { return { readBytes: mock.read, close: mock.close }; }
    copy = mock.copy;
    delete = mock.remove;
  },
  Directory: class {},
  Paths: {},
}));

const target = {} as File;
beforeEach(() => {
  vi.stubEnv("EXPO_OS", "ios");
  mock.read.mockReturnValue(new Uint8Array([0x66, 0x4c, 0x61, 0x43]));
  mock.transfer.mockResolvedValue({ file: "file:///cache/tmp", contentType: "audio/flac", status: 200 });
});
afterEach(() => {
  vi.resetAllMocks();
  vi.unstubAllEnvs();
});

it("checks only a 16-byte prefix and uses a native copy for the destination", async () => {
  expect(await downloadStreamToFile("https://lumen.test/stream", target)).toBe(target);
  expect(mock.read).toHaveBeenCalledExactlyOnceWith(16);
  expect(mock.close).toHaveBeenCalledOnce();
  expect(mock.copy).toHaveBeenCalledWith(target, { overwrite: true });
  expect(mock.remove).toHaveBeenCalledOnce();
});

it("rejects error pages and truncated responses without touching the destination", async () => {
  mock.transfer.mockResolvedValueOnce({ file: "file:///cache/tmp", contentType: "text/html", status: 200 });
  await expect(downloadStreamToFile("url", target)).rejects.toThrow("valid audio");
  mock.read.mockReturnValueOnce(new Uint8Array(1));
  await expect(downloadStreamToFile("url", target)).rejects.toThrow("valid audio");
  expect(mock.copy).not.toHaveBeenCalled();
  expect(mock.remove).toHaveBeenCalledTimes(2);
});

it("cleans up a staged download even if the selected folder disappears", async () => {
  mock.copy.mockRejectedValue(new Error("provider disappeared"));
  await expect(downloadStreamToFile("url", target)).rejects.toThrow("provider disappeared");
  expect(mock.remove).toHaveBeenCalledOnce();
});
