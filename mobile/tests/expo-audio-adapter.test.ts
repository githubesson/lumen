/**
 * Ordering tests for the expo-audio adapter. expo-audio's `seekTo` is an async
 * native function while `play` is sync, so an unawaited `seek(0)` + `play()`
 * pair (the repeat-one restart) can reach the native player in reverse order —
 * on iOS the reversed play() is consumed by the still-ended item and playback
 * stays paused at 0:00. The adapter must hold play() until the pending seek
 * settles.
 *
 * The adapter is a hook, but for a single render its hooks are trivial, so
 * React is shimmed and the hook is called as a plain function.
 */
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
// React is shimmed below; this factory performs a single render of the hook.
import { useExpoAudioAdapter as createTestAdapter } from "../adapters/expo-audio-adapter";

const h = vi.hoisted(() => {
  const calls: string[] = [];
  let resolveSeek: (() => void) | null = null;
  let rejectSeek: (() => void) | null = null;
  // The adapter makes two native players: smooth mix fades between them.
  // Calls on the second are recorded with a "b:" prefix.
  function makePlayer(prefix: string) {
    const player = {
      statusListener: null as ((status: unknown) => void) | null,
      currentStatus: { isLoaded: true, playing: false, didJustFinish: false, duration: 0 } as Record<string, unknown>,
      addListener: (_event: string, cb: (status: unknown) => void) => {
        player.statusListener = cb;
        return { remove: () => {} };
      },
      play: () => {
        calls.push(`${prefix}play`);
      },
      pause: () => {
        calls.push(`${prefix}pause`);
      },
      seekTo: (seconds: number) => {
        calls.push(`${prefix}seekTo`);
        return new Promise<void>((resolve, reject) => {
          resolveSeek = () => {
            player.currentTime = seconds;
            resolve();
          };
          rejectSeek = () => reject(new Error("seek failed"));
        });
      },
      replace: (source: { uri?: string }) => {
        calls.push(source.uri ? `${prefix}replace` : `${prefix}empty`);
      },
      setActiveForLockScreen: vi.fn(),
      updateLockScreenMetadata: vi.fn(),
      clearLockScreenControls: vi.fn(),
      currentTime: 0,
      duration: 0,
      volume: 1,
      muted: false,
    };
    return player;
  }
  const fakePlayer = makePlayer("");
  const secondPlayer = makePlayer("b:");
  type FakePlayer = typeof fakePlayer;
  const emitStatusOn = (player: FakePlayer, status: unknown, liveStatus = status) => {
    // Native events are snapshots: the live getter can already be ahead of
    // the event when JS receives it. Match them unless testing that delay.
    player.currentStatus = liveStatus as FakePlayer["currentStatus"];
    player.statusListener?.(status);
  };
  return {
    calls,
    record: vi.fn(),
    fakePlayer,
    secondPlayer,
    constructed: 0,
    finishSeek: () => resolveSeek?.(),
    captureSeekCompletion: () => resolveSeek,
    failSeek: () => rejectSeek?.(),
    emitStatusOn,
    emitStatus: (status: unknown, liveStatus = status) => emitStatusOn(fakePlayer, status, liveStatus),
  };
});

vi.mock("react", () => ({
  useCallback: (fn: unknown) => fn,
  useMemo: (fn: () => unknown) => fn(),
  useRef: (initial: unknown) => ({ current: initial }),
  useState: (initial: unknown) => [
    typeof initial === "function" ? (initial as () => unknown)() : initial,
    () => {},
  ],
  // Run effects immediately so the status-subscription effect registers its
  // listener on the fake player; cleanups are dropped (each test calls the
  // hook once and never re-renders).
  useEffect: (fn: () => unknown) => {
    fn();
  },
}));

vi.mock("expo-audio", () => ({
  clearPreloadedSource: async () => {},
  preload: async () => {},
}));

vi.mock("react-native", () => ({
  AppState: { currentState: "active", addEventListener: () => ({ remove() {} }) },
}));
vi.mock("expo-updates", () => ({ updateId: "test-update", runtimeVersion: "test-runtime" }));
vi.mock("../lib/diagnostics/playback", () => ({
  createPlaybackDiagnostics: () => ({ record: h.record, source() {}, observe() {} }),
}));

vi.mock("expo-modules-core", () => ({
  useReleasingSharedObject: (factory: () => unknown) => factory(),
}));

vi.mock("expo-audio/build/AudioModule", () => ({
  default: {
    AudioPlayer: class {
      constructor() {
        return h.constructed++ % 2 === 0 ? h.fakePlayer : h.secondPlayer;
      }
    },
  },
}));

/** Yield so already-resolved promise chains inside the adapter can run. */
const flushMicrotasks = () => new Promise<void>((r) => setTimeout(r, 0));

beforeEach(() => {
  vi.restoreAllMocks();
  h.record.mockClear();
  h.calls.length = 0;
  h.constructed = 0;
  for (const player of [h.fakePlayer, h.secondPlayer]) {
    player.currentTime = 0;
    player.duration = 0;
    player.volume = 1;
    player.muted = false;
    player.currentStatus = {
      isLoaded: true, playing: false, didJustFinish: false, duration: 0,
    };
    player.setActiveForLockScreen.mockClear();
    player.updateLockScreenMetadata.mockClear();
  }
});

describe("useExpoAudioAdapter seek/play ordering", () => {
  it("holds play() until a pending seek settles (repeat-one restart)", async () => {
    const adapter = createTestAdapter();

    adapter.seek(0);
    const playPromise = adapter.play();
    await flushMicrotasks();
    expect(h.calls).toEqual(["seekTo"]);

    h.finishSeek();
    await playPromise;
    expect(h.calls).toEqual(["seekTo", "play"]);
  });

  it("plays immediately when no seek is pending", async () => {
    const adapter = createTestAdapter();

    await adapter.play();
    expect(h.calls).toEqual(["play"]);
  });

  it("does not let a stale seek on the outgoing track delay the next one", async () => {
    const adapter = createTestAdapter();

    adapter.seek(0);
    adapter.load("https://example.test/next.mp3");
    await adapter.play();
    expect(h.calls).toEqual(["seekTo", "replace", "play"]);
  });

  it("clears the pending seek once it settles", async () => {
    const adapter = createTestAdapter();

    adapter.seek(0);
    h.finishSeek();
    await flushMicrotasks();
    const play = adapter.play();
    expect(h.calls).toEqual(["seekTo", "play"]);
    await play;
  });

  it.each(["load", "pause", "dispose"] as const)(
    "cancels a waiting restart when %s takes over",
    async (command) => {
      const adapter = createTestAdapter();
      adapter.seek(0);
      const pendingPlay = adapter.play();
      if (command === "load") adapter.load("https://example.test/next.mp3");
      else adapter[command]();
      h.finishSeek();
      await pendingPlay;
      expect(h.calls).not.toContain("play");
    },
  );

  it("reports seeked only after the native playhead has moved", async () => {
    const adapter = createTestAdapter();
    h.fakePlayer.currentTime = 40;
    const positions: number[] = [];
    adapter.on("seeked", () => positions.push(adapter.currentTime()));
    adapter.seek(90);
    expect(positions).toEqual([]);
    h.finishSeek();
    await flushMicrotasks();
    expect(positions).toEqual([90]);
  });

  it("does not publish a seek completion for a replaced track", async () => {
    const adapter = createTestAdapter();
    const seeked = vi.fn();
    adapter.on("seeked", seeked);
    adapter.seek(90);
    adapter.load("https://example.test/next.mp3");
    h.finishSeek();
    await flushMicrotasks();
    expect(seeked).not.toHaveBeenCalled();
  });

  it("reports a seek's target until it lands, and only the latest seek's end", async () => {
    const adapter = createTestAdapter();
    const seeked = vi.fn();
    adapter.on("seeked", seeked);
    h.fakePlayer.currentTime = 5;
    adapter.seek(10);
    const finishFirst = h.captureSeekCompletion();
    adapter.seek(90);
    finishFirst?.();
    await flushMicrotasks();
    expect(seeked).not.toHaveBeenCalled();
    expect(adapter.currentTime()).toBe(90);
    // The player couldn't seek: it is still where the first one took it.
    h.failSeek();
    await flushMicrotasks();
    expect(seeked).toHaveBeenCalledOnce();
    expect(adapter.currentTime()).toBe(10);
    await adapter.play();
    expect(h.calls.at(-1)).toBe("play");
  });
});

/**
 * Status → event translation. The shared core mirrors `pause` events straight
 * into `isPlaying`, so the adapter must dispatch `pause` only for genuine
 * pauses (user or system) — never for buffering stalls, natural track end, or
 * the paused statuses a source swap passes through.
 */
describe("useExpoAudioAdapter status → event translation", () => {
  const status = (over: Record<string, unknown>) => ({
    isLoaded: true,
    playing: false,
    didJustFinish: false,
    duration: 100,
    timeControlStatus: "paused",
    reasonForWaitingToPlay: "unknown",
    ...over,
  });
  const playingStatus = () =>
    status({ playing: true, timeControlStatus: "playing" });

  function setup() {
    const adapter = createTestAdapter();
    const events: string[] = [];
    adapter.on("play", () => events.push("play"));
    adapter.on("pause", () => events.push("pause"));
    adapter.on("ended", () => events.push("ended"));
    return { adapter, events };
  }

  it("dispatches pause when the system pauses playback (route loss, interruption)", () => {
    const { events } = setup();

    h.emitStatus(playingStatus());
    h.emitStatus(status({ playing: false, timeControlStatus: "paused" }));
    expect(events).toEqual(["play", "pause"]);
  });

  it("reports the position only while the audio is moving or paused", async () => {
    const { adapter } = setup();
    const times: number[] = [];
    adapter.on("timeupdate", () => times.push(adapter.currentTime()));
    const at = (currentTime: number, over = playingStatus()) => {
      h.fakePlayer.currentTime = currentTime;
      h.emitStatus({ ...over, currentTime });
    };
    at(10, status({ timeControlStatus: "waitingToPlayAtSpecifiedRate" }));
    expect(times).toEqual([]);
    at(10);
    // Core would act on a place the player may never reach: start the smooth
    // mix near the end, or count the song as played.
    adapter.seek(97);
    at(11);
    expect(times).toEqual([10]);
    h.failSeek();
    await flushMicrotasks();
    expect(times).toEqual([10, 11]);
    at(12, status({}));
    expect(times).toEqual([10, 11, 12]);
    // Landed where nothing is buffered yet.
    adapter.seek(50);
    h.fakePlayer.currentStatus = { ...playingStatus(), isLoaded: false };
    h.finishSeek();
    await flushMicrotasks();
    expect(times).toEqual([10, 11, 12]);
    // Paused, a seek starts nothing.
    h.fakePlayer.currentStatus = status({});
    adapter.seek(20);
    h.finishSeek();
    await flushMicrotasks();
    expect(times).toEqual([10, 11, 12]);
  });

  it("does not dispatch pause for a rebuffering stall", () => {
    const { events } = setup();

    h.emitStatus(playingStatus());
    h.emitStatus(
      status({
        playing: false,
        timeControlStatus: "waitingToPlayAtSpecifiedRate",
        reasonForWaitingToPlay: "toMinimizeStalls",
      }),
    );
    h.emitStatus(playingStatus());
    expect(events).toEqual(["play"]);
  });

  it.each(["paused", "noItemToPlay"])("does not turn a stale %s snapshot into a real pause while the stream buffers", (stale) => {
    const { adapter, events } = setup();
    // Replay the on-device 15:08:59 trace: waiting -> stale no-item snapshot,
    // while the live player is still waiting for enough buffered audio.
    const buffering = status({
      isLoaded: false,
      duration: 0,
      currentTime: 0,
      isBuffering: true,
      timeControlStatus: "waitingToPlayAtSpecifiedRate",
      reasonForWaitingToPlay: "toMinimizeStalls",
    });
    adapter.on("pause", () => adapter.pause());
    h.emitStatus(buffering);
    h.emitStatus({
      ...buffering,
      timeControlStatus: stale === "paused" ? "paused" : "waitingToPlayAtSpecifiedRate",
      reasonForWaitingToPlay: stale === "paused" ? "unknown" : stale,
    }, buffering);
    expect(events).toEqual(["play"]);
    expect(h.calls).not.toContain("pause");

    // Do not lose the playing diff: a subsequent real lock-screen/system
    // pause must still be delivered, even if playback never left buffering.
    h.emitStatus(status({ currentTime: 0, playing: false }));
    expect(events).toEqual(["play", "pause"]);
  });

  it("ignores a queued playing snapshot after the native player has paused", () => {
    const { events } = setup();
    h.emitStatus(playingStatus(), status({ currentTime: 91.593 }));
    expect(events).toEqual([]);
    h.emitStatus(playingStatus());
    expect(events).toEqual(["play"]);
  });

  it("dispatches pause when the user pauses during a stall", () => {
    const { events } = setup();

    h.emitStatus(playingStatus());
    h.emitStatus(
      status({
        playing: false,
        timeControlStatus: "waitingToPlayAtSpecifiedRate",
        reasonForWaitingToPlay: "toMinimizeStalls",
      }),
    );
    h.emitStatus(status({ playing: false, timeControlStatus: "paused" }));
    expect(events).toEqual(["play", "pause"]);
  });

  it("dispatches ended but not pause at natural track end", () => {
    const { events } = setup();

    h.emitStatus(playingStatus());
    h.emitStatus(status({ playing: false, didJustFinish: true }));
    expect(events).toEqual(["play", "ended"]);
  });

  it("preserves a finish notification while the live getter still reports playing", () => {
    const { events } = setup();
    h.emitStatus(playingStatus());
    // Seen at every successful album boundary in the device trace. The live
    // getter has no didJustFinish flag and can still be playing at delivery.
    h.emitStatus(status({ playing: false, didJustFinish: true, currentTime: 100 }),
      status({ playing: true, didJustFinish: false, currentTime: 100, timeControlStatus: "playing" }));
    expect(events).toEqual(["play", "ended"]);
  });

  it("does not cancel a loop when a paused tick arrives before the finish notification", async () => {
    const { adapter, events } = setup();
    // Match the core: a pause becomes a pause command; an end seeks and plays.
    adapter.on("pause", () => adapter.pause());
    let restart: Promise<void> | undefined;
    adapter.on("ended", () => {
      adapter.seek(0);
      restart = adapter.play();
    });
    h.emitStatus(playingStatus());
    // iOS's periodic observer and end observer are independent. Ordinary
    // snapshots always contain didJustFinish=false, even at the end.
    h.emitStatus(status({ currentTime: 100 }));
    h.emitStatus(status({ currentTime: 100, didJustFinish: true }));
    h.emitStatus(status({ currentTime: 0 }));
    h.finishSeek();
    await restart;

    expect(events).toEqual(["play", "ended"]);
    expect(h.calls).toEqual(["seekTo", "play"]);
  });

  it("still reports a system pause just before the end", () => {
    const { events } = setup();
    h.emitStatus(playingStatus());
    h.emitStatus(status({ currentTime: 99.9 }));
    expect(events).toEqual(["play", "pause"]);
  });

  it("does not dispatch pause for the source swap in load()", () => {
    const { adapter, events } = setup();

    h.emitStatus(playingStatus());
    adapter.load("https://example.test/next.mp3");
    // The incoming item reports paused/not-loaded until it starts.
    h.emitStatus(status({ playing: false, isLoaded: false, duration: 0 }));
    h.emitStatus(playingStatus());
    expect(events).toEqual(["play", "play"]);
  });

  it("preserves the incoming metadata reset when ended loads the next track", () => {
    const { adapter } = setup();
    const metadata = vi.fn();
    h.emitStatus(playingStatus());
    adapter.on("loadedmetadata", metadata);
    adapter.on("ended", () => adapter.load("https://example.test/next.mp3"));

    h.emitStatus(status({ didJustFinish: true }));
    // Both songs have the same duration and the replacement is already loaded.
    h.emitStatus(playingStatus());
    expect(metadata).toHaveBeenCalledOnce();
  });

  it("ignores an outgoing end immediately after loading another source", () => {
    const { adapter, events } = setup();
    h.emitStatus(playingStatus());
    adapter.load("https://example.test/next.mp3");
    h.emitStatus(status({ didJustFinish: true }));
    expect(events).toEqual(["play"]);

    h.emitStatus(playingStatus());
    h.emitStatus(status({ didJustFinish: true }));
    expect(events).toEqual(["play", "play", "ended"]);
  });
});

describe("useExpoAudioAdapter prepared track handoff", () => {
  const ready = { isLoaded: true, playing: false, didJustFinish: false, duration: 100 };

  async function prepare(isLoaded = false) {
    const adapter = createTestAdapter();
    adapter.prepareNext!("https://example.test/next.mp3");
    await flushMicrotasks();
    h.fakePlayer.currentStatus = { ...ready, isLoaded };
    expect(adapter.activatePrepared!("https://example.test/next.mp3")).toBe(true);
    return adapter;
  }

  it("pauses on deferred native play failure without throwing, then allows retry", async () => {
    const adapter = await prepare();
    const pause = vi.fn();
    const play = vi.fn();
    adapter.on("pause", pause);
    adapter.on("play", play);
    const warning = vi.spyOn(console, "warn").mockImplementation(() => {});
    const error = new Error("audio session activation failed");
    vi.spyOn(h.fakePlayer, "play").mockImplementationOnce(() => { throw error; });

    // Even a snapshot marked playing must not undo the failed-start pause.
    expect(() => h.emitStatus({ ...ready, playing: true })).not.toThrow();
    expect(pause).toHaveBeenCalledOnce();
    expect(play).not.toHaveBeenCalled();
    expect(warning).toHaveBeenCalledWith("Could not start prepared audio playback", error);

    await adapter.play();
    expect(h.calls.at(-1)).toBe("play");
  });

  it.each([false, true])("ignores outgoing ends after prepared activation (already loaded: %s)", async (isLoaded) => {
    const adapter = await prepare(isLoaded);
    const ended = vi.fn();
    adapter.on("ended", ended);

    h.emitStatus({ ...ready, didJustFinish: true });
    expect(ended).not.toHaveBeenCalled();
    expect(h.calls.filter((call) => call === "play")).toHaveLength(isLoaded ? 1 : 0);

    h.emitStatus(ready);
    expect(h.calls.at(-1)).toBe("play");
    h.emitStatus({ ...ready, playing: true });
    h.emitStatus({ ...ready, didJustFinish: true });
    expect(ended).toHaveBeenCalledOnce();
  });

  it("publishes the loaded duration even when starting the prepared song fails", async () => {
    const adapter = await prepare();
    const durations: number[] = [];
    adapter.on("loadedmetadata", () => durations.push(adapter.duration()));
    vi.spyOn(console, "warn").mockImplementation(() => {});
    vi.spyOn(h.fakePlayer, "play").mockImplementationOnce(() => {
      throw new Error("audio session activation failed");
    });
    h.fakePlayer.duration = ready.duration;

    h.emitStatus(ready);
    expect(durations).toEqual([100]);

    await adapter.play();
    h.emitStatus({ ...ready, playing: true });
    expect(durations).toEqual([100]);
  });

  it("honors pause while the prepared song is loading", async () => {
    const adapter = await prepare();
    adapter.pause();
    h.emitStatus(ready);
    expect(h.calls).not.toContain("play");
    await adapter.play();
    expect(h.calls.at(-1)).toBe("play");
  });

  it("does not start another song when the outgoing seek completes", async () => {
    const adapter = createTestAdapter();
    adapter.seek(0);
    const pendingPlay = adapter.play();
    adapter.prepareNext!("https://example.test/next.mp3");
    await flushMicrotasks();
    h.fakePlayer.currentStatus = ready;
    expect(adapter.activatePrepared!("https://example.test/next.mp3")).toBe(true);
    adapter.pause();
    h.finishSeek();
    await pendingPlay;
    expect(h.calls).toEqual(["seekTo", "replace", "play", "pause"]);
  });

  it("loads the still-preloaded next track afresh when iOS refuses the handoff", async () => {
    const adapter = createTestAdapter();
    const metadata = vi.fn();
    adapter.on("loadedmetadata", metadata);
    adapter.prepareNext!("https://example.test/next.mp3");
    await flushMicrotasks();
    // Picking that track in the queue drops the preload, but natively only
    // once clearPreloadedSource() runs, after load()'s replace().
    adapter.clearPrepared!();
    const replace = vi.spyOn(h.fakePlayer, "replace").mockImplementationOnce(() => {
      throw new Error("Exception in HostFunction: <unknown>");
    });

    expect(() => adapter.load("https://example.test/next.mp3")).not.toThrow();
    expect(replace).toHaveBeenCalledTimes(2);
    expect(replace).toHaveBeenLastCalledWith({ uri: "https://example.test/next.mp3" });
    expect(h.record).toHaveBeenCalledWith("audio-preload-handoff-failed");

    h.emitStatus({ ...ready, isLoaded: false, duration: 0 });
    h.emitStatus(ready);
    expect(metadata).toHaveBeenCalledOnce();
  });

  it("still throws when loading a fresh copy fails too", () => {
    const adapter = createTestAdapter();
    vi.spyOn(h.fakePlayer, "replace").mockImplementation(() => {
      throw new Error("Exception in HostFunction: <unknown>");
    });
    expect(() => adapter.load("https://example.test/next.mp3")).toThrow("HostFunction");
  });
});

describe("useExpoAudioAdapter source failures", () => {
  const status = (over: Record<string, unknown> = {}) => ({
    isLoaded: false,
    playing: false,
    didJustFinish: false,
    duration: 0,
    timeControlStatus: "paused",
    reasonForWaitingToPlay: "unknown",
    error: null,
    ...over,
  });

  function setup() {
    const adapter = createTestAdapter();
    const error = vi.fn();
    adapter.on("error", error);
    adapter.load("https://example.test/tidal.m3u8");
    return { adapter, error };
  }

  it("reports a failed source once and records it in the diagnostics", () => {
    const { error } = setup();
    // The swap's own status, then the native failure (sent once).
    h.emitStatus(status());
    h.emitStatus(status({ error: "The server returned 502." }));
    h.emitStatus(status());
    expect(error).toHaveBeenCalledOnce();
    expect(h.record).toHaveBeenCalledWith("audio-event", expect.objectContaining({ event: "error" }));
  });

  it("reports a source that fails in its first status", () => {
    const { adapter, error } = setup();
    // A refused stream fails before any other status.
    h.emitStatus(status({ error: "The server returned 502." }));
    expect(error).toHaveBeenCalledOnce();

    // Retrying loads it again; failing at once again is a new failure.
    adapter.load("https://example.test/tidal.m3u8");
    h.emitStatus(status({ error: "The server returned 502." }));
    expect(error).toHaveBeenCalledTimes(2);

    // So is the first status of a source that replaced a loaded one.
    adapter.load("https://example.test/local.flac");
    h.emitStatus(status({ isLoaded: true, duration: 200 }));
    adapter.load("https://example.test/tidal.m3u8");
    h.emitStatus(status({ error: "The server returned 502." }));
    expect(error).toHaveBeenCalledTimes(3);
  });

  it("does not fail the new source with a still-loading outgoing one's queued error", () => {
    const { adapter, error } = setup();
    // Replaced while still loading: its failure was already on its way.
    adapter.load("https://example.test/other.m3u8");
    h.emitStatus(status({ error: "The outgoing item failed." }));
    expect(error).not.toHaveBeenCalled();
    expect(h.record).toHaveBeenCalledWith("audio-error-suppressed", {}, expect.anything());

    h.emitStatus(status({ error: "The new item failed." }));
    expect(error).toHaveBeenCalledOnce();
  });
});

describe("useExpoAudioAdapter smooth mix", () => {
  const next = "https://example.test/next.mp3";
  const loaded = {
    isLoaded: true,
    playing: false,
    didJustFinish: false,
    duration: 200,
    timeControlStatus: "paused",
    reasonForWaitingToPlay: "unknown",
  };
  const playing = { ...loaded, playing: true, timeControlStatus: "playing" };

  // The first player plays the current song at 0.8 with the lock screen on
  // it, and the next song is preloaded.
  async function playingWithNextReady() {
    const adapter = createTestAdapter();
    const events: string[] = [];
    for (const event of ["loadedmetadata", "play", "pause", "ended", "error"] as const) {
      adapter.on(event, () => events.push(event));
    }
    adapter.setVolume(0.8);
    adapter.load("https://example.test/one.mp3");
    adapter.setActiveForLockScreen(true, { title: "One" }, {});
    h.emitStatus(playing);
    adapter.prepareNext!(next);
    await flushMicrotasks();
    h.secondPlayer.currentStatus = { ...loaded, isLoaded: false };
    events.length = 0;
    h.calls.length = 0;
    vi.useFakeTimers({ toFake: ["setInterval", "clearInterval", "performance"] });
    return { adapter, events };
  }

  // Start a 4s crossfade and let the second player load and play.
  async function crossfading() {
    const setup = await playingWithNextReady();
    expect(setup.adapter.crossfadeToPrepared!(next, 4)).toBe(true);
    h.emitStatusOn(h.secondPlayer, loaded);
    h.emitStatusOn(h.secondPlayer, playing);
    return setup;
  }

  afterEach(() => {
    vi.useRealTimers();
  });

  it("fades the next song in on the second player, then empties the first", async () => {
    const { adapter, events } = await playingWithNextReady();
    expect(adapter.crossfadeToPrepared!(next, 4)).toBe(true);
    expect(h.calls).toEqual(["b:replace"]);
    expect(h.secondPlayer.volume).toBe(0);
    expect(h.fakePlayer.volume).toBeCloseTo(0.8);
    // The lock screen and its commands follow the song.
    expect(h.secondPlayer.setActiveForLockScreen).toHaveBeenCalledWith(true, { title: "One" }, {});

    // It starts once loaded, as a prepared song does.
    h.emitStatusOn(h.secondPlayer, loaded);
    expect(h.calls).toEqual(["b:replace", "b:play"]);
    h.emitStatusOn(h.secondPlayer, playing);
    expect(events).toEqual(["loadedmetadata", "play"]);

    vi.advanceTimersByTime(2000);
    expect(h.secondPlayer.volume).toBeCloseTo(0.8 * Math.SQRT1_2);
    expect(h.fakePlayer.volume).toBeCloseTo(0.8 * Math.SQRT1_2);
    // The fading song's end isn't the current song's.
    h.emitStatus({ ...loaded, didJustFinish: true, currentTime: 200 });
    expect(events).toEqual(["loadedmetadata", "play"]);

    vi.advanceTimersByTime(2000);
    expect(h.calls).toEqual(["b:replace", "b:play", "pause", "empty"]);
    expect(h.secondPlayer.volume).toBeCloseTo(0.8);
    // The idle player stays silent.
    expect(h.fakePlayer.volume).toBe(0);

    // From here the second player is the player.
    h.secondPlayer.duration = 180;
    expect(adapter.duration()).toBe(180);
    adapter.updateLockScreenMetadata({ title: "Two" });
    expect(h.secondPlayer.updateLockScreenMetadata).toHaveBeenCalledWith({ title: "Two" });
    adapter.pause();
    expect(h.calls.at(-1)).toBe("b:pause");
  });

  it("stops the fading song at once on a pause", async () => {
    const { adapter } = await crossfading();
    vi.advanceTimersByTime(1000);
    adapter.setVolume(0.4);
    expect(h.secondPlayer.volume).toBeCloseTo(0.4 * Math.sin(Math.PI / 8));
    expect(h.fakePlayer.volume).toBeCloseTo(0.4 * Math.cos(Math.PI / 8));

    adapter.pause();
    expect(h.calls).toEqual(["b:replace", "b:play", "pause", "empty", "b:pause"]);
    expect(h.secondPlayer.volume).toBeCloseTo(0.4);
    expect(h.fakePlayer.volume).toBe(0);
  });

  it("reports a system pause of the incoming song, and the pause that follows ends the fade", async () => {
    const { adapter, events } = await crossfading();
    vi.advanceTimersByTime(1000);
    // An interruption pauses both players; only the active one's pause counts.
    h.emitStatus(loaded);
    h.emitStatusOn(h.secondPlayer, loaded);
    expect(events).toEqual(["loadedmetadata", "play", "pause"]);

    // The core answers with pause(), which stops and empties the fading song.
    adapter.pause();
    expect(h.calls).toEqual(["b:replace", "b:play", "pause", "empty", "b:pause"]);
  });

  it("reports the incoming song failing as it starts", async () => {
    const { adapter, events } = await playingWithNextReady();
    expect(adapter.crossfadeToPrepared!(next, 4)).toBe(true);
    h.emitStatusOn(h.secondPlayer, { ...loaded, isLoaded: false, duration: 0, error: "The server returned 502." });
    expect(events).toEqual(["error"]);
    expect(h.calls).toEqual(["b:replace"]);
  });

  it("ends the fade at once on a seek", async () => {
    const { adapter } = await crossfading();
    adapter.seek(30);
    expect(h.calls).toEqual(["b:replace", "b:play", "pause", "empty", "b:seekTo"]);
    expect(vi.getTimerCount()).toBe(0);
  });

  it("ends the fade at once on a new source, which loads on the active player", async () => {
    const { adapter } = await crossfading();
    adapter.load("https://example.test/three.mp3");
    expect(h.calls).toEqual(["b:replace", "b:play", "pause", "empty", "b:replace"]);
    expect(vi.getTimerCount()).toBe(0);
    expect(h.secondPlayer.volume).toBeCloseTo(0.8);
    expect(h.fakePlayer.volume).toBe(0);
  });

  it("swaps back to the first player for the next crossfade", async () => {
    const { adapter } = await crossfading();
    vi.advanceTimersByTime(4000);
    adapter.updateLockScreenMetadata({ title: "Two" });
    const third = "https://example.test/third.mp3";
    adapter.prepareNext!(third);
    await flushMicrotasks();
    // Emptied after its fade.
    h.fakePlayer.currentStatus = { ...loaded, isLoaded: false };
    h.calls.length = 0;

    expect(adapter.crossfadeToPrepared!(third, 3)).toBe(true);
    expect(h.calls).toEqual(["replace"]);
    expect(h.fakePlayer.setActiveForLockScreen).toHaveBeenCalledWith(true, { title: "Two" }, {});
    h.emitStatus(loaded);
    expect(h.calls).toEqual(["replace", "play"]);
  });

  it("pauses a player something native restarts after its fade", async () => {
    const { events } = await crossfading();
    // Mid-fade, the outgoing player is meant to play.
    h.emitStatus(playing);
    expect(h.calls).toEqual(["b:replace", "b:play"]);

    vi.advanceTimersByTime(4000);
    h.calls.length = 0;
    h.emitStatus(playing);
    expect(h.calls).toEqual(["pause"]);
    expect(events).toEqual(["loadedmetadata", "play"]);
  });

  it("doesn't fade from a song the system just paused", async () => {
    const { adapter } = await playingWithNextReady();
    // The live status already says paused when the timeupdate arrives.
    h.fakePlayer.currentStatus = loaded;
    expect(adapter.crossfadeToPrepared!(next, 4)).toBe(false);
    expect(h.calls).toEqual([]);
    expect(h.secondPlayer.setActiveForLockScreen).not.toHaveBeenCalled();
  });

  it("changes nothing until the requested song is preloaded", async () => {
    const adapter = createTestAdapter();
    adapter.load("https://example.test/one.mp3");
    h.emitStatus(playing);
    adapter.prepareNext!(next);
    h.calls.length = 0;
    expect(adapter.crossfadeToPrepared!(next, 4)).toBe(false);
    await flushMicrotasks();
    expect(adapter.crossfadeToPrepared!("https://example.test/other.mp3", 4)).toBe(false);
    expect(h.calls).toEqual([]);
    expect(adapter.crossfadeToPrepared!(next, 4)).toBe(true);
    adapter.dispose();
  });
});

describe("forced offline playback", () => {
  it("removes a remote cover before the native item changes and rejects stale lock-screen writes", () => {
    let forced = false;
    const adapter = createTestAdapter(() => forced);
    const metadata = { title: "Test", artworkUrl: "https://lumen.test/api/albums/test/cover?size=1024" };
    adapter.load("https://lumen.test/stream");
    adapter.setActiveForLockScreen(true, metadata);
    h.fakePlayer.updateLockScreenMetadata.mockImplementationOnce(() => h.calls.push("metadata"));
    forced = true;
    adapter.stopStreaming();
    expect(h.calls).toEqual(["replace", "metadata", "pause", "empty"]);
    expect(h.fakePlayer.updateLockScreenMetadata).toHaveBeenLastCalledWith({ title: "Test" });
    adapter.updateLockScreenMetadata(metadata);
    expect(h.fakePlayer.updateLockScreenMetadata).toHaveBeenLastCalledWith({ title: "Test" });
    adapter.setActiveForLockScreen(true, metadata);
    expect(h.fakePlayer.setActiveForLockScreen).toHaveBeenLastCalledWith(true, { title: "Test" }, undefined);
    const local = { title: "Test", artworkUrl: "file:///download.jpg" };
    adapter.updateLockScreenMetadata(local);
    expect(h.fakePlayer.updateLockScreenMetadata).toHaveBeenLastCalledWith(local);
    forced = false;
    adapter.updateLockScreenMetadata(metadata);
    expect(h.fakePlayer.updateLockScreenMetadata).toHaveBeenLastCalledWith(metadata);
  });

  it("releases a stream, ignores stale native resume and restores position only on a play command", async () => {
    let forced = false;
    const adapter = createTestAdapter(() => forced);
    const paused = vi.fn();
    adapter.on("pause", paused);
    adapter.load("https://lumen.test/stream");
    await adapter.play();
    h.fakePlayer.currentTime = 27;
    h.fakePlayer.duration = 180;
    forced = true;
    adapter.stopStreaming();
    expect(h.calls).toEqual(["replace", "play", "pause", "empty"]);
    expect(paused).toHaveBeenCalledOnce();
    h.emitStatus({ playing: true, isLoaded: true, duration: 180 });
    expect(h.calls.at(-1)).toBe("pause");
    await expect(adapter.play()).rejects.toThrow("offline");
    expect(adapter.currentTime()).toBe(27);
    expect(adapter.duration()).toBe(180);
    forced = false;
    expect(h.calls.filter((event) => event === "play")).toHaveLength(1);
    const playing = adapter.play();
    expect(h.calls.slice(-2)).toEqual(["replace", "seekTo"]);
    h.finishSeek();
    await playing;
    expect(h.calls.at(-1)).toBe("play");
    expect(h.fakePlayer.currentTime).toBe(27);
  });

  it("keeps local files running and rejects attempts to activate a stale remote preload", async () => {
    let forced = false;
    const adapter = createTestAdapter(() => forced);
    adapter.load("file:///download.m4a");
    await adapter.play();
    h.emitStatus({ playing: true, isLoaded: true, duration: 180 });
    adapter.prepareNext?.("https://lumen.test/stream");
    await flushMicrotasks();
    forced = true;
    adapter.stopStreaming();
    expect(adapter.activatePrepared?.("https://lumen.test/stream")).toBe(false);
    expect(adapter.crossfadeToPrepared?.("https://lumen.test/stream", 3)).toBe(false);
    expect(h.calls).toEqual(["replace", "play"]);
    forced = false;
    expect(adapter.crossfadeToPrepared?.("https://lumen.test/stream", 3)).toBe(true);
    adapter.dispose();
  });
});
