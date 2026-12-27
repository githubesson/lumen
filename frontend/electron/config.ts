import { app } from "electron";
import * as path from "node:path";
import * as fsp from "node:fs/promises";
import { withTemporaryFile } from "./temporary-file";
import type { UpdateBranch } from "./updater";

import type { DiscordCardOptions, Tweaks } from "../src/contracts/desktop";
export type { Tweaks } from "../src/contracts/desktop";

export interface Config {
  localProxyPort?: number;
  backendUrl?: string;
  discordClientId?: string;
  discordEnabled?: boolean;
  /** Read through normalizeDiscordCard: the file may be hand-edited. */
  discordCard?: Partial<DiscordCardOptions>;
  alwaysOnTop?: boolean;
  nowPlayingApiEnabled?: boolean;
  /** Not in Settings: set by hand when another app holds the default. */
  nowPlayingApiPort?: number;
  /** Read through nowPlayingToken: the file may be hand-edited. */
  nowPlayingApiToken?: string;
  tweaks?: Partial<Tweaks>;
  audioSinkId?: string;
  updateBranch?: UpdateBranch;
  updateRepoUrl?: string;
}

export interface SavePatch {
  backendUrl?: string;
  discordClientId?: string;
  discordEnabled?: boolean;
  discordCard?: Partial<DiscordCardOptions>;
  alwaysOnTop?: boolean;
  nowPlayingApiEnabled?: boolean;
}

function configPath(): string {
  return path.join(app.getPath("userData"), "config.json");
}

async function readConfig(file: string): Promise<Config> {
  let contents: string;
  try {
    contents = await fsp.readFile(file, "utf8");
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return {};
    throw error;
  }

  let value: unknown;
  try {
    value = JSON.parse(contents);
  } catch {
    // A JSON parser error can include the contents of the file, including tokens.
    throw new Error("Fix the invalid JSON in config.json before saving settings.");
  }
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new Error("Settings in config.json must be a JSON object.");
  }
  return value as Config;
}

// Startup and the renderer can use defaults, but a save needs a reliable base.
export async function loadConfig(): Promise<Config> {
  try {
    return await readConfig(configPath());
  } catch (error) {
    console.warn("[config] using defaults because config.json could not be read", error);
    return {};
  }
}

// Writes are read-modify-write, so two settings saved at once (say, two
// toggles flipped quickly) would drop one without this queue.
let writes: Promise<unknown> = Promise.resolve();

/** `patch` may be worked out from the config it lands on, inside the queue. */
export function saveConfigPatch(patch: Config | ((current: Config) => Config)): Promise<Config> {
  const write = writes.then(async () => {
    const file = configPath();
    const current = await readConfig(file);
    const next: Config = { ...current, ...(typeof patch === "function" ? patch(current) : patch) };
    const folder = path.dirname(file);
    await fsp.mkdir(folder, { recursive: true });
    await withTemporaryFile(folder, async (temp) => {
      await fsp.writeFile(temp, JSON.stringify(next, null, 2), { flag: "wx", mode: 0o600, flush: true });
      await fsp.rename(temp, file);
    });
    return next;
  });
  writes = write.catch(() => undefined);
  return write;
}
