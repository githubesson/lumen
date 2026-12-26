import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { COLLECT_AFTER_MS, freeClosedScreens, openScreens } from "../lib/animation-memory";

const app = vi.hoisted(() => ({
  collected: 0,
  listeners: {} as Record<string, ((value?: unknown) => void) | undefined>,
}));
vi.mock("react-native", () => ({
  AppState: {
    addEventListener: (type: string, listener: () => void) => {
      app.listeners[type] = listener;
      return { remove: () => delete app.listeners[type] };
    },
  },
}));
vi.mock("react-native-worklets", () => ({
  scheduleOnUI: (worklet: () => void) => worklet(),
}));

const screen = (key: string, ...routes: unknown[]) => ({ key, state: { routes } });

function navigation(first?: unknown) {
  let state = first;
  let changed: () => void = () => {};
  return {
    go: (next: unknown) => {
      state = next;
      changed();
    },
    isReady: () => state !== undefined,
    getRootState: () => state,
    addListener: (_type: "state", listener: () => void) => {
      changed = listener;
      return () => (changed = () => {});
    },
  };
}

const home = { routes: [screen("tabs", screen("home"))] };
const playlist = { routes: [screen("tabs", screen("home"), screen("playlist"))] };

beforeEach(() => {
  vi.useFakeTimers();
  app.collected = 0;
  app.listeners = {};
  vi.stubGlobal("gc", () => (app.collected += 1));
});
afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("freeClosedScreens", () => {
  it("finds screens at every depth", () => {
    expect([...openScreens(playlist)]).toEqual(["tabs", "home", "playlist"]);
    expect(openScreens(undefined).size).toBe(0);
  });

  it("collects once a screen has closed, not when one opens", () => {
    const nav = navigation(home);
    freeClosedScreens(nav);
    nav.go(playlist);
    vi.advanceTimersByTime(COLLECT_AFTER_MS * 2);
    expect(app.collected).toBe(0);
    nav.go(home);
    expect(app.collected).toBe(0);
    vi.advanceTimersByTime(COLLECT_AFTER_MS);
    expect(app.collected).toBe(1);
  });

  it("collects once for several screens closed in a row", () => {
    const nav = navigation({ routes: [screen("a"), screen("b"), screen("c")] });
    freeClosedScreens(nav);
    nav.go({ routes: [screen("a"), screen("b")] });
    vi.advanceTimersByTime(COLLECT_AFTER_MS / 2);
    nav.go({ routes: [screen("a")] });
    vi.advanceTimersByTime(COLLECT_AFTER_MS * 3);
    expect(app.collected).toBe(1);
  });

  it("counts a replaced screen as closed, and starts before navigation is ready", () => {
    const nav = navigation();
    freeClosedScreens(nav);
    nav.go({ routes: [screen("welcome")] });
    nav.go(home);
    vi.advanceTimersByTime(COLLECT_AFTER_MS);
    expect(app.collected).toBe(1);
  });

  it("collects in the background and when iOS is short of memory, until stopped", () => {
    const nav = navigation(playlist);
    const stop = freeClosedScreens(nav);
    app.listeners.change?.("inactive");
    expect(app.collected).toBe(0);
    app.listeners.change?.("background");
    app.listeners.memoryWarning?.();
    expect(app.collected).toBe(2);
    nav.go(home);
    stop();
    vi.advanceTimersByTime(COLLECT_AFTER_MS);
    expect(app.collected).toBe(2);
    expect(app.listeners).toEqual({});
  });

  it("does nothing on an engine without gc", () => {
    vi.stubGlobal("gc", undefined);
    freeClosedScreens(navigation(home));
    expect(() => app.listeners.memoryWarning?.()).not.toThrow();
  });
});
