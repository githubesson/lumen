// @vitest-environment node
import * as fs from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { loadConfig, saveConfigPatch } from "../electron/config";
import { registerIpcHandlers } from "../electron/ipc";
import type { DesktopConfigPatch, DesktopConfigUpdateResult } from "../src/contracts/desktop";

let folder: string;
let file: string;
let update: (event: unknown, patch: DesktopConfigPatch) => Promise<DesktopConfigUpdateResult>;
vi.mock("electron", () => ({
  app: { getPath: () => folder },
  ipcMain: {
    handle(channel: string, handler: typeof update) {
      if (channel === "config:update") update = handler;
    },
  },
  session: { defaultSession: { clearStorageData: async () => {} } },
}));
vi.mock("../electron/discord-presence", () => ({ configureDiscordPresence: vi.fn() }));
vi.mock("node:fs/promises", { spy: true });

beforeEach(async () => {
  folder = await fs.mkdtemp(join(tmpdir(), "lumen-config-"));
  file = join(folder, "config.json");
});

afterEach(async () => {
  vi.mocked(fs.rename).mockReset();
  vi.restoreAllMocks();
  await fs.rm(folder, { recursive: true, force: true });
});

const backendUrl = "https://music.example";

it.each([
  ["empty", Buffer.alloc(0)],
  ["NUL-filled", Buffer.alloc(120)],
  ["truncated", Buffer.from('{"nowPlayingApiToken":"sensitive')],
  ["non-UTF8", Buffer.from('{"name":"\xff"}', "latin1")],
  ["non-object", Buffer.from("[]")],
] as const)("only resets a %s config after explicit setup recovery", async (_reason, contents) => {
  const setBackendUrl = vi.fn();
  registerIpcHandlers({
    windows: { mainWindow: null } as never,
    localProxy: { port: 48637 } as never,
    updateManager: {} as never,
    getBackendUrl: () => "",
    setBackendUrl,
    nowPlaying: {} as never,
    nowPlayingPort: () => 0,
  });
  await fs.writeFile(file, contents);
  await expect(saveConfigPatch({ localProxyPort: 48637 })).rejects.toThrow("config.json");
  const patch = { backendUrl, alwaysOnTop: true };
  expect(await update({}, patch)).toMatchObject({ ok: false, invalidConfig: true });
  expect(setBackendUrl).not.toHaveBeenCalled();
  expect(await fs.readdir(folder)).toEqual(["config.json"]);
  expect(await fs.readFile(file)).toEqual(contents);

  expect(await update({}, { ...patch, resetInvalidConfig: true })).toMatchObject({ ok: true, changed: true });
  expect(setBackendUrl).toHaveBeenCalledWith(backendUrl);
  expect(await loadConfig()).toEqual({ ...patch, localProxyPort: 48637 });
  const backups = (await fs.readdir(folder)).filter((name) => name.startsWith("config.invalid-"));
  expect(backups).toHaveLength(1);
  const backup = join(folder, backups[0]);
  expect(await fs.readFile(backup)).toEqual(contents);
  if (process.platform !== "win32") expect((await fs.stat(backup)).mode & 0o777).toBe(0o600);
});

it("keeps a byte-order mark from making a hand-edited config invalid", async () => {
  await fs.writeFile(file, '\uFEFF{"nowPlayingApiPort":48639}');
  expect(await loadConfig()).toEqual({ nowPlayingApiPort: 48639 });
  await saveConfigPatch({ backendUrl });
  expect(await loadConfig()).toEqual({ nowPlayingApiPort: 48639, backendUrl });
});

it("never resets an unreadable file or one it cannot back up, and rechecks a repaired file", async () => {
  await fs.writeFile(file, "broken");
  const denied = Object.assign(new Error("access denied"), { code: "EACCES" });
  const reset = () => saveConfigPatch({ backendUrl }, { resetInvalid: true });
  vi.mocked(fs.readFile).mockRejectedValueOnce(denied);
  await expect(reset()).rejects.toBe(denied);
  vi.mocked(fs.writeFile).mockRejectedValueOnce(denied);
  await expect(reset()).rejects.toBe(denied);
  expect(await fs.readFile(file, "utf8")).toBe("broken");
  await fs.writeFile(file, '{"alwaysOnTop":true}');
  await reset();
  expect(await loadConfig()).toEqual({ alwaysOnTop: true, backendUrl });
  expect(await fs.readdir(folder)).toEqual(["config.json"]);
});

it.each(['{"backendUrl":"https://music.example",}', "null", "[]", '""'])(
  "can launch with defaults but refuses to patch malformed settings (%s)",
  async (contents) => {
    await fs.writeFile(file, contents);
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    expect(await loadConfig()).toEqual({});
    await expect(saveConfigPatch({ localProxyPort: 48637 })).rejects.toThrow("config.json");
    expect(await fs.readFile(file, "utf8")).toBe(contents);
    expect(warn).toHaveBeenCalled();

    // The failed startup write doesn't block another save once the file is repaired.
    await fs.writeFile(file, '{"backendUrl":"https://music.example","custom":1}');
    await saveConfigPatch({ alwaysOnTop: true });
    expect(await loadConfig()).toEqual({ backendUrl: "https://music.example", custom: 1, alwaysOnTop: true });
  },
);

it("creates settings on first launch and serializes overlapping patches", async () => {
  expect(await loadConfig()).toEqual({});
  await Promise.all([
    saveConfigPatch({ localProxyPort: 48637 }),
    saveConfigPatch((current) => ({ alwaysOnTop: current.localProxyPort === 48637 })),
  ]);
  expect(await loadConfig()).toEqual({ localProxyPort: 48637, alwaysOnTop: true });
  expect(await fs.readdir(folder)).toEqual(["config.json"]);
});

it.each(["EPERM", "EACCES", "EBUSY"])("retries a brief %s lock before applying the next save", async (code) => {
  vi.mocked(fs.rename).mockRejectedValueOnce(Object.assign(new Error("locked"), { code }));
  await Promise.all([saveConfigPatch({ backendUrl }), saveConfigPatch({ alwaysOnTop: true })]);
  expect(await loadConfig()).toEqual({ backendUrl, alwaysOnTop: true });
  expect(await fs.readdir(folder)).toEqual(["config.json"]);
});

it("preserves the original if reading it or publishing the replacement fails", async () => {
  const contents = '{"backendUrl":"https://music.example"}';
  await fs.writeFile(file, contents);
  const denied = Object.assign(new Error("access denied"), { code: "EACCES" });
  vi.mocked(fs.readFile).mockRejectedValueOnce(denied);
  await expect(saveConfigPatch({ localProxyPort: 48637 })).rejects.toBe(denied);
  expect(await fs.readFile(file, "utf8")).toBe(contents);

  vi.mocked(fs.rename).mockRejectedValue(denied);
  await expect(saveConfigPatch({ alwaysOnTop: true })).rejects.toBe(denied);
  expect(await fs.readFile(file, "utf8")).toBe(contents);
  expect(await fs.readdir(folder)).toEqual(["config.json"]);
});
