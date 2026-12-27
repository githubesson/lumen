import { appendFileSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Directory, File } from "expo-file-system";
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
    constructor(readonly parentDirectory: Directory | string, readonly name = "") {}
    get uri() {
      const parent = this.parentDirectory;
      return join(typeof parent === "string" ? parent : parent.uri, this.name);
    }
    get exists() { return existsSync(this.uri); }
    open() { return { readBytes: mock.read, close: mock.close }; }
    create(options?: { overwrite?: boolean }) {
      writeFileSync(this.uri, "", { flag: options?.overwrite ? "w" : "wx" });
    }
    readableStream() { return new Response(new Uint8Array(readFileSync(this.uri))).body; }
    writableStream() {
      return new WritableStream<Uint8Array>({ write: bytes => appendFileSync(this.uri, bytes) });
    }
    copy = mock.copy;
    delete = mock.remove;
  },
  Directory: class {
    constructor(readonly uri: string) {}
    create() {}
    list = vi.fn();
    createFile = vi.fn();
  },
  Paths: { get cache() { return directory.uri; } },
}));

let directory: Directory;
let target: File;
beforeEach(() => {
  directory = new Directory(mkdtempSync(join(tmpdir(), "lumen-export-")));
  target = new File(directory, "Same - Night_Day.mp3");
  vi.stubEnv("EXPO_OS", "ios");
  mock.copy.mockImplementation((file: File, { overwrite }) => {
    writeFileSync(file.uri, "download", { flag: overwrite ? "w" : "wx" });
  });
  mock.read.mockReturnValue(new Uint8Array([0x66, 0x4c, 0x61, 0x43]));
  mock.transfer.mockResolvedValue({ file: "file:///cache/tmp", contentType: "audio/flac", status: 200 });
});
afterEach(() => {
  rmSync(directory.uri, { recursive: true, force: true });
  vi.restoreAllMocks();
  vi.resetAllMocks();
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

it("checks only a 16-byte prefix and uses a native copy for the destination", async () => {
  const saved = await downloadStreamToFile("https://lumen.test/stream", directory, target.name);
  expect(saved.uri).toBe(target.uri);
  expect(mock.read).toHaveBeenCalledExactlyOnceWith(16);
  expect(mock.close).toHaveBeenCalledOnce();
  expect(mock.copy).toHaveBeenCalledWith(target, { overwrite: false });
  expect(mock.remove).toHaveBeenCalledOnce();
});

it("keeps the original and previously numbered recordings when names collide", async () => {
  writeFileSync(target.uri, "recording");
  const previous = join(directory.uri, "Same - Night_Day (1).mp3");
  writeFileSync(previous, "another recording");

  const saved = await downloadStreamToFile("url", directory, target.name, "mp3");

  expect(saved.name).toBe("Same - Night_Day (2).mp3");
  expect(readFileSync(saved.uri, "utf8")).toBe("download");
  expect(readFileSync(target.uri, "utf8")).toBe("recording");
  expect(readFileSync(previous, "utf8")).toBe("another recording");
});

it.each(["Untitled", "The Killers - Mr. Brightside", "Artist - Song.abc"])(
  "keeps the entire title %s when the stream has no known extension", async (name) => {
    const original = new File(directory, name);
    writeFileSync(original.uri, "recording");
    const saved = await downloadStreamToFile("url", directory, name);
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

  await expect(downloadStreamToFile("url", directory, target.name)).rejects.toThrow("EEXIST");
  expect(readFileSync(target.uri, "utf8")).toBe("late recording");
  expect(mock.remove).toHaveBeenCalledOnce();
});

it("rejects error pages and truncated responses without touching the destination", async () => {
  mock.transfer.mockResolvedValueOnce({ file: "file:///cache/tmp", contentType: "text/html", status: 200 });
  await expect(downloadStreamToFile("url", directory, target.name)).rejects.toThrow("valid audio");
  mock.read.mockReturnValueOnce(new Uint8Array(1));
  await expect(downloadStreamToFile("url", directory, target.name)).rejects.toThrow("valid audio");
  expect(mock.copy).not.toHaveBeenCalled();
  expect(mock.remove).toHaveBeenCalledTimes(2);
});

it("cleans up a staged download even if the selected folder disappears", async () => {
  mock.copy.mockRejectedValue(new Error("provider disappeared"));
  await expect(downloadStreamToFile("url", directory, target.name)).rejects.toThrow("provider disappeared");
  expect(mock.remove).toHaveBeenCalledOnce();
});

function androidResponse() {
  vi.stubEnv("EXPO_OS", "android");
  vi.stubGlobal("fetch", async () => new Response("ID3 audio", { headers: { "content-type": "audio/mpeg" } }));
}

function androidFolder() {
  androidResponse();
  const folder = new Directory("content://documents/tree/primary%3AMusic%2FSaved");
  writeFileSync(target.uri, "original");
  vi.mocked(folder.list).mockReturnValue([target]);
  return folder;
}

it("writes to the document Android created when another export claims the numbered name", async () => {
  const folder = androidFolder();
  const claimed = join(directory.uri, "Same - Night_Day (1).mp3");
  const created = new File(directory, "Same - Night_Day (2).mp3");
  vi.mocked(folder.createFile).mockImplementation(name => {
    writeFileSync(join(directory.uri, name), "other writer", { flag: "wx" });
    created.create();
    return created;
  });

  const saved = await downloadStreamToFile("url", folder, target.name, "mp3");
  expect(folder.createFile).toHaveBeenCalledWith("Same - Night_Day (1).mp3", "audio/mpeg");
  expect(saved.name).toBe(created.name);
  expect(readFileSync(created.uri, "utf8")).toBe("ID3 audio");
  expect(readFileSync(claimed, "utf8")).toBe("other writer");
  expect(readFileSync(target.uri, "utf8")).toBe("original");
  expect(mock.copy).not.toHaveBeenCalled();
  expect(mock.remove).toHaveBeenCalledOnce();
});

it("refuses an Android provider's existing document even if it is returned for a new name", async () => {
  const folder = androidFolder();
  vi.mocked(folder.createFile).mockReturnValue(new File(directory, target.name));
  await expect(downloadStreamToFile("url", folder, target.name, "mp3")).rejects.toThrow("new file");
  expect(readFileSync(target.uri, "utf8")).toBe("original");
  expect(mock.remove).toHaveBeenCalledOnce();
});

it("propagates an interrupted Android export without replacing the original", async () => {
  const folder = androidFolder();
  const created = new File(directory, "Same - Night_Day (1).mp3");
  vi.mocked(folder.createFile).mockReturnValue(created);
  vi.spyOn(created, "writableStream").mockReturnValue(new WritableStream({
    write() { throw new Error("provider disconnected"); },
  }));
  await expect(downloadStreamToFile("url", folder, target.name, "mp3")).rejects.toThrow("provider disconnected");
  expect(readFileSync(target.uri, "utf8")).toBe("original");
  expect(mock.copy).not.toHaveBeenCalled();
  expect(mock.remove).toHaveBeenCalledOnce();
});

it("reserves local Android exports exclusively if a writer claims the name after the check", async () => {
  androidResponse();
  vi.spyOn(File.prototype, "exists", "get").mockImplementationOnce(() => {
    writeFileSync(target.uri, "late recording");
    return false;
  });
  await expect(downloadStreamToFile("url", directory, target.name, "mp3")).rejects.toThrow("EEXIST");
  expect(readFileSync(target.uri, "utf8")).toBe("late recording");
  expect(mock.remove).toHaveBeenCalledOnce();
});
