import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { extname, join } from "node:path";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { File } from "expo-file-system";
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
    constructor(readonly parentDirectory: string, readonly name = "") {}
    get uri() { return join(this.parentDirectory, this.name); }
    get exists() { return existsSync(this.uri); }
    get extension() { return extname(this.name); }
    open() { return { readBytes: mock.read, close: mock.close }; }
    copy = mock.copy;
    delete = mock.remove;
  },
  Directory: class {},
  Paths: {},
}));

let directory: string;
let target: File;
beforeEach(() => {
  directory = mkdtempSync(join(tmpdir(), "lumen-export-"));
  target = new File(directory, "Same - Night_Day.mp3");
  vi.stubEnv("EXPO_OS", "ios");
  mock.copy.mockImplementation((file: File, { overwrite }) => {
    writeFileSync(file.uri, "download", { flag: overwrite ? "w" : "wx" });
  });
  mock.read.mockReturnValue(new Uint8Array([0x66, 0x4c, 0x61, 0x43]));
  mock.transfer.mockResolvedValue({ file: "file:///cache/tmp", contentType: "audio/flac", status: 200 });
});
afterEach(() => {
  rmSync(directory, { recursive: true, force: true });
  vi.resetAllMocks();
  vi.unstubAllEnvs();
});

it("checks only a 16-byte prefix and uses a native copy for the destination", async () => {
  expect(await downloadStreamToFile("https://lumen.test/stream", target)).toBe(target);
  expect(mock.read).toHaveBeenCalledExactlyOnceWith(16);
  expect(mock.close).toHaveBeenCalledOnce();
  expect(mock.copy).toHaveBeenCalledWith(target, { overwrite: false });
  expect(mock.remove).toHaveBeenCalledOnce();
});

it("keeps the original and previously numbered recordings when names collide", async () => {
  writeFileSync(target.uri, "recording");
  const previous = join(directory, "Same - Night_Day (1).mp3");
  writeFileSync(previous, "another recording");

  const saved = await downloadStreamToFile("url", target, "mp3");

  expect(saved.name).toBe("Same - Night_Day (2).mp3");
  expect(readFileSync(saved.uri, "utf8")).toBe("download");
  expect(readFileSync(target.uri, "utf8")).toBe("recording");
  expect(readFileSync(previous, "utf8")).toBe("another recording");
});

it.each(["Untitled", "The Killers - Mr. Brightside", "Artist - Song.abc"])(
  "keeps the entire title %s when the stream has no known extension", async (name) => {
    const original = new File(directory, name);
    writeFileSync(original.uri, "recording");
    const saved = await downloadStreamToFile("url", original);
    expect(saved.name).toBe(`${name} (1)`);
    expect(readFileSync(original.uri, "utf8")).toBe("recording");
  },
);

it("never replaces a file created between choosing a name and copying", async () => {
  const copy = mock.copy.getMockImplementation()!;
  mock.copy.mockImplementationOnce((file, options) => {
    writeFileSync(file.uri, "late recording");
    return copy(file, options);
  });

  await expect(downloadStreamToFile("url", target)).rejects.toThrow("EEXIST");
  expect(readFileSync(target.uri, "utf8")).toBe("late recording");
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
