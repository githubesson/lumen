import { app } from "electron";
import { randomUUID } from "node:crypto";
import * as path from "node:path";
import * as fsp from "node:fs/promises";
import { setTimeout as delay } from "node:timers/promises";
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
  resetInvalidConfig?: true;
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

export class InvalidConfigError extends Error {}

function parseConfig(contents: Buffer): Config {
  let value: unknown;
  try {
    // TextDecoder accepts a leading UTF-8 BOM from editors. Reject invalid
    // bytes even inside strings so a later save can't silently replace them.
    value = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(contents));
  } catch {
    // A JSON parser error can include the contents of the file, including tokens.
    throw new InvalidConfigError("Fix the invalid JSON in config.json before saving settings.");
  }
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new InvalidConfigError("Settings in config.json must be a JSON object.");
  }
  return value as Config;
}

async function readConfig(file: string, resetInvalid = false): Promise<Config> {
  let contents: Buffer;
  try {
    contents = await fsp.readFile(file);
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return {};
    throw error;
  }
  try {
    return parseConfig(contents);
  } catch (error) {
    if (!resetInvalid || !(error instanceof InvalidConfigError)) throw error;
    // Keep the original in place until the replacement is ready. A failed
    // backup or save must never let a background write start from defaults.
    const backup = path.join(path.dirname(file), `config.invalid-${randomUUID()}.json`);
    await fsp.writeFile(backup, contents, { flag: "wx", mode: 0o600, flush: true });
    return {};
  }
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

// Windows can briefly refuse to replace a file another process has open.
// Retry just the rename for about a second, keeping the write queue in order.
async function replaceConfig(temp: string, file: string): Promise<void> {
  for (let wait = 32; ; wait *= 2) {
    try {
      await fsp.rename(temp, file);
      return;
    } catch (error) {
      const code = (error as NodeJS.ErrnoException).code;
      if (wait > 512 || (code !== "EPERM" && code !== "EACCES" && code !== "EBUSY")) throw error;
      await delay(wait);
    }
  }
}

/** `patch` may be worked out from the config it lands on, inside the queue. */
export function saveConfigPatch(
  patch: Config | ((current: Config) => Config),
  options?: { resetInvalid?: boolean },
): Promise<Config> {
  const write = writes.then(async () => {
    const file = configPath();
    const current = await readConfig(file, options?.resetInvalid);
    const next: Config = { ...current, ...(typeof patch === "function" ? patch(current) : patch) };
    const folder = path.dirname(file);
    await fsp.mkdir(folder, { recursive: true });
    await withTemporaryFile(folder, async (temp) => {
      await fsp.writeFile(temp, JSON.stringify(next, null, 2), { flag: "wx", mode: 0o600, flush: true });
      await replaceConfig(temp, file);
    });
    return next;
  });
  writes = write.catch(() => undefined);
  return write;
}
