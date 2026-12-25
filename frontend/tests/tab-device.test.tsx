import { act, cleanup, render } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { getOrCreateActivityDeviceId } from "@music-library/core/player/activity-sync";
import { PlayerProvider } from "../src/context/Player";
import { tabDeviceStorage } from "../src/lib/tabDeviceStorage";

vi.hoisted(() => {
  const userAgent = "Mozilla/5.0 (Windows NT 10.0) Chrome/149.0.0.0 Safari/537.36";
  Object.defineProperty(navigator, "userAgent", { value: userAgent, configurable: true });
});
vi.mock("../src/context/Auth", () => ({ useAuth: () => ({ status: "authed", me: {} }) }));
vi.mock("../src/context/Theme", () => ({ useTheme: () => ({ smoothMix: null }) }));

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  localStorage.clear();
});

/** Loads the page's module in a tab with this sessionStorage. */
async function load(session: Map<string, string>) {
  const inTab = <T,>(run: () => T) => {
    vi.stubGlobal("sessionStorage", {
      getItem: (key: string) => session.get(key) ?? null,
      setItem: (key: string, value: string) => session.set(key, value),
      removeItem: (key: string) => session.delete(key),
    });
    return run();
  };
  const listeners = new Map<string, (event: object) => void>();
  const listen = vi.spyOn(window, "addEventListener").mockImplementation((type, listener) => {
    listeners.set(type, listener as (event: object) => void);
  });
  vi.resetModules();
  const { tabDeviceStorage: storage } = await inTab(() => import("../src/lib/tabDeviceStorage"));
  listen.mockRestore();
  return {
    id: await getOrCreateActivityDeviceId(storage),
    fire: (type: "pagehide" | "pageshow", persisted = false) =>
      inTab(() => listeners.get(type)?.({ persisted })),
  };
}

it("gives every tab its own device ID, kept across reloads but not by a duplicate", async () => {
  const session = new Map<string, string>();
  const tab = await load(session);
  expect(tab.id).toBeTruthy();
  expect((await load(new Map())).id).not.toBe(tab.id);
  // Duplicating copies the sessionStorage of a page that is still running.
  expect((await load(new Map(session))).id).not.toBe(tab.id);

  tab.fire("pagehide");
  const reloaded = await load(session);
  expect(reloaded.id).toBe(tab.id);
  expect((await load(new Map(session))).id).not.toBe(tab.id);

  // Back from the back/forward cache: running again without a load.
  reloaded.fire("pagehide", true);
  reloaded.fire("pageshow", true);
  expect((await load(new Map(session))).id).not.toBe(tab.id);
});

it("still has a device ID when the browser blocks storage", async () => {
  const blocked = { get: () => { throw new Error("blocked"); }, delete: () => false, set: () => { throw new Error("blocked"); } };
  const tab = await load(blocked as unknown as Map<string, string>);
  expect(tab.id).toBeTruthy();
  expect(() => tab.fire("pagehide")).not.toThrow();
});

it.each([
  ["a browser tab by the tab, and the browser by the installation", undefined],
  ["the desktop app by the installation", {}],
])("identifies %s", async (_name, electron) => {
  const sockets: { url: string; hello?: Record<string, unknown>; onopen: () => void }[] = [];
  vi.stubGlobal("WebSocket", class {
    static OPEN = 1;
    readyState = 1;
    hello?: Record<string, unknown>;
    onopen = () => {};
    constructor(readonly url: string) { sockets.push(this); }
    send(data: string) { this.hello ??= JSON.parse(data); }
    close() {}
  });
  vi.stubGlobal("electron", electron);
  localStorage.setItem("mlib-activity-device-id", "stored");
  render(<PlayerProvider><div /></PlayerProvider>);
  await act(async () => {});
  const [socket, ...others] = sockets.filter(({ url }) => url.includes("/api/activity/ws"));
  expect(others).toEqual([]);
  act(() => socket.onopen());
  const id = new URL(socket.url).searchParams.get("device_id");
  expect(id).toBeTruthy();
  expect(id).toBe(electron ? "stored" : await tabDeviceStorage.getItem(""));
  expect(socket.hello).toMatchObject({ type: "device.hello", device_name: electron ? "Desktop" : "Chrome on Windows" });
  expect(socket.hello?.browser_id).toBe(electron ? undefined : "stored");
});
