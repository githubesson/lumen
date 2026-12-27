import { useSyncExternalStore } from "react";
import type { DesktopConfig, DesktopConfigPatch, ServerTestResult } from "../electron";
import { electron } from "./platform";

/**
 * The desktop app's own settings (server, Discord, window, now-playing API),
 * shared by everything that shows or changes them, so a change in Settings is
 * seen at once everywhere else. Null on the web and until the first load
 * resolves.
 */
let config: DesktopConfig | "failed" | null = null;
let loading: Promise<void> | null = null;
const listeners = new Set<() => void>();

function publish(next: DesktopConfig | "failed") {
  config = next;
  for (const listener of listeners) listener();
}

function load(retry = true) {
  const getConfig = electron()?.getConfig;
  if (!getConfig || loading || config) return;
  loading = getConfig()
    .then((next) => {
      // A save that finished first is newer than this read.
      if (!config) publish(next);
    })
    .catch(() => {
      loading = null;
      if (config || !listeners.size) return;
      // The window cannot mount another subscriber until it knows the server.
      if (retry) load(false);
      else publish("failed");
    });
}

// Start reading at boot, while auth resolves: the desktop app renders nothing
// until it knows its server.
load();

function subscribe(listener: () => void) {
  listeners.add(listener);
  load();
  return () => {
    listeners.delete(listener);
  };
}

export function useDesktopConfigState() {
  return useSyncExternalStore(subscribe, () => config, () => null);
}

export function useDesktopConfig(): DesktopConfig | null {
  const state = useDesktopConfigState();
  return state === "failed" ? null : state;
}

/** Save settings; a new server reloads the window onto its sign-in page. */
export async function updateDesktopConfig(
  patch: DesktopConfigPatch,
): Promise<{ ok: true; changed: boolean; config: DesktopConfig } | { ok: false; error: string }> {
  const desktop = electron();
  if (!desktop) return { ok: false, error: "Only the desktop app has these settings." };
  const result = await desktop.updateConfig(patch);
  if (!result.ok) return result;
  publish(result.config);
  return { ok: true, changed: result.changed, config: result.config };
}

/** Replace the now-playing API's token; links with the old one stop working. */
export async function newNowPlayingApiToken(): Promise<void> {
  const desktop = electron();
  if (!desktop) throw new Error("Only the desktop app has the now playing API.");
  publish(await desktop.newNowPlayingApiToken());
}

/** Check there's a Lumen server at `address`; resolves to its origin. */
export function testDesktopServer(address: string): Promise<ServerTestResult> {
  const desktop = electron();
  if (!desktop) return Promise.resolve({ ok: false, error: "Only the desktop app connects to a server." });
  return desktop.testServer(address);
}
