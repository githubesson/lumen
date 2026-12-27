// @vitest-environment node
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import { expect, it, vi } from "vitest";

function load(
  login: ReturnType<typeof vi.fn>,
  request = vi.fn().mockResolvedValue(undefined),
  clearActivity = vi.fn().mockResolvedValue(undefined),
) {
  const compile = (file: string) => ts.transpileModule(readFileSync(new URL(file, import.meta.url), "utf8"), { compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 } }).outputText;
  const compiled = compile("../electron/discord-presence.ts");
  const card = {};
  runInNewContext(compile("../electron/discord-card.ts"), { exports: card });
  const clock = { now: 0 };
  const timers: Array<{ at: number; fn: () => void; cleared: boolean }> = [];
  const destroy = vi.fn().mockResolvedValue(undefined);
  const handlers = new Map<string, () => void>();
  const exports = {} as typeof import("../electron/discord-presence");
  runInNewContext(compiled, {
    exports, Date: { now: () => clock.now }, console: { log() {}, warn() {} },
    process: { pid: 1 },
    setTimeout: (fn: () => void, ms: number) => {
      const timer = { at: clock.now + ms, fn, cleared: false };
      timers.push(timer);
      return timer;
    },
    clearTimeout: (timer: { cleared: boolean }) => { timer.cleared = true; },
    require: (id: string) => id === "./discord-card" ? card : id === "./discord-ipc-path" ? { discordTransport: () => "ipc" } : ({ Client: class { on(event: string, fn: () => void) { handlers.set(event, fn); } login = login; destroy = destroy; request = request; clearActivity = clearActivity; } }),
  });
  /** Advance the clock and run timers that came due. */
  const advance = async (to: number) => {
    clock.now = to;
    for (const timer of timers.splice(0)) {
      if (timer.cleared) continue;
      if (timer.at <= to) timer.fn();
      else timers.push(timer);
    }
    await new Promise((resolve) => setImmediate(resolve));
  };
  return { exports, clock, destroy, request, clearActivity, advance, handlers, pendingTimers: () => timers.filter((t) => !t.cleared) };
}

it("backs off failed Discord connections and destroys each failed client", async () => {
  const login = vi.fn().mockRejectedValue(new Error("Discord is not running"));
  const { exports, clock, destroy } = load(login);
  exports.configureDiscordPresence({ clientId: "fixture" });
  for (let push = 0; push < 5; push++) await exports.pushDiscordActivity({ title: "Song", isPlaying: true });
  expect(login).toHaveBeenCalledTimes(1);
  expect(destroy).toHaveBeenCalledTimes(1);
  clock.now = 30_000;
  await exports.pushDiscordActivity({ title: "Song", isPlaying: true });
  expect(login).toHaveBeenCalledTimes(2);
  clock.now = 60_000;
  await exports.pushDiscordActivity({ title: "Song", isPlaying: true });
  expect(login).toHaveBeenCalledTimes(2);
  clock.now = 90_000;
  await exports.pushDiscordActivity({ title: "Song", isPlaying: true });
  expect(login).toHaveBeenCalledTimes(3);
});

it("resends the newest failed update once the backoff ends, without a new event", async () => {
  const login = vi.fn().mockRejectedValueOnce(new Error("Discord is not running")).mockResolvedValue(undefined);
  const { exports, request, advance, pendingTimers } = load(login);
  exports.configureDiscordPresence({ clientId: "fixture" });
  expect(await exports.pushDiscordActivity({ title: "Old", isPlaying: true, elapsedSec: 0 })).toMatchObject({ ok: false });
  expect(await exports.pushDiscordActivity({ title: "Song", isPlaying: true, elapsedSec: 10 })).toMatchObject({ ok: false });
  expect(pendingTimers()).toHaveLength(1);
  await advance(30_000);
  expect(login).toHaveBeenCalledTimes(2);
  expect(request).toHaveBeenCalledOnce();
  const activity = request.mock.calls[0][1].activity;
  expect(activity.details).toBe("Song");
  // Started 10 s in, 30 s before the resend: 40 s elapsed.
  expect(activity.timestamps.start).toBe(-10);
});

it("drops a pending resend when presence is cleared", async () => {
  const login = vi.fn().mockRejectedValueOnce(new Error("Discord is not running")).mockResolvedValue(undefined);
  const { exports, request, advance } = load(login);
  exports.configureDiscordPresence({ clientId: "fixture" });
  await exports.pushDiscordActivity({ title: "Song", isPlaying: true });
  await exports.clearDiscordActivity();
  await advance(30_000);
  expect(request).not.toHaveBeenCalled();
});

it("reconnects after Discord disconnects mid-track and restores the same presence", async () => {
  const login = vi.fn().mockResolvedValue(undefined);
  const { exports, request, advance, handlers } = load(login);
  exports.configureDiscordPresence({ clientId: "fixture" });
  await exports.pushDiscordActivity({ title: "Song", isPlaying: true, elapsedSec: 0 });
  expect(request).toHaveBeenCalledOnce();
  handlers.get("disconnected")!();
  await advance(30_000);
  expect(login).toHaveBeenCalledTimes(2);
  expect(request).toHaveBeenCalledTimes(2);
  const activity = request.mock.calls[1][1].activity;
  expect(activity.details).toBe("Song");
  // Still the original start time: the track kept playing through the outage.
  expect(activity.timestamps.start).toBe(0);
});

it("doesn't restore a cleared track when Discord disconnects during the clear", async () => {
  const login = vi.fn().mockResolvedValue(undefined);
  const during = { clear: () => {} };
  const clearActivity = vi.fn(async () => { during.clear(); });
  const { exports, request, advance, handlers } = load(login, undefined, clearActivity);
  during.clear = () => handlers.get("disconnected")!();
  exports.configureDiscordPresence({ clientId: "fixture" });
  await exports.pushDiscordActivity({ title: "Song", isPlaying: true, elapsedSec: 0 });
  await exports.clearDiscordActivity();
  expect(clearActivity).toHaveBeenCalledOnce();
  await advance(30_000);
  expect(request).toHaveBeenCalledOnce();
});

it("doesn't retry an older update that fails after a newer one, or after a clear", async () => {
  const login = vi.fn().mockResolvedValue(undefined);
  const failures: Array<(error: Error) => void> = [];
  const request = vi.fn()
    .mockResolvedValueOnce(undefined)
    .mockImplementationOnce(() => new Promise((_, reject) => { failures.push(reject); }))
    .mockResolvedValueOnce(undefined)
    .mockImplementationOnce(() => new Promise((_, reject) => { failures.push(reject); }));
  const { exports, advance, pendingTimers } = load(login, request);
  exports.configureDiscordPresence({ clientId: "fixture" });
  await exports.pushDiscordActivity({ title: "Connect", isPlaying: true });

  const older = exports.pushDiscordActivity({ title: "Older", isPlaying: true });
  // Let the older update reach Discord before the newer one starts.
  await new Promise((resolve) => setImmediate(resolve));
  await exports.pushDiscordActivity({ title: "Newer", isPlaying: true });
  failures[0](new Error("socket hiccup"));
  expect(await older).toMatchObject({ ok: false });
  expect(pendingTimers()).toHaveLength(0);

  const cleared = exports.pushDiscordActivity({ title: "Cleared", isPlaying: true });
  await new Promise((resolve) => setImmediate(resolve));
  await exports.clearDiscordActivity();
  failures[1](new Error("socket hiccup"));
  expect(await cleared).toMatchObject({ ok: false });
  expect(pendingTimers()).toHaveLength(0);
  await advance(60_000);
  expect(request).toHaveBeenCalledTimes(4);
});

it("doesn't show an update that was cleared while Discord was still connecting", async () => {
  let finishLogin!: () => void;
  const login = vi.fn(() => new Promise<void>((resolve) => { finishLogin = resolve; }));
  const { exports, request, pendingTimers } = load(login);
  exports.configureDiscordPresence({ clientId: "fixture" });
  const push = exports.pushDiscordActivity({ title: "Song", isPlaying: true });
  await exports.clearDiscordActivity();
  finishLogin();
  expect(await push).toMatchObject({ ok: false });
  expect(request).not.toHaveBeenCalled();
  expect(pendingTimers()).toHaveLength(0);
});

const DEFAULT_CARD = { details: "{title}", state: "{artist}", largeText: "{album}", statusName: "app", cover: true, playState: true, showPaused: true } as const;

it("draws the card from its options", async () => {
  const { exports, request } = load(vi.fn().mockResolvedValue(undefined));
  exports.configureDiscordPresence({
    clientId: "fixture",
    card: { ...DEFAULT_CARD, details: "{title} — {artist}", state: "", statusName: "details", cover: false, playState: false },
  });
  await exports.pushDiscordActivity({ title: "Song", artist: "Band", album: "Record", coverUrl: "https://cdn.example/c.jpg", isPlaying: true });
  const activity = request.mock.calls[0][1].activity;
  expect(activity.details).toBe("Song — Band");
  expect(activity.state).toBeUndefined();
  expect(activity.status_display_type).toBe(2);
  expect(activity.assets).toEqual({ large_image: "lumen", large_text: "Record" });
});

it("redraws what Discord shows when the card changes, keeping the track's start", async () => {
  const { exports, request, clock } = load(vi.fn().mockResolvedValue(undefined));
  exports.configureDiscordPresence({ clientId: "fixture", card: DEFAULT_CARD });
  await exports.pushDiscordActivity({ trackId: "t1", title: "Song", artist: "Band", isPlaying: true, elapsedSec: 0 });
  clock.now = 20_000;
  exports.configureDiscordPresence({ card: { ...DEFAULT_CARD, details: "{artist}" } });
  // An unchanged card sends nothing.
  exports.configureDiscordPresence({ card: { ...DEFAULT_CARD, details: "{artist}" } });
  await new Promise((resolve) => setImmediate(resolve));
  expect(request).toHaveBeenCalledTimes(2);
  const activity = request.mock.calls[1][1].activity;
  expect(activity.details).toBe("Band");
  expect(activity.timestamps.start).toBe(0);
});

it("clears the card while paused when it's set to, and restores it on play", async () => {
  const { exports, request, clearActivity } = load(vi.fn().mockResolvedValue(undefined));
  exports.configureDiscordPresence({ clientId: "fixture", card: { ...DEFAULT_CARD, showPaused: false } });
  const push = (isPlaying: boolean) => exports.pushDiscordActivity({ trackId: "t1", title: "Song", isPlaying });
  await push(true);
  expect(await push(false)).toEqual({ ok: true });
  expect(clearActivity).toHaveBeenCalledOnce();
  expect(request).toHaveBeenCalledOnce();
  await push(true);
  expect(request).toHaveBeenCalledTimes(2);
  expect(request.mock.lastCall![1].activity.assets.small_image).toBe("play");

  // Turning the option back on while paused shows the paused card.
  await push(false);
  expect(clearActivity).toHaveBeenCalledTimes(2);
  exports.configureDiscordPresence({ card: DEFAULT_CARD });
  await new Promise((resolve) => setImmediate(resolve));
  expect(request).toHaveBeenCalledTimes(3);
  expect(request.mock.lastCall![1].activity.assets.small_image).toBe("pause");
});

it("redraws the newest track when the card changes while that track's push is in flight", async () => {
  let finish!: () => void;
  const request = vi.fn()
    .mockResolvedValueOnce(undefined)
    .mockImplementationOnce(() => new Promise<void>((resolve) => { finish = resolve; }))
    .mockResolvedValue(undefined);
  const { exports } = load(vi.fn().mockResolvedValue(undefined), request);
  exports.configureDiscordPresence({ clientId: "fixture", card: DEFAULT_CARD });
  await exports.pushDiscordActivity({ trackId: "a", title: "Song A", isPlaying: true });
  const b = exports.pushDiscordActivity({ trackId: "b", title: "Song B", isPlaying: true });
  // B has reached Discord and waits on its reply when the card changes.
  await new Promise((resolve) => setImmediate(resolve));
  exports.configureDiscordPresence({ card: { ...DEFAULT_CARD, state: "on repeat" } });
  await new Promise((resolve) => setImmediate(resolve));
  finish();
  await b;
  await new Promise((resolve) => setImmediate(resolve));
  expect(request.mock.calls.map((call) => call[1].activity.details)).toEqual(["Song A", "Song B", "Song B"]);
  expect(request.mock.calls[2][1].activity.state).toBe("on repeat");
});

it("restores the newest track after a disconnect, not the last one Discord confirmed", async () => {
  const login = vi.fn().mockResolvedValue(undefined);
  const request = vi.fn()
    .mockResolvedValueOnce(undefined)
    .mockRejectedValueOnce(new Error("socket hiccup"))
    .mockResolvedValue(undefined);
  const { exports, advance, handlers } = load(login, request);
  exports.configureDiscordPresence({ clientId: "fixture", card: DEFAULT_CARD });
  await exports.pushDiscordActivity({ trackId: "a", title: "Song A", isPlaying: true });
  // B never reached Discord, and is waiting to be retried when Discord drops.
  await exports.pushDiscordActivity({ trackId: "b", title: "Song B", isPlaying: true });
  handlers.get("disconnected")!();
  await advance(1_000);
  await advance(30_000);
  expect(login).toHaveBeenCalledTimes(2);
  expect(request.mock.calls.at(-1)![1].activity.details).toBe("Song B");
});

it("takes a paused card down after a while, and a new push cancels that", async () => {
  const login = vi.fn().mockResolvedValue(undefined);
  const { exports, clearActivity, advance } = load(login);
  exports.configureDiscordPresence({ clientId: "fixture" });
  await exports.pushDiscordActivity({ trackId: "a", title: "Song", isPlaying: false });
  await advance(5 * 60_000);
  expect(clearActivity).not.toHaveBeenCalled();
  await advance(10 * 60_000);
  expect(clearActivity).toHaveBeenCalledTimes(1);

  await exports.pushDiscordActivity({ trackId: "a", title: "Song", isPlaying: false });
  await advance(15 * 60_000);
  await exports.pushDiscordActivity({ trackId: "a", title: "Song", isPlaying: true, elapsedSec: 1 });
  await advance(30 * 60_000);
  expect(clearActivity).toHaveBeenCalledTimes(1);
});

it("doesn't bring an expired paused card back through a reconnect queued just before", async () => {
  const login = vi.fn().mockResolvedValue(undefined);
  const { exports, request, advance, handlers } = load(login);
  exports.configureDiscordPresence({ clientId: "fixture" });
  await exports.pushDiscordActivity({ trackId: "a", title: "Song", isPlaying: false });
  expect(request).toHaveBeenCalledOnce();
  // Discord drops at 9:50; its reconnect is queued for 10:20, after the expiry.
  await advance(9 * 60_000 + 50_000);
  handlers.get("disconnected")!();
  await advance(10 * 60_000);
  await advance(11 * 60_000);
  expect(request).toHaveBeenCalledOnce();
});

it("keeps a newer failed update's retry when an older clear finishes", async () => {
  let finish!: () => void;
  const clear = vi.fn(() => new Promise<void>((resolve) => { finish = resolve; }));
  const { exports, request, advance } = load(vi.fn().mockResolvedValue(undefined), undefined, clear);
  exports.configureDiscordPresence({ clientId: "fixture" });
  await exports.pushDiscordActivity({ title: "Old", isPlaying: true });
  const clearing = exports.clearDiscordActivity();
  request.mockRejectedValueOnce(new Error("socket hiccup"));
  await exports.pushDiscordActivity({ title: "New", isPlaying: true });
  finish();
  await clearing;
  await advance(1000);
  expect(request.mock.calls.map((call) => call[1].activity.details)).toEqual(["Old", "New", "New"]);
});
