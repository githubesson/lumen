// @vitest-environment node
import * as fs from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { loadConfig, saveConfigPatch } from "../electron/config";

let folder: string;
let file: string;
vi.mock("electron", () => ({ app: { getPath: () => folder } }));
vi.mock("node:fs/promises", { spy: true });

beforeEach(async () => {
  folder = await fs.mkdtemp(join(tmpdir(), "lumen-config-"));
  file = join(folder, "config.json");
});

afterEach(async () => {
  vi.restoreAllMocks();
  await fs.rm(folder, { recursive: true, force: true });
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

it("preserves the original if reading it or publishing the replacement fails", async () => {
  const contents = '{"backendUrl":"https://music.example"}';
  await fs.writeFile(file, contents);
  const denied = Object.assign(new Error("access denied"), { code: "EACCES" });
  vi.mocked(fs.readFile).mockRejectedValueOnce(denied);
  await expect(saveConfigPatch({ localProxyPort: 48637 })).rejects.toBe(denied);
  expect(await fs.readFile(file, "utf8")).toBe(contents);

  vi.mocked(fs.rename).mockRejectedValueOnce(denied);
  await expect(saveConfigPatch({ alwaysOnTop: true })).rejects.toBe(denied);
  expect(await fs.readFile(file, "utf8")).toBe(contents);
  expect(await fs.readdir(folder)).toEqual(["config.json"]);
});
