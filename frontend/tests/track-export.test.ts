// @vitest-environment node
import * as fs from "node:fs/promises";
import * as http from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { registerIpcHandlers } from "../electron/ipc";
import type { ExportTrackFileItem, ExportTrackFilesResult } from "../src/contracts/desktop";

let folder: string;
let server: http.Server;
let exportFiles: (event: unknown, items: ExportTrackFileItem[]) => Promise<ExportTrackFilesResult>;
let stopExports: ReturnType<typeof registerIpcHandlers>;
vi.mock("electron", () => ({
  ipcMain: {
    handle(channel: string, handler: typeof exportFiles) {
      if (channel === "tracks:export-files") exportFiles = handler;
    },
  },
  dialog: { showOpenDialog: async () => ({ canceled: false, filePaths: [folder] }) },
  session: { defaultSession: { cookies: { get: async () => [] } } },
}));
vi.mock("node:fs/promises", { spy: true });

beforeEach(async () => {
  folder = await fs.mkdtemp(join(tmpdir(), "lumen-export-"));
  server = http.createServer();
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  stopExports = registerIpcHandlers({
    windows: { mainWindow: null } as never,
    localProxy: { port: (server.address() as AddressInfo).port } as never,
    updateManager: {} as never,
    getBackendUrl: () => "",
    setBackendUrl: () => {},
    nowPlaying: {} as never,
    nowPlayingPort: () => 0,
  });
});

afterEach(async () => {
  await stopExports();
  server.closeAllConnections();
  await new Promise<void>((resolve) => server.close(() => resolve()));
  await fs.rm(folder, { recursive: true, force: true });
});

const download = (id: string) => exportFiles({}, [{ url: `/api/${id}`, filename: "song.flac" }]);
const read = (file: string) => fs.readFile(join(folder, file), "utf8");

it("keeps a file that appears during the request and retries without downloading again", async () => {
  const respond = vi.fn<http.RequestListener>(async (_req, res) => {
    await fs.writeFile(join(folder, "song.flac"), "user file");
    res.end("new track");
  });
  server.on("request", respond);
  const result = await download("one");
  expect(await read("song.flac")).toBe("user file");
  expect(result).toMatchObject({ ok: true, saved: 1, failed: 0 });
  expect(await read("song (1).flac")).toBe("new track");
  expect(respond).toHaveBeenCalledTimes(1);
});

it("keeps the extension and a collision suffix for long Unicode filenames", async () => {
  server.on("request", (_req, res) => res.end("new track"));
  for (const stem of ["x".repeat(180), "音".repeat(90)]) {
    const item = { url: "/api/song", filename: stem + ".flac" };
    expect(await exportFiles({}, [item, item])).toMatchObject({ ok: true, saved: 2 });
  }
  const names = await fs.readdir(folder);
  expect(names).toHaveLength(4);
  expect(names.filter((name) => name.endsWith(" (1).flac"))).toHaveLength(2);
  for (const name of names) {
    expect(Buffer.byteLength(name)).toBeLessThanOrEqual(255);
    expect(name.endsWith(".flac")).toBe(true);
  }
});

it.each(["ENOTSUP", "EPERM", "EISDIR", "UNKNOWN", "EINVAL", "EXDEV", "EMLINK", "EACCES"])(
  "preserves occupied names on drives without hard links (%s)",
  async (code) => {
    const unsupported = Object.assign(new Error("unsupported"), { code });
    vi.mocked(fs.link).mockRejectedValueOnce(unsupported).mockRejectedValueOnce(unsupported);
    await fs.writeFile(join(folder, "song.flac"), "user file");
    server.on("request", (_req, res) => res.end("new track"));
    expect(await download("one")).toMatchObject({ ok: true, saved: 1 });
    expect(await read("song.flac")).toBe("user file");
    expect(await read("song (1).flac")).toBe("new track");
  },
);

it("publishes both exports when two IPC requests choose the same name", async () => {
  const pending = new Map<http.ServerResponse, string>();
  server.on("request", (req, res) => {
    pending.set(res, req.url!);
    if (pending.size === 2) {
      for (const [response, url] of pending) response.end(url);
    }
  });
  const results = await Promise.all([download("one"), download("two")]);
  expect(results.map((result) => result.saved)).toEqual([1, 1]);
  const files = await fs.readdir(folder);
  expect(files.sort()).toEqual(["song (1).flac", "song.flac"]);
  expect((await Promise.all(files.map(read))).sort()).toEqual(["/api/one", "/api/two"]);
});

it("removes its own partial download when a response is cut short", async () => {
  await fs.writeFile(join(folder, "song.flac"), "user file");
  server.on("request", (_req, res) => {
    res.writeHead(200, { "Content-Length": 100, Connection: "close" });
    res.end("short");
  });
  expect(await download("broken")).toMatchObject({ ok: false, saved: 0, failed: 1 });
  expect(await fs.readdir(folder)).toEqual(["song.flac"]);
  expect(await read("song.flac")).toBe("user file");
});

it("aborts stalled exports on quit, waits for cleanup and skips the rest of each batch", async () => {
  const respond = vi.fn<http.RequestListener>((_req, res) => res.write("partial"));
  server.on("request", respond);
  const item = { url: "/api/song", filename: "song.flac" };
  const batches = Promise.all([exportFiles({}, [item, item]), download("other")]);
  await vi.waitFor(async () => {
    const dirs = await fs.readdir(folder);
    expect(dirs).toHaveLength(2);
    for (const dir of dirs) expect(await read(join(dir, "pending"))).toBe("partial");
  });
  const pending = stopExports();
  expect(pending).toBeDefined();
  await pending;
  expect(await fs.readdir(folder)).toEqual([]);
  expect(await batches).toEqual([{ ok: false, canceled: true }, { ok: false, canceled: true }]);
  expect(respond).toHaveBeenCalledTimes(2);
  expect(stopExports()).toBeUndefined();
});

it("lets an exclusive copy already underway finish before quitting", async () => {
  const { copyFile } = await vi.importActual<typeof fs>("node:fs/promises");
  vi.mocked(fs.link).mockRejectedValueOnce(Object.assign(new Error("unsupported"), { code: "EISDIR" }));
  let pending: ReturnType<typeof stopExports>;
  vi.mocked(fs.copyFile).mockImplementationOnce(async (...args) => {
    pending = stopExports();
    await copyFile(...args);
  });
  server.on("request", (_req, res) => res.end("new track"));
  const exportResult = download("one");
  await vi.waitFor(() => expect(pending).toBeDefined());
  await pending;
  expect(await fs.readdir(folder)).toEqual(["song.flac"]);
  expect(await read("song.flac")).toBe("new track");
  expect(await exportResult).toMatchObject({ ok: true, saved: 1 });
});
