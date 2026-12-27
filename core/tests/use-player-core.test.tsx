// @vitest-environment jsdom
import { act, cleanup, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TrackListItem } from "../src/api";
import { api } from "../src/api";
import { playlistEntryToTrack } from "../src/track";
import { ApiError } from "../src/api-transport";
import type { AudioAdapter, AudioAdapterEvent } from "../src/player/audio-adapter";
import type { PlayerControls } from "../src/player/player-core";
import type { Storage } from "../src/storage";
import {
  usePlayerCore,
  type UsePlayerCoreOptions,
} from "../src/player/use-player-core";
import { deferred } from "./deferred";

// use-player-core only touches the network through these; keep them silent.
vi.mock("../src/api", () => ({
  api: {
    getSongRadio: vi.fn(),
    updateNowPlaying: vi.fn(() => Promise.resolve()),
    recordPlay: vi.fn(() => Promise.resolve()),
    scrobbleTrack: vi.fn(() => Promise.resolve()),
  },
  streamUrl: (id: string) => `test://stream/${id}`,
}));

const t = (id: string): TrackListItem => ({
  id,
  title: `Track ${id}`,
  duration_ms: 180_000,
});

function createFakeAdapter() {
  const listeners = new Map<AudioAdapterEvent, Set<() => void>>();
  const state = {
    url: null as string | null,
    time: 0,
    dur: 0,
    playing: false,
  };
  const adapter: AudioAdapter = {
    load: vi.fn((url: string) => {
      state.url = url;
      state.time = 0;
    }),
    play: vi.fn(async () => {
      state.playing = true;
    }),
    pause: vi.fn(() => {
      state.playing = false;
    }),
    seek: vi.fn((seconds: number) => {
      state.time = seconds;
    }),
    setVolume: vi.fn(),
    setMuted: vi.fn(),
    prepareNext: vi.fn(),
    currentTime: () => state.time,
    duration: () => state.dur,
    on(event, handler) {
      let set = listeners.get(event);
      if (!set) {
        set = new Set();
        listeners.set(event, set);
      }
      set.add(handler);
      return () => {
        set!.delete(handler);
      };
    },
    dispose: vi.fn(),
  };
  const emit = (event: AudioAdapterEvent) => {
    for (const fn of listeners.get(event) ?? []) fn();
  };
  return { adapter, state, emit };
}

function createMemoryStorage(): Storage {
  const map = new Map<string, string>();
  return {
    getItem: async (key) => map.get(key) ?? null,
    setItem: async (key, value) => {
      map.set(key, value);
    },
    removeItem: async (key) => {
      map.delete(key);
    },
  };
}

async function setup(options: Partial<UsePlayerCoreOptions> = {}) {
  const fake = createFakeAdapter();
  const config = {
    adapter: fake.adapter,
    storage: createMemoryStorage(),
    interpolateProgress: false,
    ...options,
  };
  const utils = renderHook(() => usePlayerCore(config));
  // Flush the volume-hydration microtask so later assertions are stable.
  await act(async () => {});
  return { ...fake, ...utils };
}

const queue4 = () => [t("a"), t("b"), t("c"), t("d")];
const ids = (tracks: TrackListItem[]) => tracks.map((track) => track.id);

beforeEach(() => {
  vi.clearAllMocks();
  // A failed stream is asked for again; unless a test answers, it never is.
  vi.stubGlobal("fetch", vi.fn(() => new Promise<Response>(() => {})));
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("usePlayerCore", () => {
  it("keeps local playback and listening time live without sending reports while offline", async () => {
    let offline = true;
    const now = vi.spyOn(performance, "now").mockReturnValue(0);
    try {
      const { result, state, emit, rerender } = await setup({
        isOffline: () => offline, resolveTrackUri: (id) => `file:///${id}`,
      });
      act(() => result.current.controls.play(t("a")));
      state.time = 95;
      state.dur = 180;
      now.mockReturnValue(95_000);
      act(() => emit("timeupdate"));
      expect(api.updateNowPlaying).not.toHaveBeenCalled();
      expect(api.recordPlay).not.toHaveBeenCalled();
      expect(api.scrobbleTrack).not.toHaveBeenCalled();
      offline = false;
      rerender();
      act(() => { emit("timeupdate"); emit("timeupdate"); });
      expect(api.updateNowPlaying).toHaveBeenCalledExactlyOnceWith("a");
      expect(api.recordPlay).toHaveBeenCalledOnce();
      expect(api.scrobbleTrack).toHaveBeenCalledOnce();
      offline = true;
      act(() => result.current.controls.setRepeat("one"));
      act(() => emit("ended"));
      expect(api.updateNowPlaying).toHaveBeenCalledOnce();
    } finally {
      now.mockRestore();
    }
  });

  it("checks live offline and paused state before preparing, reporting or probing", async () => {
    let offline = false;
    const { result, state, emit, adapter } = await setup({ isOffline: () => offline });
    const tracks = queue4();
    act(() => result.current.controls.play(tracks[0], tracks));
    state.time = 140;
    state.dur = 180;
    offline = true; // Native callbacks can run before the provider re-renders.
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).not.toHaveBeenCalled();
    expect(api.recordPlay).not.toHaveBeenCalled();
    act(() => emit("error"));
    expect(fetch).not.toHaveBeenCalled();
    offline = false;
    act(() => result.current.controls.play(tracks[0], tracks));
    state.time = 140;
    act(() => { emit("pause"); emit("timeupdate"); });
    expect(adapter.prepareNext).not.toHaveBeenCalled();
    act(() => { emit("play"); emit("timeupdate"); });
    expect(adapter.prepareNext).toHaveBeenCalledExactlyOnceWith("test://stream/b");
  });

  it("drops obsolete preparation, reselects an offline file and hands it off gaplessly", async () => {
    let offline = false;
    const { result, state, emit, adapter, rerender } = await setup({
      isOffline: () => offline,
      isTrackPlayable: (id) => !offline || id !== "b",
      resolveTrackUri: (id) => id !== "b" ? `file:///${id}` : null,
    });
    adapter.clearPrepared = vi.fn();
    adapter.activatePrepared = vi.fn(() => true);
    const tracks = queue4();
    act(() => result.current.controls.play(tracks[0], tracks));
    state.time = 150;
    state.dur = 180;
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenCalledWith("test://stream/b");
    offline = true;
    rerender();
    expect(adapter.clearPrepared).toHaveBeenCalledOnce();
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenLastCalledWith("file:///c");
    act(() => emit("ended"));
    expect(adapter.activatePrepared).toHaveBeenCalledExactlyOnceWith("file:///c");
    expect(result.current.state.current?.id).toBe("c");
  });

  it("separates volume and mute writes during slider changes", async () => {
    const { result, adapter } = await setup();
    vi.mocked(adapter.setMuted).mockClear();
    vi.mocked(adapter.setVolume).mockClear();
    for (let i = 1; i <= 30; i++) act(() => result.current.controls.setVolume(i / 100));
    expect(adapter.setVolume).toHaveBeenCalledTimes(30);
    expect(adapter.setMuted).not.toHaveBeenCalled();
    act(() => result.current.controls.setMuted(true));
    expect(adapter.setVolume).toHaveBeenCalledTimes(30);
    expect(adapter.setMuted).toHaveBeenCalledExactlyOnceWith(true);
  });

  it("reads each native sample only once and learns duration without loadedmetadata", async () => {
    vi.useFakeTimers();
    try {
      const { result, state, emit, adapter, unmount } = await setup({ interpolateProgress: true });
      const readTime = vi.spyOn(adapter, "currentTime");
      const readDuration = vi.spyOn(adapter, "duration");
      act(() => result.current.controls.play(t("a")));
      state.dur = 180;
      for (let i = 0; i < 60; i++) {
        state.time = i;
        act(() => emit("timeupdate"));
        act(() => vi.advanceTimersByTime(1000));
      }
      expect(readTime).toHaveBeenCalledTimes(60);
      expect(readDuration).toHaveBeenCalledTimes(60);
      expect(result.current.time).toMatchObject({ duration: 180, currentTime: 60 });
      act(() => result.current.controls.play(t("b")));
      expect(result.current.time.duration).toBe(0);
      unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("freezes progress and excludes buffering from listening time until audio resumes", async () => {
    vi.useFakeTimers();
    try {
      const { result, state, emit, unmount } = await setup({ interpolateProgress: true });
      act(() => result.current.controls.play(t("a")));
      state.dur = 180;
      act(() => emit("play"));
      act(() => emit("timeupdate"));
      act(() => vi.advanceTimersByTime(36_000));
      state.time = 36;
      act(() => emit("timeupdate"));
      act(() => emit("waiting"));
      act(() => vi.advanceTimersByTime(23_000));
      expect(result.current.state.isPlaying).toBe(true);
      expect.soft(result.current.time.position()).toBe(36);
      expect.soft(result.current.time.currentTime).toBe(36);

      act(() => emit("timeupdate"));
      act(() => vi.advanceTimersByTime(31_000));
      state.time = 67;
      act(() => emit("timeupdate"));
      expect.soft(api.scrobbleTrack).not.toHaveBeenCalled();
      expect(result.current.time.position()).toBe(67);
      act(() => vi.advanceTimersByTime(23_000));
      state.time = 90;
      act(() => emit("timeupdate"));
      expect(api.scrobbleTrack).toHaveBeenCalledExactlyOnceWith("a", expect.any(Number), 90);
      unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("keeps a wait that started before the next track committed out of its listening time", async () => {
    vi.useFakeTimers();
    try {
      const { result, state, emit, unmount } = await setup();
      const tracks = queue4();
      act(() => result.current.controls.play(tracks[0], tracks));
      // An unprepared successor starts inside the ended handler. Its events
      // can reach the player before React runs the track-change effect.
      act(() => {
        emit("ended");
        emit("play");
        emit("waiting");
      });
      expect(result.current.state.current?.id).toBe("b");
      state.dur = 180;
      act(() => vi.advanceTimersByTime(23_000));
      act(() => emit("timeupdate"));
      act(() => vi.advanceTimersByTime(67_000));
      state.time = 67;
      act(() => emit("timeupdate"));
      expect.soft(api.scrobbleTrack).not.toHaveBeenCalled();
      act(() => vi.advanceTimersByTime(23_000));
      state.time = 90;
      act(() => emit("timeupdate"));
      expect(api.scrobbleTrack).toHaveBeenCalledExactlyOnceWith("b", expect.any(Number), 90);
      unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("reads the exact position between clock updates, and from a seek's target at once", async () => {
    vi.useFakeTimers();
    try {
      const { result, state, emit, unmount } = await setup({ interpolateProgress: true });
      act(() => result.current.controls.play(t("a")));
      state.dur = 180;
      state.time = 20;
      act(() => emit("timeupdate"));
      act(() => vi.advanceTimersByTime(130));
      expect(result.current.time.position()).toBeCloseTo(20.13, 5);

      act(() => result.current.controls.seek(90));
      act(() => vi.advanceTimersByTime(300));
      expect(result.current.time.position()).toBe(90);
      expect(result.current.time.currentTime).toBe(90);
      act(() => emit("seeked"));
      act(() => vi.advanceTimersByTime(300));
      expect(result.current.time.position()).toBe(90);
      act(() => emit("timeupdate"));
      act(() => vi.advanceTimersByTime(300));
      expect(result.current.time.position()).toBeCloseTo(90.3, 5);

      state.time = 90.4;
      act(() => emit("pause"));
      act(() => vi.advanceTimersByTime(5000));
      expect(result.current.time.position()).toBe(90.4);
      unmount();
    } finally {
      vi.useRealTimers();
    }
  });

  it("gates direct play calls before changing the queue or loading a stream", async () => {
    let offline = false;
    const { result, adapter } = await setup({
      isTrackPlayable: (id) => !offline || id === "a",
      resolveTrackUri: (id) => id === "a" ? "file:///a.mp3" : undefined,
    });
    act(() => result.current.controls.play(t("a"), [t("a")]));
    act(() => result.current.controls.pause());
    const previousState = result.current.state;
    vi.mocked(adapter.load).mockClear();
    vi.mocked(adapter.play).mockClear();

    // Remote commands use these raw controls even when the socket stays online.
    offline = true;
    act(() => {
      expect(result.current.controls.play(t("b"), queue4())).toBe(false);
    });
    expect(result.current.state).toEqual(previousState);
    expect(adapter.load).not.toHaveBeenCalled();
    expect(adapter.play).not.toHaveBeenCalled();

    act(() => result.current.controls.play(t("a")));
    expect(result.current.state.isPlaying).toBe(true);
    offline = false;
    act(() => result.current.controls.play(t("b")));
    expect(adapter.load).toHaveBeenCalledWith("test://stream/b");
  });

  it("play() loads the track, sets the queue and starts playback", async () => {
    const { result, adapter, state } = await setup();
    act(() => result.current.controls.play(t("b"), queue4()));

    expect(result.current.state.current?.id).toBe("b");
    expect(result.current.state.queue.map((x) => x.id)).toEqual([
      "a",
      "b",
      "c",
      "d",
    ]);
    expect(result.current.state.index).toBe(1);
    expect(result.current.state.isPlaying).toBe(true);
    expect(adapter.load).toHaveBeenCalledWith("test://stream/b");
    expect(state.url).toBe("test://stream/b");
  });

  it("play() with shuffle on pins the chosen track at index 0", async () => {
    const { result } = await setup();
    act(() => result.current.controls.setShuffle(true));
    act(() => result.current.controls.play(t("c"), queue4()));

    expect(result.current.state.current?.id).toBe("c");
    expect(result.current.state.index).toBe(0);
    expect(result.current.state.queue[0]?.id).toBe("c");
    expect([...result.current.state.queue.map((x) => x.id)].sort()).toEqual([
      "a",
      "b",
      "c",
      "d",
    ]);
  });

  it("next() advances and stops at the end of the queue", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));

    act(() => result.current.controls.next());
    expect(result.current.state.current?.id).toBe("b");

    act(() => result.current.controls.next());
    expect(result.current.state.isPlaying).toBe(false);
    expect(result.current.state.current?.id).toBe("b");
  });

  it("next() wraps to the start with repeat=all", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => result.current.controls.setRepeat("all"));

    act(() => result.current.controls.next());
    act(() => result.current.controls.next());
    expect(result.current.state.current?.id).toBe("a");
    expect(result.current.state.isPlaying).toBe(true);
  });

  it("keeps a new pick when the old track ends before it commits", async () => {
    const { result, adapter, emit } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    act(() => result.current.controls.next());
    act(() => {
      result.current.controls.play(t("c"), [t("c"), t("d"), t("e")]);
      emit("ended");
    });
    expect(result.current.state.current?.id).toBe("c");
    expect(result.current.state.index).toBe(0);
    expect(ids(result.current.state.queue)).toEqual(["c", "d", "e"]);
    expect(adapter.load).toHaveBeenLastCalledWith("test://stream/c");

    // A jump, too.
    act(() => {
      result.current.controls.jumpTo(2);
      emit("ended");
    });
    expect(result.current.state.current?.id).toBe("e");
    expect(result.current.state.index).toBe(2);
    expect(adapter.load).toHaveBeenLastCalledWith("test://stream/e");

    // Once it has committed, its own end advances as usual.
    act(() => result.current.controls.prev());
    act(() => emit("ended"));
    expect(result.current.state.current?.id).toBe("e");
  });

  it("repeat=one restarts the same track on ended", async () => {
    const { result, adapter, state, emit } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => result.current.controls.setRepeat("one"));
    state.time = 42;
    state.dur = 180;

    act(() => emit("ended"));
    expect(adapter.seek).toHaveBeenCalledWith(0);
    expect(result.current.state.current?.id).toBe("a");
    expect(result.current.state.isPlaying).toBe(true);
  });

  it("starts every album handoff before React effects, including an unready preload and wrap", async () => {
    const { result, adapter, state, emit } = await setup();
    const album = queue4();
    adapter.activatePrepared = vi.fn(() => false);
    act(() => result.current.controls.play(album[0], album));
    act(() => result.current.controls.setRepeat("all"));
    state.dur = 180;

    for (let i = 1; i <= 12; i++) {
      state.time = 150;
      act(() => emit("timeupdate"));
      state.time = 180;
      state.playing = false;
      vi.mocked(adapter.play).mockClear();
      act(() => {
        emit("ended");
        // Assert inside the callback, before act flushes React's effects.
        // Background iOS playback cannot depend on that later render.
        expect(state.url).toBe(`test://stream/${album[i % album.length].id}`);
        expect(state.playing).toBe(true);
      });
      expect(adapter.play).toHaveBeenCalledTimes(1);
    }
  });

  it("does not issue a second play after a prepared album handoff", async () => {
    const { result, adapter, state, emit } = await setup();
    const album = queue4();
    adapter.activatePrepared = vi.fn((url) => {
      state.url = url;
      state.time = 0;
      state.playing = true;
      return true;
    });
    act(() => result.current.controls.play(album[0], album));
    state.dur = 180;
    state.time = 150;
    act(() => emit("timeupdate"));
    vi.mocked(adapter.play).mockClear();
    state.playing = false;
    act(() => {
      emit("ended");
      expect(state.url).toBe("test://stream/b");
      expect(state.playing).toBe(true);
    });
    expect(adapter.activatePrepared).toHaveBeenCalledWith("test://stream/b");
    expect(adapter.play).not.toHaveBeenCalled();
    expect(adapter.load).toHaveBeenCalledTimes(1);
  });

  it("reports a failed synchronous handoff even after React commits the next track", async () => {
    const { result, adapter, emit } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    const handoff = deferred();
    vi.mocked(adapter.play).mockReturnValueOnce(handoff.promise);
    act(() => emit("ended"));
    expect(result.current.state.current?.id).toBe("b");
    await act(async () => handoff.reject(new Error("native playback failed")));
    expect(result.current.state.isPlaying).toBe(false);
  });

  it.each([false, true])("restarts a single-track repeat-all queue without a ready preload (shuffle: %s)", async (shuffle) => {
    const { result, adapter, state, emit } = await setup();
    const track = t("a");
    act(() => result.current.controls.play(track, [track]));
    act(() => {
      result.current.controls.setRepeat("all");
      result.current.controls.setShuffle(shuffle);
    });
    state.dur = 180;
    act(() => emit("loadedmetadata"));

    for (let loop = 0; loop < 3; loop++) {
      state.time = 180;
      state.playing = false;
      act(() => emit("ended"));
      expect(state.time).toBe(0);
      expect(state.playing).toBe(true);
      expect(result.current.time.duration).toBe(180);
    }
    expect(adapter.load).toHaveBeenCalledTimes(1);
  });

  it("does not pause a new song when the previous play request rejects late", async () => {
    const { result, adapter, state } = await setup();
    const oldPlay = deferred();
    vi.mocked(adapter.play).mockReturnValueOnce(oldPlay.promise);
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => result.current.controls.next());
    await act(async () => oldPlay.reject(new Error("source replaced")));
    expect(result.current.state.isPlaying).toBe(true);
    expect(state.playing).toBe(true);
  });

  it("reflects a failed loop restart as paused", async () => {
    const { result, adapter, emit } = await setup();
    act(() => result.current.controls.play(t("a")));
    act(() => result.current.controls.setRepeat("one"));
    vi.mocked(adapter.play).mockRejectedValueOnce(new Error("playback refused"));
    await act(async () => emit("ended"));
    expect(result.current.state.isPlaying).toBe(false);
  });

  it("the playable gate skips blocked tracks when advancing", async () => {
    const { result } = await setup({
      isTrackPlayable: (id) => id !== "b",
    });
    act(() => result.current.controls.play(t("a"), [t("a"), t("b"), t("c")]));

    act(() => result.current.controls.next());
    expect(result.current.state.current?.id).toBe("c");
  });

  it("stops instead of looping when nothing ahead is playable", async () => {
    const { result } = await setup({
      isTrackPlayable: (id) => id === "a",
    });
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));

    act(() => result.current.controls.next());
    expect(result.current.state.isPlaying).toBe(false);
    expect(result.current.state.current?.id).toBe("a");
  });

  it("prev() restarts the track when more than 3s in, else goes back", async () => {
    const { result, adapter, state } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => result.current.controls.next());
    expect(result.current.state.current?.id).toBe("b");

    state.time = 10;
    act(() => result.current.controls.prev());
    expect(adapter.seek).toHaveBeenCalledWith(0);
    expect(result.current.state.current?.id).toBe("b");

    state.time = 1;
    act(() => result.current.controls.prev());
    expect(result.current.state.current?.id).toBe("a");
  });

  it("play() with shuffle turns the mode on with the new queue shuffled once", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => result.current.controls.play(t("c"), queue4(), { shuffle: true }));

    expect(result.current.state.shuffle).toBe(true);
    expect(result.current.state.current?.id).toBe("c");
    expect(result.current.state.index).toBe(0);
    expect(result.current.state.queue[0]?.id).toBe("c");
    expect(result.current.state.queue.map((x) => x.id).sort()).toEqual(["a", "b", "c", "d"]);

    // The list's own order comes back when shuffle goes off.
    act(() => result.current.controls.setShuffle(false));
    expect(result.current.state.queue.map((x) => x.id)).toEqual(["a", "b", "c", "d"]);
    expect(result.current.state.index).toBe(2);
  });

  it("a refused shuffle play leaves the mode and the playing queue alone", async () => {
    let offline = false;
    const { result } = await setup({ isTrackPlayable: (id) => !offline || id === "a" });
    act(() => result.current.controls.play(t("a"), queue4()));
    const before = result.current.state;
    offline = true;
    act(() => {
      expect(result.current.controls.play(t("b"), queue4(), { shuffle: true })).toBe(false);
    });
    expect(result.current.state).toEqual(before);
    expect(result.current.state.shuffle).toBe(false);
  });

  it("toggling shuffle off restores the original order at the current track", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("b"), queue4()));

    act(() => result.current.controls.toggleShuffle());
    expect(result.current.state.queue[0]?.id).toBe("b");

    act(() => result.current.controls.toggleShuffle());
    expect(result.current.state.queue.map((x) => x.id)).toEqual([
      "a",
      "b",
      "c",
      "d",
    ]);
    expect(result.current.state.index).toBe(1);
  });

  describe("a queue whose list is still loading", () => {
    /** Plays "a" from the first two tracks; `finish` brings the whole list. */
    async function playStart(options?: Partial<UsePlayerCoreOptions>) {
      const fake = await setup(options);
      const list = deferred<TrackListItem[]>();
      return {
        ...fake,
        play: (tracks = [t("a"), t("b")], at = 0, previewTotal?: number) => act(() => {
          fake.result.current.controls.play(tracks[at], tracks, { rest: () => list.promise, previewTotal });
        }),
        finish: (tracks: TrackListItem[]) => act(async () => list.resolve(tracks)),
        fail: () => act(async () => list.reject(new Error("offline"))),
      };
    }

    it("plays at once and adds the rest behind it, once each", async () => {
      const { result, adapter, play, finish } = await playStart();
      play();
      expect(result.current.state).toMatchObject({ isPlaying: true, current: { id: "a" } });
      expect(adapter.play).toHaveBeenCalledOnce();
      act(() => { result.current.controls.playNext([t("x")]); });
      await finish([...queue4(), { ...t("gone"), unavailable: true }]);
      expect(ids(result.current.state.queue)).toEqual(["a", "x", "b", "c", "d"]);
      expect(result.current.state).toMatchObject({ index: 0, current: { id: "a" }, isPlaying: true });
      // Playback wasn't touched.
      expect(adapter.play).toHaveBeenCalledOnce();
      expect(adapter.load).toHaveBeenCalledOnce();
    });

    it("keeps repeated playlist entries beyond the preview without losing intervening tracks", async () => {
      const { result, play, finish } = await playStart();
      play();
      act(() => { result.current.controls.playNext([t("x")]); });
      await finish([t("a"), t("b"), t("c"), t("a"), t("x"), t("d"), t("b")]);
      expect(ids(result.current.state.queue)).toEqual(["a", "x", "b", "c", "a", "d", "b"]);
    });

    it("follows the current track in the new order when the preview changed during the fetch", async () => {
      const { result, play, finish, adapter } = await playStart();
      play();
      await finish([t("new"), t("a"), t("c"), t("b"), t("d")]);
      expect(ids(result.current.state.queue)).toEqual(["a", "c", "b", "d"]);
      expect(adapter.play).toHaveBeenCalledOnce();
    });

    it.each([
      { preview: "aba", full: "nabac", next: "c" },
      { preview: "aba", full: "aabac", next: "c" },
      { preview: "abc", full: "abd", next: "d" },
      { preview: "aba", full: "baca", next: "ca" },
      { preview: "aba", full: "abc", next: "c" },
      { preview: "abc", full: "nd", next: "nd" },
    ])("resumes after the played part of $preview when the list becomes $full", async ({ preview, full, next }) => {
      const { result, play, finish, adapter, emit } = await playStart();
      play([...preview].map(t));
      for (let i = 1; i < preview.length; i++) act(() => result.current.controls.next());
      vi.mocked(adapter.load).mockClear();
      await finish([...full].map(t));
      expect(ids(result.current.state.queue)).toEqual([...preview, ...next]);
      expect(result.current.state.index).toBe(preview.length - 1);
      expect(adapter.load).not.toHaveBeenCalled();
      act(() => emit("ended"));
      expect(adapter.load).toHaveBeenLastCalledWith(`test://stream/${next[0]}`);
    });

    it.each([
      { shift: 9968, pick: false },
      { shift: 9968, pick: true },
      { shift: 100, pick: false },
      { shift: 1, pick: true },
    ])("keeps the rows above a preview moved down by $shift (Play Next: $pick)", async ({ shift, pick }) => {
      const { result, play, finish, adapter } = await playStart();
      const tracks = Array.from({ length: 10_000 }, (_, i) => t(String(i)));
      const preview = tracks.slice(0, 32);
      const rest = tracks.slice(32);
      play(preview, 0, tracks.length);
      if (pick) act(() => { result.current.controls.playNext([t("pick")]); });
      await finish([...rest.slice(0, shift), ...preview, ...rest.slice(shift)]);
      const expected = pick
        ? [preview[0], t("pick"), ...preview.slice(1), ...rest]
        : [preview[0], ...rest.slice(0, shift), ...preview.slice(1), ...rest.slice(shift)];
      expect(result.current.state.queue).toHaveLength(expected.length);
      expect(ids(result.current.state.queue)).toEqual(ids(expected));
      expect(adapter.play).toHaveBeenCalledOnce();
    });

    it("skips a genuine prepend when the visible total increases", async () => {
      const { result, play, finish } = await playStart();
      play([t("a"), t("b")], 0, 3);
      await finish([t("new"), t("a"), t("b"), t("c")]);
      expect(ids(result.current.state.queue)).toEqual(["a", "b", "c"]);
    });

    it("keeps the third copy when a reorder brings it ahead of the current song", async () => {
      const { result, play, finish } = await playStart();
      play([..."abaca"].map(t), 3, 6);
      await finish([..."abaacd"].map(t));
      expect(ids(result.current.state.queue)).toEqual([..."abacad"]);
    });

    it.each([
      { at: 0, moved: 0, to: 9999 },
      { at: 4, moved: 4, to: 9999 },
      { at: 19, moved: 19, to: 0 },
      { at: 19, moved: 4, to: 9999 },
      { at: 0, moved: 0, to: 9000 },
    ])("preserves unheard tracks when moving $moved to $to while playing $at", async ({ at, moved, to }) => {
      const { result, play, finish, adapter } = await playStart();
      const tracks = Array.from({ length: 10_000 }, (_, i) => t(String(i)));
      play(tracks.slice(0, 32), at);
      const full = [...tracks];
      full.splice(moved, 1);
      full.splice(to, 0, tracks[moved]);
      await finish(full);
      expect(ids(result.current.state.queue)).toEqual(ids(tracks));
      expect(result.current.state.index).toBe(at);
      expect(adapter.load).toHaveBeenCalledOnce();
    });

    it.each([
      { preview: "ab", full: "acdb", next: "cd" },
      { preview: "ab", full: "bacdeb", next: "cdeb" },
      { preview: "abc", full: "cabd", next: "d" },
      { preview: "a", full: "bcda", next: "bcd" },
    ])("keeps tracks moved before the current row in $full", async ({ preview, full, next }) => {
      const { result, play, finish } = await playStart();
      play([...preview].map(t), preview.length - 1);
      await finish([...full].map(t));
      expect(ids(result.current.state.queue)).toEqual([...preview, ...next]);
    });

    for (const mode of ["plain", "shuffle", "Play Next"]) {
      it.each(["current", "all"])("matches %s TIDAL downloads in " + mode + " without restarting", async (swapped) => {
        const { result, play, finish, adapter } = await playStart();
        const entry = (position: number, downloaded: boolean) => {
          // The current song occurs both earlier in the preview and again beyond it.
          const origin = [3, 19, 34].includes(position) ? "repeat" : String(position + 100);
          const local = "local:550e8400-e29b-41d4-a716-" + (origin === "repeat" ? "999" : origin).padStart(12, "0");
          return playlistEntryToTrack({
            position, track_id: downloaded ? local : "tidal:" + origin,
            source: downloaded ? "local" : "tidal",
            source_id: downloaded ? undefined : origin,
            tidal_origin: downloaded ? origin : undefined,
            title: "Song " + origin, duration_ms: 180_000, added_at: "2026-10-02T00:00:00Z",
          });
        };
        const preview = Array.from({ length: 32 }, (_, i) => entry(i, false));
        const full = Array.from({ length: 36 }, (_, i) => entry(i, swapped === "all" || i === 19));
        if (mode === "shuffle") act(() => result.current.controls.setShuffle(true));
        play(preview, 19);
        if (mode === "Play Next") act(() => { result.current.controls.playNext([t("pick")]); });
        await finish(full);
        const { queue, current, index } = result.current.state;
        expect(current).toBe(preview[19]);
        expect(adapter.load).toHaveBeenCalledExactlyOnceWith("test://stream/tidal:repeat");
        expect(adapter.play).toHaveBeenCalledOnce();
        expect(index).toBe(mode === "shuffle" ? 0 : 19);
        if (mode === "Play Next") expect(queue[index + 1].id).toBe("pick");
        const keys = queue.map((track) => track.tidal_origin ?? track.source_id ?? track.id);
        const expected = full.map((track) => track.tidal_origin ?? track.source_id);
        if (mode === "Play Next") expected.splice(20, 0, "pick");
        if (mode === "shuffle") expect(keys.sort()).toEqual(expected.sort());
        else expect(keys).toEqual(expected);
        expect(ids(queue)).toContain(full[35].id);
        if (mode === "plain") {
          act(() => result.current.controls.next());
          expect(adapter.load).toHaveBeenLastCalledWith(`test://stream/${full[20].id}`);
        }
      });
    }

    it("starts at the clicked repeat and waits for its successor", async () => {
      const { result, play, finish, emit } = await playStart();
      play([t("a"), t("b"), t("a")], 2);
      expect(result.current.state.index).toBe(2);
      act(() => emit("ended"));
      await finish([t("new"), t("a"), t("b"), t("a"), t("c")]);
      expect(result.current.state).toMatchObject({ index: 3, current: { id: "c" }, isPlaying: true });
    });

    it.each([
      { full: "acdb", rest: "cd" },
      { full: "nabcda", rest: "cda" },
      { full: "acxxdb", rest: "cxd" },
    ])("keeps Play Next ahead of all remaining occurrences in $full", async ({ full, rest }) => {
      const { result, play, finish, emit } = await playStart();
      play();
      act(() => { result.current.controls.playNext([t("x")]); });
      await finish([...full].map(t));
      expect(ids(result.current.state.queue)).toEqual(["a", "x", "b", ...rest]);
      act(() => emit("ended"));
      expect(result.current.state.current?.id).toBe("x");
    });

    it.each(["acdb", "nabcda"])("shuffles in all remaining occurrences in %s", async (full) => {
      const { result, play, finish } = await playStart();
      act(() => result.current.controls.setShuffle(true));
      play();
      await finish([...full].map(t));
      expect(ids(result.current.state.queue).sort()).toEqual([...full].sort());
      expect(result.current.state.queue[0].id).toBe("a");
      act(() => result.current.controls.setShuffle(false));
      expect(ids(result.current.state.queue).sort()).toEqual([...full].sort());
    });

    it("matches the playable list and skips unavailable copies of queued songs", async () => {
      const { result, play, finish } = await playStart();
      play();
      act(() => { result.current.controls.playNext([t("x")]); });
      await finish([{ ...t("a"), unavailable: true }, t("a"), t("b"), { ...t("x"), unavailable: true }, t("x"), t("a")]);
      expect(ids(result.current.state.queue)).toEqual(["a", "x", "b", "a"]);
    });

    it("keeps picks ahead of a large shuffled playlist with the last preview song moved to the end", async () => {
      const { result, play, finish } = await playStart();
      const tracks = Array.from({ length: 10_000 }, (_, i) => t(String(i)));
      act(() => result.current.controls.setShuffle(true));
      play(tracks.slice(0, 32));
      act(() => { result.current.controls.playNext([t("x"), t("y")]); });
      await finish([...tracks.slice(0, 31), ...tracks.slice(32), tracks[31]]);
      expect(ids(result.current.state.queue.slice(0, 3))).toEqual(["0", "x", "y"]);
      expect(result.current.state.queue).toHaveLength(10_002);
      expect(new Set(ids(result.current.state.queue)).size).toBe(10_002);
    });

    it("drops preview rows no longer visible without interrupting the current song", async () => {
      const { result, play, finish } = await playStart();
      play();
      await finish([]);
      expect(ids(result.current.state.queue)).toEqual(["a"]);
      expect(result.current.state.isPlaying).toBe(true);
    });

    it("mixes it into what's still to play when shuffled, behind Play Next", async () => {
      const { result, play, finish } = await playStart();
      act(() => result.current.controls.setShuffle(true));
      play();
      act(() => { result.current.controls.playNext([t("x")]); });
      // Draws that move "b" from the front of what's left, where it would
      // stay if the rest were only added behind it.
      const random = vi.spyOn(Math, "random").mockReturnValue(0);
      await finish(queue4());
      random.mockRestore();
      const queue = ids(result.current.state.queue);
      expect(queue.slice(0, 2)).toEqual(["a", "x"]);
      expect(queue[2]).not.toBe("b");
      expect([...queue].sort()).toEqual(["a", "b", "c", "d", "x"]);
      act(() => result.current.controls.setShuffle(false));
      expect(ids(result.current.state.queue)).toEqual(["a", "x", "b", "c", "d"]);
    });

    it("leaves a queue started since alone, and stays as it is when the list can't be had", async () => {
      const first = await playStart();
      first.play();
      act(() => { first.result.current.controls.play(t("z"), [t("z")]); });
      await first.finish(queue4());
      expect(ids(first.result.current.state.queue)).toEqual(["z"]);

      const second = await playStart();
      second.play();
      await second.fail();
      expect(ids(second.result.current.state.queue)).toEqual(["a", "b"]);
      expect(second.result.current.state.isPlaying).toBe(true);
    });

    it("doesn't undo a pause or a skip made while the list was loading", async () => {
      const { result, adapter, play, finish } = await playStart();
      play();
      act(() => result.current.controls.next());
      act(() => result.current.controls.pause());
      vi.mocked(adapter.play).mockClear();
      vi.mocked(adapter.load).mockClear();
      await finish(queue4());
      expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d"]);
      expect(result.current.state).toMatchObject({ index: 1, current: { id: "b" }, isPlaying: false });
      expect(adapter.play).not.toHaveBeenCalled();
      expect(adapter.load).not.toHaveBeenCalled();
    });

    it("leaves out what the list has above where it started, which would play out of turn", async () => {
      const { result, play, finish } = await playStart();
      play();
      await finish([t("new"), ...queue4()]);
      expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d"]);
    });

    /** Plays the last loaded track to its end, or skips it. */
    function runOut({ result, play, emit }: Awaited<ReturnType<typeof playStart>>, how = "ended") {
      play();
      act(() => result.current.controls.next());
      if (how === "ended") act(() => emit("ended"));
      else act(() => result.current.controls.next());
      expect(result.current.state).toMatchObject({ current: { id: "b" }, isPlaying: false });
    }

    it.each(["ended", "next"])("goes on when it arrives after the loaded tracks ran out (%s)", async (how) => {
      const player = await playStart();
      runOut(player, how);
      await player.finish(queue4());
      expect(player.result.current.state).toMatchObject({ index: 2, current: { id: "c" }, isPlaying: true });
      expect(player.adapter.load).toHaveBeenLastCalledWith("test://stream/c");
      // Once: the end of the list is the end.
      act(() => player.result.current.controls.next());
      act(() => player.emit("ended"));
      expect(player.result.current.state).toMatchObject({ current: { id: "d" }, isPlaying: false });
    });

    it.each<[string, (controls: PlayerControls) => void]>([
      ["pause", (controls) => controls.pause()],
      ["seek", (controls) => controls.seek(3)],
      ["prev", (controls) => controls.prev()],
      ["resume", (controls) => controls.resume()],
      ["jumpTo", (controls) => controls.jumpTo(0)],
      ["play", (controls) => controls.play(t("b"), [t("b")])],
      ["setFollowingRoom", (controls) => controls.setFollowingRoom?.(true)],
    ])("stays where %s left it once the loaded tracks ran out", async (_name, command) => {
      const player = await playStart();
      runOut(player);
      act(() => command(player.result.current.controls));
      const { current, isPlaying } = player.result.current.state;
      vi.mocked(player.adapter.load).mockClear();
      await player.finish(queue4());
      expect(player.result.current.state).toMatchObject({ current, isPlaying });
      expect(player.adapter.load).not.toHaveBeenCalled();
    });

    it("starts over with repeat only when there's no more of the list", async () => {
      const player = await playStart();
      act(() => player.result.current.controls.setRepeat("all"));
      runOut(player);
      await player.fail();
      expect(player.result.current.state).toMatchObject({ current: { id: "a" }, isPlaying: true });
    });

    it("neither fades into the start nor cuts the last loaded track short", async () => {
      const { result, adapter, state, emit, play, finish } = await playStart({ crossfadeSeconds: 10 });
      adapter.crossfadeToPrepared = vi.fn(() => true);
      act(() => result.current.controls.setRepeat("all"));
      play();
      act(() => result.current.controls.next());
      state.dur = 100;
      state.time = 95;
      act(() => emit("timeupdate"));
      act(() => emit("timeupdate"));
      expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();
      await finish(queue4());
      expect(result.current.state).toMatchObject({ current: { id: "b" }, isPlaying: true });
    });

    it("stays quiet when it's unmounted before the list arrives", async () => {
      const player = await playStart();
      act(() => player.result.current.controls.setRepeat("all"));
      runOut(player);
      player.unmount();
      vi.mocked(player.adapter.load).mockClear();
      vi.mocked(player.adapter.play).mockClear();
      await player.fail();
      expect(player.adapter.load).not.toHaveBeenCalled();
      expect(player.adapter.play).not.toHaveBeenCalled();
    });

    it("prepares the first added track when the last loaded one was playing", async () => {
      const { result, adapter, state, emit, play, finish } = await playStart();
      play();
      act(() => result.current.controls.next());
      await finish(queue4());
      state.dur = 100;
      state.time = 90;
      act(() => emit("timeupdate"));
      expect(adapter.prepareNext).toHaveBeenLastCalledWith("test://stream/c");
    });

    describe("Play Next from the library while a playlist download finishes", () => {
      const uuid = "550e8400-e29b-41d4-a716-000000000077";
      const local = t("local:" + uuid);
      const remote = t("tidal:77");
      const downloaded = playlistEntryToTrack({
        position: 500, track_id: local.id, source: "local", tidal_origin: "77",
        added_at: "2026-10-12T00:00:00Z", title: local.title, duration_ms: local.duration_ms,
      });

      for (const shuffle of [false, true]) {
        it.each([local.id, uuid])(`queues a pick of %s just once (shuffle: ${shuffle})`, async (id) => {
          const { result, play, finish, emit } = await playStart();
          if (shuffle) act(() => result.current.controls.setShuffle(true));
          const rows = Array.from({ length: 500 }, (_, i) => t(String(i)));
          play(rows.slice(0, 32));
          const pick = t(id);
          act(() => { result.current.controls.playNext([pick]); });
          await finish([...rows, downloaded]);
          const queue = result.current.state.queue;
          expect(queue[1]).toBe(pick);
          expect(queue).toHaveLength(501);
          expect(queue).not.toContain(downloaded);
          act(() => emit("ended"));
          expect(result.current.state.current).toBe(pick);
        });
      }

      it.each([
        { name: "local first", rows: [local, downloaded] },
        { name: "download first", rows: [downloaded, local] },
        { name: "remote first", rows: [remote, downloaded] },
        { name: "remote last", rows: [downloaded, remote] },
      ])("counts a preview entry and a pick once each with $name", async ({ rows }) => {
        const { result, play, finish } = await playStart();
        play([t("a"), remote]);
        act(() => { result.current.controls.playNext([local]); });
        await finish([t("a"), ...rows, t("b"), downloaded]);
        expect(ids(result.current.state.queue)).toEqual(["a", local.id, remote.id, "b", local.id]);
      });

      it.each([0, 2])("lets one download account for only one local copy at position %i", async (at) => {
        const { result, play, finish } = await playStart();
        play([t("a"), local, local]);
        act(() => { result.current.controls.playNext([remote]); });
        const rows = [remote, remote];
        rows.splice(at, 0, downloaded);
        await finish([t("a"), ...rows]);
        expect(ids(result.current.state.queue)).toEqual(["a", remote.id, local.id, local.id, remote.id]);
      });
    });
  });

  it("jumpTo() ignores taps on gated tracks", async () => {
    const { result } = await setup({
      isTrackPlayable: (id) => id !== "b",
    });
    act(() => result.current.controls.play(t("a"), [t("a"), t("b"), t("c")]));

    act(() => result.current.controls.jumpTo(1));
    expect(result.current.state.current?.id).toBe("a");

    act(() => result.current.controls.jumpTo(2));
    expect(result.current.state.current?.id).toBe("c");
  });

  it("prev() at the first track restarts it instead of no-oping", async () => {
    const { result, adapter, state } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    state.time = 1;

    act(() => result.current.controls.prev());
    expect(adapter.seek).toHaveBeenCalledWith(0);
    expect(result.current.state.current?.id).toBe("a");
    expect(result.current.state.index).toBe(0);
  });

  it("does not preload the current track as \"next\" at the queue end", async () => {
    const { result, adapter, state, emit } = await setup();
    act(() => result.current.controls.play(t("b"), [t("a"), t("b")]));
    state.dur = 100;
    state.time = 80;

    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).not.toHaveBeenCalled();
  });

  it("mirrors an adapter pause event into isPlaying (system pause)", async () => {
    const { result, emit } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    expect(result.current.state.isPlaying).toBe(true);

    // e.g. iOS pauses the player itself when headphones disconnect or an
    // interruption begins; the only signal is the adapter's pause event.
    act(() => emit("pause"));
    expect(result.current.state.isPlaying).toBe(false);
  });

  it("mirrors an adapter play event into isPlaying (system resume)", async () => {
    const { result, emit } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    act(() => result.current.controls.pause());
    expect(result.current.state.isPlaying).toBe(false);

    // e.g. lock-screen play command handled natively, or an interruption
    // ending with auto-resume.
    act(() => emit("play"));
    await act(async () => {});
    expect(result.current.state.isPlaying).toBe(true);
  });

  it("reports a play exactly once past the 30s threshold", async () => {
    const { result, state, emit } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a")]));
    state.dur = 100;
    state.time = 31;

    act(() => emit("timeupdate"));
    expect(api.recordPlay).toHaveBeenCalledTimes(1);
    expect(api.recordPlay).toHaveBeenCalledWith("a", 0.31);

    act(() => emit("timeupdate"));
    expect(api.recordPlay).toHaveBeenCalledTimes(1);
  });

  it("keeps a reported listen when the same track is selected without restarting", async () => {
    const { result, state, emit } = await setup();
    const tracks = queue4();
    act(() => result.current.controls.play(tracks[0], tracks));
    state.dur = 100;
    state.time = 40;
    act(() => emit("timeupdate"));
    act(() => result.current.controls.play(tracks[0], tracks));
    act(() => emit("timeupdate"));
    act(() => result.current.controls.jumpTo(0));
    act(() => emit("timeupdate"));
    expect(state.time).toBe(40);
    act(() => result.current.controls.seek(0));
    act(() => emit("timeupdate"));
    state.time = 35;
    act(() => emit("timeupdate"));
    expect(api.recordPlay).toHaveBeenCalledExactlyOnceWith("a", 0.4);
  });

  it.each<["web" | "native", string, (controls: PlayerControls) => void]>([
    ["web", "row", (controls) => controls.play(t("a"))],
    ["web", "queue", (controls) => controls.jumpTo(1)],
    ["web", "another copy in the queue", (controls) => controls.jumpTo(0)],
    ["web", "Play", (controls) => controls.toggle()],
    ["native", "seek and row", (controls) => { controls.seek(0); controls.play(t("a")); }],
    ["native", "seek and Play", (controls) => { controls.seek(0); controls.toggle(); }],
    ["native", "Previous and row", (controls) => { controls.prev(); controls.play(t("a")); }],
  ])("counts a new listen and scrobble on %s replay via %s", async (platform, _how, restart) => {
    const now = vi.spyOn(performance, "now").mockReturnValue(0);
    const date = vi.spyOn(Date, "now").mockReturnValue(1_000_000);
    const { result, state, emit, adapter } = await setup();
    const track = t("a");
    const queue = platform === "web" ? [t("a"), track] : [track];
    act(() => result.current.controls.play(track, queue));
    state.dur = state.time = 180;
    now.mockReturnValue(180_000);
    act(() => { emit("timeupdate"); emit("ended"); });
    expect(api.recordPlay).toHaveBeenCalledOnce();
    expect(api.scrobbleTrack).toHaveBeenCalledExactlyOnceWith("a", 1000, 180);

    // HTML audio rewinds on play after ending. Native playback needs a seek.
    if (platform === "web") {
      vi.mocked(adapter.play).mockImplementationOnce(async () => { state.time = 0; });
    }
    date.mockReturnValue(1_200_000);
    now.mockReturnValue(200_000);
    act(() => restart(result.current.controls));
    expect(adapter.load).toHaveBeenCalledOnce();
    expect(state.time).toBe(0);
    act(() => { emit("play"); emit("timeupdate"); });
    state.time = 30;
    now.mockReturnValue(230_000);
    act(() => emit("timeupdate"));
    expect(api.recordPlay).toHaveBeenCalledTimes(2);
    expect(api.scrobbleTrack).toHaveBeenCalledOnce();
    state.time = 90;
    now.mockReturnValue(290_000);
    act(() => emit("timeupdate"));
    expect(api.recordPlay).toHaveBeenCalledTimes(2);
    expect(api.scrobbleTrack).toHaveBeenCalledTimes(2);
    expect(api.scrobbleTrack).toHaveBeenLastCalledWith("a", 1200, 90);
  });

  it("keeps the previous report on late updates and a native replay that stays at the end", async () => {
    const now = vi.spyOn(performance, "now").mockReturnValue(0);
    const { result, state, emit } = await setup();
    act(() => result.current.controls.play(t("a")));
    state.dur = state.time = 180;
    now.mockReturnValue(180_000);
    act(() => { emit("timeupdate"); emit("ended"); });
    act(() => emit("timeupdate"));
    act(() => result.current.controls.play(t("a")));
    act(() => emit("timeupdate"));
    now.mockReturnValue(300_000);
    act(() => emit("timeupdate"));
    expect(api.recordPlay).toHaveBeenCalledOnce();
    expect(api.scrobbleTrack).toHaveBeenCalledOnce();
  });

  it("writes a volume change still inside the debounce when the player unmounts", async () => {
    const storage = createMemoryStorage();
    const { result, unmount } = await setup({ storage });
    act(() => result.current.controls.setVolume(0.3));
    unmount();
    await act(async () => {});
    expect(await storage.getItem("mlib-volume")).toBe("0.3");
  });

  it("writes a pending volume change when the page is hidden for closing", async () => {
    const storage = createMemoryStorage();
    const { result } = await setup({ storage });
    act(() => result.current.controls.setVolume(0.7));
    act(() => { window.dispatchEvent(new Event("pagehide")); });
    expect(await storage.getItem("mlib-volume")).toBe("0.7");
  });
});


describe("usePlayerCore smooth mix", () => {
  // Playing `a` of queue4() 150s into 180s, with `b` prepared.
  async function nearTheEnd(options: Partial<UsePlayerCoreOptions> = {}, queue = queue4()) {
    const fake = await setup({ crossfadeSeconds: 6, ...options });
    fake.adapter.activatePrepared = vi.fn(() => true);
    fake.adapter.crossfadeToPrepared = vi.fn(() => true);
    act(() => fake.result.current.controls.play(queue[0], queue));
    fake.state.dur = 180;
    fake.state.time = 150;
    act(() => fake.emit("timeupdate"));
    expect(fake.adapter.prepareNext).toHaveBeenCalledWith(`test://stream/${queue[1].id}`);
    vi.mocked(fake.adapter.play).mockClear();
    return fake;
  }

  it("crossfades into the prepared track over what's left of this one", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    state.time = 173;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();

    state.time = 175;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).toHaveBeenCalledWith("test://stream/b", 5);
    expect(result.current.state.current?.id).toBe("b");
    expect(result.current.state.index).toBe(1);
    expect(result.current.state.isPlaying).toBe(true);
    // The adapter started it; nothing loads or plays it again.
    expect(adapter.activatePrepared).not.toHaveBeenCalled();
    expect(adapter.load).toHaveBeenCalledTimes(1);
    expect(adapter.play).not.toHaveBeenCalled();
  });

  it("plays on while the prepared track isn't ready, and tries again", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    vi.mocked(adapter.crossfadeToPrepared!).mockReturnValueOnce(false);
    state.time = 175;
    act(() => emit("timeupdate"));
    expect(result.current.state.current?.id).toBe("a");
    expect(result.current.state.isPlaying).toBe(true);
    expect(adapter.load).toHaveBeenCalledTimes(1);

    state.time = 176;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).toHaveBeenLastCalledWith("test://stream/b", 4);
    expect(result.current.state.current?.id).toBe("b");
  });

  it("fades into a short song over half its length, without cutting this one", async () => {
    const queue = queue4();
    queue[1] = { ...queue[1], duration_ms: 4_000 };
    const { adapter, state, emit } = await nearTheEnd({}, queue);
    state.time = 175;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();

    state.time = 178;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).toHaveBeenCalledWith("test://stream/b", 2);
  });

  it("goes on from the crossfaded track as usual", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    state.time = 175;
    act(() => emit("timeupdate"));
    expect(result.current.state.current?.id).toBe("b");

    // Skipping mid-fade loads the track after it; nothing was prepared yet.
    act(() => result.current.controls.next());
    expect(adapter.load).toHaveBeenLastCalledWith("test://stream/c");
    expect(result.current.state.current?.id).toBe("c");

    // And c's own end hands off to d once, as any track's does.
    state.dur = 180;
    state.time = 150;
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenLastCalledWith("test://stream/d");
    act(() => emit("ended"));
    expect(adapter.activatePrepared).toHaveBeenCalledOnce();
    expect(adapter.activatePrepared).toHaveBeenCalledWith("test://stream/d");
    expect(result.current.state.current?.id).toBe("d");
    expect(adapter.crossfadeToPrepared).toHaveBeenCalledOnce();
  });

  it("doesn't fade when a pause arrives with the same native status", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    act(() => {
      emit("pause");
      state.time = 177;
      emit("timeupdate");
    });
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();
    expect(result.current.state.current?.id).toBe("a");
    expect(result.current.state.isPlaying).toBe(false);
  });

  it("doesn't fade out of a song that failed in the same batch", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    act(() => {
      emit("error");
      state.time = 177;
      emit("timeupdate");
    });
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();
    expect(result.current.state.current?.id).toBe("a");
    expect(result.current.state.playbackError?.trackId).toBe("a");
  });

  it("prepares again after a pick that changes nothing", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    vi.mocked(adapter.prepareNext!).mockClear();
    // Tapping the playing track in a queue (CarPlay, say) drops what was
    // prepared; the pick still commits, so the next update prepares again.
    act(() => result.current.controls.jumpTo(0));
    state.time = 160;
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenCalledWith("test://stream/b");
    state.time = 177;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).toHaveBeenCalledWith("test://stream/b", 3);
  });

  it("still fades after a pause and a resume in one batch", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    // A brief interruption: both statuses arrive before React renders, and
    // the two state changes cancel out.
    act(() => {
      emit("pause");
      emit("play");
    });
    expect(result.current.state.isPlaying).toBe(true);
    state.time = 177;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).toHaveBeenCalledWith("test://stream/b", 3);
  });

  it("doesn't fade into the old queue when a new one starts before it commits", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    vi.mocked(adapter.prepareNext!).mockClear();
    // A remote command or CarPlay plays outside a React event; a timeupdate
    // can land before the new queue commits.
    act(() => {
      result.current.controls.play(t("x"), [t("x"), t("y")]);
      state.time = 177;
      emit("timeupdate");
    });
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();
    expect(adapter.prepareNext).not.toHaveBeenCalled();
    expect(result.current.state.current?.id).toBe("x");
    expect(result.current.state.queue.map((track) => track.id)).toEqual(["x", "y"]);
    expect(adapter.load).toHaveBeenLastCalledWith("test://stream/x");

    // Once it has, the new queue's next track is prepared as usual.
    state.dur = 180;
    state.time = 150;
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenCalledWith("test://stream/y");
  });

  it("doesn't fade into the old order when shuffle changes before it commits", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    // CarPlay's shuffle button runs outside a React event too.
    act(() => {
      result.current.controls.setShuffle(true);
      state.time = 177;
      emit("timeupdate");
    });
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();
    expect(result.current.state.current?.id).toBe("a");
    expect(result.current.state.index).toBe(0);
  });

  it("leaves the last second to the ordinary handoff", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    state.time = 179.5;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();

    act(() => emit("ended"));
    expect(adapter.activatePrepared).toHaveBeenCalledWith("test://stream/b");
    expect(result.current.state.current?.id).toBe("b");
  });

  it("runs an album playing in order straight through", async () => {
    const album = queue4().map((track, i) => ({ ...track, album_id: "x", track_no: i + 1 }));
    const { adapter, state, emit } = await nearTheEnd({}, album);
    state.time = 175;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();
  });

  it("is off without a length, and while paused", async () => {
    const off = await nearTheEnd({ crossfadeSeconds: 0 });
    off.state.time = 175;
    act(() => off.emit("timeupdate"));
    expect(off.adapter.crossfadeToPrepared).not.toHaveBeenCalled();

    const paused = await nearTheEnd();
    act(() => paused.result.current.controls.pause());
    paused.state.time = 175;
    act(() => paused.emit("timeupdate"));
    expect(paused.adapter.crossfadeToPrepared).not.toHaveBeenCalled();
  });

  it("never fades into a fresh shuffle at the end of the queue", async () => {
    const { result, adapter, state, emit } = await nearTheEnd();
    act(() => result.current.controls.setShuffle(true));
    act(() => result.current.controls.setRepeat("all"));
    act(() => result.current.controls.jumpTo(3));
    for (const time of [150, 175]) {
      state.time = time;
      act(() => emit("timeupdate"));
    }
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();
    expect(result.current.state.index).toBe(3);
    expect(result.current.state.isPlaying).toBe(true);
  });
});

describe("usePlayerCore with unavailable tracks", () => {
  // Dropped from TIDAL with no library copy: no gate needed to skip them.
  const gone = (id: string): TrackListItem => ({ ...t(id), unavailable: true });

  it("refuses to start an unavailable track without touching the queue", async () => {
    const { result, adapter } = await setup();
    act(() => {
      expect(result.current.controls.play(gone("a"), [gone("a"), t("b")])).toBe(false);
    });
    expect(result.current.state.current).toBeNull();
    expect(result.current.state.queue).toEqual([]);
    expect(adapter.load).not.toHaveBeenCalled();
  });

  it("skips them on next, prev and auto-advance, and ignores jumps to them", async () => {
    const { result, emit, state } = await setup();
    const queue = [t("a"), gone("b"), t("c"), gone("d")];
    act(() => result.current.controls.play(t("a"), queue));

    act(() => result.current.controls.next());
    expect(result.current.state.current?.id).toBe("c");

    state.time = 0;
    act(() => result.current.controls.prev());
    expect(result.current.state.current?.id).toBe("a");

    act(() => result.current.controls.jumpTo(1));
    expect(result.current.state.current?.id).toBe("a");

    act(() => result.current.controls.jumpTo(2));
    // Only an unavailable track is left ahead: stop rather than land on it.
    act(() => emit("ended"));
    expect(result.current.state.current?.id).toBe("c");
    expect(result.current.state.isPlaying).toBe(false);
  });

  it("wraps past them with repeat=all, shuffled or not", async () => {
    const { result, state, adapter } = await setup();
    act(() => result.current.controls.play(t("b"), [gone("a"), t("b")]));
    act(() => result.current.controls.setRepeat("all"));
    const expectRestart = () => {
      state.time = 42;
      vi.mocked(adapter.play).mockClear();
      act(() => result.current.controls.next());
      expect(state.time).toBe(0);
      expect(adapter.play).toHaveBeenCalledOnce();
      expect(result.current.state).toMatchObject({ current: { id: "b" }, isPlaying: true });
    };
    expectRestart();
    // Put the unavailable track both after and before the playable one.
    vi.spyOn(Math, "random").mockReturnValueOnce(0).mockReturnValue(0.99);
    act(() => result.current.controls.setShuffle(true));
    for (let i = 0; i < 5; i++) expectRestart();
  });

  it("does not preload an unavailable next track", async () => {
    const { result, adapter, state, emit } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), gone("b"), t("c")]));
    state.dur = 100;
    state.time = 80;
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenCalledExactlyOnceWith("test://stream/c");
  });
});

describe("usePlayerCore playback errors", () => {
  const tidal = (id: string): TrackListItem => ({ ...t(`tidal:${id}`), source: "tidal" });
  const refusal = "TIDAL refused to stream this track: Not available in your region";
  // The probe resolves over several promise hops; a macrotask drains them.
  const settle = () => act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });

  it("stops on the failed track and shows the server's reason for a TIDAL stream", async () => {
    const fetchMock = vi.fn(async () => new Response(refusal, { status: 502 }));
    vi.stubGlobal("fetch", fetchMock);
    const { result, emit } = await setup();
    act(() => result.current.controls.play(tidal("1"), [tidal("1"), t("b")]));

    act(() => emit("error"));
    expect(result.current.state.isPlaying).toBe(false);
    await settle();
    expect(result.current.state.playbackError).toEqual({
      trackId: "tidal:1",
      message: refusal,
      details: {
        at: expect.any(Number),
        source: "test://stream/tidal:1",
        player: null,
        server: `HTTP 502 · ${refusal}`,
      },
    });
    expect(result.current.state.current?.id).toBe("tidal:1");
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith("test://stream/tidal:1", expect.anything());
  });

  it.each([
    ["a library track's refusal", t("a"), () => new Response(refusal, { status: 502 }), `HTTP 502 · ${refusal}`],
    ["a library file gone from disk", t("a"), () => new Response("file missing on disk", { status: 410 }), "HTTP 410 · file missing on disk"],
    ["a reverse proxy's HTML page", tidal("1"), () => new Response("<html><body>502 Bad Gateway</body></html>", { status: 502 }), "HTTP 502 · an HTML error page, likely from a proxy in front of Lumen's server"],
    ["Cloudflare's error page", tidal("1"), () => new Response("<html><head><title>example.net | 502: Bad gateway</title></head><body>cloudflare</body></html>", { status: 502 }), `HTTP 502 · a proxy's error page ("example.net | 502: Bad gateway") from Cloudflare, not Lumen's server`],
    ["a stream that answers now", tidal("1"), () => new Response("#EXTM3U\n", { status: 200, headers: { "Content-Type": "application/vnd.apple.mpegurl" } }), "HTTP 200 · application/vnd.apple.mpegurl"],
    ["an error that isn't TIDAL's", tidal("1"), () => new Response("internal error", { status: 500 }), "HTTP 500 · internal error"],
    ["an unreachable server", tidal("1"), () => Promise.reject(new TypeError("Failed to fetch")), "No answer: TypeError: Failed to fetch"],
  ])("shows a generic message for %s, and the answer in the details", async (_case, track, respond, server) => {
    const fetchMock = vi.fn(async () => respond());
    vi.stubGlobal("fetch", fetchMock);
    const { result, emit } = await setup();
    act(() => result.current.controls.play(track));

    act(() => emit("error"));
    await settle();
    expect(result.current.state.playbackError).toMatchObject({
      trackId: track.id,
      message: "Couldn't play this track.",
      details: { server },
    });
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("asks for a library file's first byte, and a TIDAL stream as the player does", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response("x", { status: 206 }));
    vi.stubGlobal("fetch", fetchMock);
    const { result, emit } = await setup();
    const range = (call: number) =>
      (fetchMock.mock.calls[call][1]?.headers as Record<string, string> | undefined)?.Range;

    act(() => result.current.controls.play(t("a"), [t("a"), tidal("1")]));
    act(() => emit("error"));
    await settle();
    expect(range(0)).toBe("bytes=0-0");

    act(() => result.current.controls.next());
    act(() => emit("error"));
    await settle();
    expect(fetchMock).toHaveBeenCalledTimes(2);
    expect(range(1)).toBeUndefined();
  });

  it.each([
    ["an error", () => new Response("upstream http://10.0.0.5:8080/x unreachable", { status: 502 }), "HTTP 502 · upstream <address> unreachable"],
    ["a success", () => new Response("x", { status: 200, headers: { "Content-Type": `audio/flac; see=https://proxy.example/why ${"x".repeat(400)}` } }), "HTTP 200 · audio/flac; see=<address> x"],
  ])("keeps no address from the server's answer to %s, and caps it", async (_case, respond, start) => {
    vi.stubGlobal("fetch", vi.fn(async () => respond()));
    const { result, emit } = await setup();
    act(() => result.current.controls.play(t("a")));

    act(() => emit("error"));
    await settle();
    const server = result.current.state.playbackError?.details.server ?? "";
    expect(server.startsWith(start)).toBe(true);
    expect(server.length).toBeLessThanOrEqual(300);
  });

  it("does not ask the server about a downloaded TIDAL track", async () => {
    const fetchMock = vi.fn(async () => new Response(refusal, { status: 502 }));
    vi.stubGlobal("fetch", fetchMock);
    const { result, emit } = await setup({ resolveTrackUri: () => "file:///offline.flac" });
    act(() => result.current.controls.play(tidal("1")));

    act(() => emit("error"));
    await settle();
    expect(result.current.state.playbackError).toMatchObject({
      message: "Couldn't play this track.",
      details: { source: "Downloaded copy · offline.flac", server: null },
    });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("describes the source that was loaded, even if the track resolves elsewhere now", async () => {
    const fetchMock = vi.fn(async () => new Response(refusal, { status: 502 }));
    vi.stubGlobal("fetch", fetchMock);
    let downloaded = true;
    const { result, emit } = await setup({
      resolveTrackUri: () => (downloaded ? "file:///offline.flac" : undefined),
    });
    act(() => result.current.controls.play(t("a")));

    // The download is removed while its file plays; then the file fails.
    downloaded = false;
    act(() => emit("error"));
    await settle();
    expect(result.current.state.playbackError?.details).toMatchObject({
      source: "Downloaded copy · offline.flac",
      server: null,
    });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("stops asking the server once the failure is gone", async () => {
    const fetchMock = vi.fn((_url: string, _init?: RequestInit) => new Promise<Response>(() => {}));
    vi.stubGlobal("fetch", fetchMock);
    const { result, emit } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => emit("error"));
    const signal = fetchMock.mock.calls[0][1]?.signal;
    expect(signal?.aborted).toBe(false);

    act(() => result.current.controls.next());
    expect(signal?.aborted).toBe(true);
    expect(result.current.state.playbackError).toBeNull();
  });

  it("keeps no address from TIDAL's reason either", async () => {
    vi.stubGlobal("fetch", vi.fn(async () =>
      new Response("TIDAL refused to stream this track: see https://cdn.example/x?sig=abc", { status: 502 }),
    ));
    const { result, emit } = await setup();
    act(() => result.current.controls.play(tidal("1")));

    act(() => emit("error"));
    await settle();
    const message = result.current.state.playbackError?.message ?? "";
    expect(message).toBe("TIDAL refused to stream this track: see <address>");
  });

  it("describes the failed track's own source while the next one is loading", async () => {
    const { result, emit } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));

    // The next track's source is loaded before its change commits; a failure
    // reported then is still the playing track's.
    act(() => {
      result.current.controls.next();
      emit("error");
    });
    expect(result.current.state.playbackError).toMatchObject({
      trackId: "a",
      details: { source: "test://stream/a" },
    });
  });

  it("keeps what the audio player said about the failure", async () => {
    const { adapter, result, emit } = await setup();
    adapter.errorDetail = () => "MEDIA_ERR_DECODE: PIPELINE_ERROR_DECODE";
    act(() => result.current.controls.play(t("a")));

    act(() => emit("error"));
    expect(result.current.state.playbackError?.details.player).toBe(
      "MEDIA_ERR_DECODE: PIPELINE_ERROR_DECODE",
    );
  });

  it("keeps no address from what the audio player said, and caps it", async () => {
    const { adapter, result, emit } = await setup();
    let said = 'hls.js keyLoadError: Invalid key URI: "https://cdn.example/key?token=secret"';
    adapter.errorDetail = () => said;
    act(() => result.current.controls.play(t("a")));

    act(() => emit("error"));
    expect(result.current.state.playbackError?.details.player).toBe(
      'hls.js keyLoadError: Invalid key URI: "<address>"',
    );

    said = `MEDIA_ERR_DECODE:\n${"x".repeat(400)}`;
    act(() => result.current.controls.toggle());
    act(() => emit("error"));
    const player = result.current.state.playbackError?.details.player ?? "";
    expect(player).toHaveLength(300);
    expect(player.startsWith("MEDIA_ERR_DECODE: xxx")).toBe(true);
    expect(player.endsWith("…")).toBe(true);
  });

  it("shows a server address without its origin", async () => {
    const { result, emit } = await setup({
      resolveTrackUri: (id) => `https://music.example/api/tracks/${id}/stream`,
    });
    act(() => result.current.controls.play(t("a")));

    act(() => emit("error"));
    expect(result.current.state.playbackError?.details.source).toBe("/api/tracks/a/stream");
  });

  it("ignores a probe that answers after another track started", async () => {
    const probe = deferred<Response>();
    vi.stubGlobal("fetch", vi.fn(() => probe.promise));
    const { result, emit } = await setup();
    act(() => result.current.controls.play(tidal("1"), [tidal("1"), t("b")]));
    act(() => emit("error"));

    expect(fetch).toHaveBeenCalledOnce();
    act(() => result.current.controls.next());
    probe.resolve(new Response(refusal, { status: 502 }));
    await settle();
    expect(result.current.state.current?.id).toBe("b");
    expect(result.current.state.playbackError).toBeNull();
  });

  it("clears the error when another track starts", async () => {
    const { result, emit } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => emit("error"));
    expect(result.current.state.playbackError?.trackId).toBe("a");

    act(() => result.current.controls.next());
    expect(result.current.state.playbackError).toBeNull();
    expect(result.current.state.isPlaying).toBe(true);
  });

  it("reloads a failed track silently before resume", async () => {
    const { result, adapter, emit } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    act(() => emit("error"));
    vi.mocked(adapter.load).mockClear();
    vi.mocked(adapter.play).mockClear();
    act(() => result.current.controls.play(t("a"), undefined, { paused: true }));
    expect(adapter.load).toHaveBeenCalledExactlyOnceWith("test://stream/a");
    expect(adapter.play).not.toHaveBeenCalled();
    act(() => result.current.controls.resume());
    expect(adapter.load).toHaveBeenCalledExactlyOnceWith("test://stream/a");
    expect(adapter.play).toHaveBeenCalledTimes(1);
    expect(result.current.state.playbackError).toBeNull();
  });

  it("does not prepare a local successor while following a room", async () => {
    const { result, adapter, emit, state } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    state.dur = 180;
    state.time = 150;
    act(() => {
      result.current.controls.setFollowingRoom?.(true);
      emit("timeupdate");
    });
    expect(adapter.prepareNext).not.toHaveBeenCalled();
    act(() => {
      result.current.controls.setFollowingRoom?.(false);
      emit("timeupdate");
    });
    expect(adapter.prepareNext).toHaveBeenCalledExactlyOnceWith("test://stream/b");
  });

  it.each(["one", "all"] as const)("suspends repeat %s and auto-advance only while following a room", async (repeat) => {
    const { result, adapter, emit } = await setup();
    act(() => {
      result.current.controls.play(t("a"), queue4());
      result.current.controls.setRepeat(repeat);
      result.current.controls.setFollowingRoom?.(true);
    });
    vi.mocked(adapter.play).mockClear();
    act(() => emit("ended"));
    expect(adapter.play).not.toHaveBeenCalled();
    expect(result.current.state.current?.id).toBe("a");
    expect(result.current.state.isPlaying).toBe(false);
    expect(result.current.state.repeat).toBe(repeat);
    act(() => result.current.controls.setFollowingRoom?.(false));
    act(() => result.current.controls.resume());
    act(() => emit("ended"));
    expect(result.current.state.current?.id).toBe(repeat === "all" ? "b" : "a");
  });

  it.each(["toggle", "resume", "play"] as const)("reloads the failed track on %s", async (control) => {
    const { result, adapter, emit } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => emit("error"));
    vi.mocked(adapter.load).mockClear();
    vi.mocked(adapter.play).mockClear();

    act(() => {
      if (control === "play") result.current.controls.play(t("a"), [t("a"), t("b")]);
      else result.current.controls[control]();
    });
    expect(adapter.load).toHaveBeenCalledExactlyOnceWith("test://stream/a");
    expect(adapter.play).toHaveBeenCalledTimes(1);
    expect(result.current.state.isPlaying).toBe(true);
    expect(result.current.state.playbackError).toBeNull();
  });

  it("shows the generic message while it asks the server why", async () => {
    const probe = deferred<Response>();
    vi.stubGlobal("fetch", vi.fn(() => probe.promise));
    const { result, emit } = await setup();
    act(() => result.current.controls.play(tidal("1")));

    act(() => emit("error"));
    expect(result.current.state.playbackError?.message).toBe("Couldn't play this track.");
    expect(result.current.state.playbackError?.details.server).toBeUndefined();
    probe.resolve(new Response(refusal, { status: 502 }));
    await settle();
    expect(result.current.state.playbackError?.message).toBe(refusal);
  });

  it.each([
    ["more than 3s in", 10],
    ["with nothing behind it", 0],
  ])("reloads the failed track on prev %s", async (_case, time) => {
    const { result, adapter, emit, state } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => emit("error"));
    vi.mocked(adapter.load).mockClear();
    vi.mocked(adapter.seek).mockClear();

    state.time = time;
    act(() => result.current.controls.prev());
    expect(adapter.load).toHaveBeenCalledExactlyOnceWith("test://stream/a");
    expect(adapter.seek).not.toHaveBeenCalled();
    expect(result.current.state.isPlaying).toBe(true);
    expect(result.current.state.playbackError).toBeNull();
  });

  it("prepares the next track again after a retry", async () => {
    const { result, adapter, emit, state } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    state.dur = 100;
    state.time = 80;
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenCalledTimes(1);

    act(() => emit("error"));
    act(() => result.current.controls.toggle());
    state.time = 80; // the reload started the track over
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenCalledTimes(2);
    expect(adapter.prepareNext).toHaveBeenLastCalledWith("test://stream/b");
  });

  it("counts a retried track as a fresh listen", async () => {
    const { result, emit, state } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    state.dur = 100;
    state.time = 31;
    act(() => emit("timeupdate"));
    expect(api.recordPlay).toHaveBeenCalledTimes(1);

    act(() => emit("error"));
    act(() => result.current.controls.toggle());
    expect(result.current.state.isPlaying).toBe(true);
    state.time = 31; // the reload started the track over
    act(() => emit("timeupdate"));
    expect(api.recordPlay).toHaveBeenCalledTimes(2);
  });

  it("reloads a failed single-track loop instead of restarting it in place", async () => {
    const { result, adapter, emit } = await setup();
    act(() => result.current.controls.play(t("a")));
    act(() => result.current.controls.setRepeat("all"));
    act(() => emit("error"));
    vi.mocked(adapter.load).mockClear();

    act(() => result.current.controls.next());
    expect(adapter.load).toHaveBeenCalledExactlyOnceWith("test://stream/a");
    expect(result.current.state.playbackError).toBeNull();
  });
});

describe("usePlayerCore playNext", () => {

  it("puts tracks after the current one, in the order they were picked", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    act(() => {
      expect(result.current.controls.playNext([t("x")])).toBe(true);
    });
    act(() => {
      result.current.controls.playNext([t("y")]);
      // Before React commits, the second pick still lands behind the first.
      result.current.controls.playNext([t("z")]);
    });
    expect(ids(result.current.state.queue)).toEqual(["a", "x", "y", "z", "b", "c", "d"]);
    expect(result.current.state.index).toBe(0);
    expect(result.current.state.current?.id).toBe("a");

    act(() => result.current.controls.next());
    expect(result.current.state.current?.id).toBe("x");
  });

  it("starts a new run when the track changes", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    act(() => result.current.controls.playNext([t("x"), t("y")]));
    act(() => result.current.controls.next());
    act(() => result.current.controls.playNext([t("z")]));
    expect(ids(result.current.state.queue)).toEqual(["a", "x", "z", "y", "b", "c", "d"]);
  });

  it("starts a new run when the queue comes round to the same track", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("a"), [t("a"), t("b")]));
    act(() => result.current.controls.setRepeat("all"));
    act(() => result.current.controls.playNext([t("x")]));
    for (let i = 0; i < 3; i += 1) act(() => result.current.controls.next());
    expect(result.current.state.current?.id).toBe("a");
    act(() => result.current.controls.playNext([t("y")]));
    expect(ids(result.current.state.queue)).toEqual(["a", "y", "x", "b"]);
  });

  it("starts a new run when the same track is played anew, or the queue moves", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    act(() => result.current.controls.playNext([t("x")]));
    act(() => result.current.controls.play(t("a"), [t("a"), t("x"), t("c")]));
    act(() => result.current.controls.playNext([t("y")]));
    expect(ids(result.current.state.queue)).toEqual(["a", "y", "x", "c"]);

    // A jump back to the same track, and a shuffle change, end a run too.
    act(() => result.current.controls.jumpTo(0));
    act(() => result.current.controls.playNext([t("z")]));
    expect(ids(result.current.state.queue)).toEqual(["a", "z", "y", "x", "c"]);
    act(() => result.current.controls.setShuffle(true));
    act(() => result.current.controls.setShuffle(false));
    act(() => result.current.controls.playNext([t("w")]));
    expect(ids(result.current.state.queue)).toEqual(["a", "w", "z", "y", "x", "c"]);
  });

  it("moves a track that's already queued instead of adding it twice", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("b"), queue4()));
    act(() => result.current.controls.playNext([t("d")]));
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "d", "c"]);
    // One that already played moves up too, and the current track stays put.
    act(() => result.current.controls.playNext([t("a")]));
    expect(ids(result.current.state.queue)).toEqual(["b", "d", "a", "c"]);
    expect(result.current.state.index).toBe(0);
    expect(result.current.state.current?.id).toBe("b");
  });

  it("leaves out the current track and tracks that can't start", async () => {
    const { result } = await setup({ isTrackPlayable: (id) => id !== "y" });
    act(() => result.current.controls.play(t("a"), queue4()));
    act(() => {
      expect(result.current.controls.playNext([t("a"), { ...t("x"), unavailable: true }, t("y")])).toBe(false);
    });
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d"]);
  });

  it("plays the tracks when nothing is loaded", async () => {
    const { result, adapter } = await setup();
    act(() => {
      expect(result.current.controls.playNext([t("x"), t("y")])).toBe(true);
    });
    expect(result.current.state.current?.id).toBe("x");
    expect(ids(result.current.state.queue)).toEqual(["x", "y"]);
    expect(result.current.state.isPlaying).toBe(true);
    expect(adapter.load).toHaveBeenCalledWith("test://stream/x");
  });

  it("treats the rest of a first pick as a run when nothing was loaded", async () => {
    const { result } = await setup();
    act(() => result.current.controls.playNext([t("x"), t("y")]));
    act(() => result.current.controls.playNext([t("z")]));
    expect(ids(result.current.state.queue)).toEqual(["x", "y", "z"]);
    expect(result.current.state.current?.id).toBe("x");
  });

  it("plays a first pick in its own order with shuffle on", async () => {
    const { result } = await setup();
    act(() => result.current.controls.setShuffle(true));
    const picks = ["x", "y", "z", "w", "v"].map(t);
    act(() => result.current.controls.playNext(picks));
    expect(ids(result.current.state.queue)).toEqual(["x", "y", "z", "w", "v"]);
    expect(result.current.state.index).toBe(0);
    expect(result.current.state.shuffle).toBe(true);
    act(() => result.current.controls.playNext([t("u")]));
    expect(ids(result.current.state.queue)).toEqual(["x", "y", "z", "w", "v", "u"]);
    act(() => result.current.controls.setShuffle(false));
    expect(ids(result.current.state.queue)).toEqual(["x", "y", "z", "w", "v", "u"]);
  });

  it("stays next when shuffle is turned off", async () => {
    const { result } = await setup();
    act(() => result.current.controls.play(t("b"), queue4(), { shuffle: true }));
    act(() => result.current.controls.playNext([t("x")]));
    expect(result.current.state.queue[1]?.id).toBe("x");
    expect(result.current.state.queue).toHaveLength(5);

    act(() => result.current.controls.setShuffle(false));
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "x", "c", "d"]);
    expect(result.current.state.index).toBe(1);
    act(() => result.current.controls.next());
    expect(result.current.state.current?.id).toBe("x");
  });

  it("swaps the prepared next track for the new one", async () => {
    const { result, adapter, state, emit } = await setup({ crossfadeSeconds: 6 });
    adapter.activatePrepared = vi.fn(() => true);
    adapter.crossfadeToPrepared = vi.fn(() => true);
    adapter.clearPrepared = vi.fn();
    act(() => result.current.controls.play(t("a"), queue4()));
    state.dur = 180;
    state.time = 150;
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenLastCalledWith("test://stream/b");

    act(() => {
      result.current.controls.playNext([t("x")]);
      // A timeupdate before the queue commits mustn't fade into b.
      state.time = 176;
      emit("timeupdate");
    });
    expect(adapter.crossfadeToPrepared).not.toHaveBeenCalled();
    expect(adapter.clearPrepared).toHaveBeenCalled();

    state.time = 160;
    act(() => emit("timeupdate"));
    expect(adapter.prepareNext).toHaveBeenLastCalledWith("test://stream/x");
    state.time = 176;
    act(() => emit("timeupdate"));
    expect(adapter.crossfadeToPrepared).toHaveBeenCalledWith("test://stream/x", 4);
    expect(result.current.state.current?.id).toBe("x");
  });

  it("plays the picked track next when the current one ends before the pick commits", async () => {
    const { result, emit } = await setup();
    act(() => result.current.controls.play(t("a"), queue4()));
    act(() => {
      result.current.controls.playNext([t("x")]);
      emit("ended");
    });
    expect(ids(result.current.state.queue)).toEqual(["a", "x", "b", "c", "d"]);
    expect(result.current.state.current?.id).toBe("x");
    expect(result.current.state.index).toBe(1);

    // And a pick made before the advance commits goes after the new track.
    act(() => {
      emit("ended");
      result.current.controls.playNext([t("y")]);
    });
    expect(result.current.state.current?.id).toBe("b");
    expect(ids(result.current.state.queue)).toEqual(["a", "x", "b", "y", "c", "d"]);
    act(() => result.current.controls.next());
    expect(result.current.state.current?.id).toBe("y");
  });

  it("keeps its identity while the queue moves", async () => {
    const { result } = await setup();
    const playNext = result.current.controls.playNext;
    act(() => result.current.controls.play(t("a"), queue4()));
    act(() => result.current.controls.next());
    act(() => result.current.controls.playNext([t("x")]));
    expect(result.current.controls.playNext).toBe(playNext);
  });
});

describe("song radio continuation", () => {
  const options = { radio: { seed: "a", nextPage: 1, station: "8e92dcd7-f5d9-4ad6-a793-82706bc2470a" } };
  const page = { id: "radio", title: "Radio", subtitle: "", tracks: [t("c"), t("e"), t("e")] };

  it("suspends radio paging offline and resumes from the same cursor after reconnect", async () => {
    let offline = true;
    const { result, rerender } = await setup({
      isOffline: () => offline,
      resolveTrackUri: (id) => `file:///${id}`,
    });
    let finish!: (value: typeof page) => void;
    vi.mocked(api.getSongRadio)
      .mockReturnValueOnce(new Promise((resolve) => { finish = resolve; }))
      .mockResolvedValueOnce(page);
    act(() => result.current.controls.play(t("a"), queue4(), options));
    expect(api.getSongRadio).not.toHaveBeenCalled();
    offline = false;
    rerender();
    expect(api.getSongRadio).toHaveBeenCalledOnce();
    offline = true;
    rerender();
    expect(vi.mocked(api.getSongRadio).mock.calls[0][2]?.signal?.aborted).toBe(true);
    await act(async () => finish(page));
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d"]);
    offline = false;
    await act(async () => rerender());
    expect(vi.mocked(api.getSongRadio).mock.calls.map(([, cursor]) => cursor)).toEqual([1, 1]);
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d", "e"]);
  });

  it("appends unseen songs as the queue runs low and keeps the current song", async () => {
    const { result } = await setup();
    vi.mocked(api.getSongRadio).mockResolvedValueOnce(page);
    const queue = [...queue4(), t("x"), t("y")];
    act(() => result.current.controls.play(queue[0], queue, options));
    expect(api.getSongRadio).not.toHaveBeenCalled();
    await act(async () => { result.current.controls.next(); });
    expect(api.getSongRadio).toHaveBeenCalledWith("a", 1, expect.objectContaining({ signal: expect.anything() }));
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d", "x", "y", "e"]);
    expect(result.current.state.current?.id).toBe("b");
    act(() => result.current.controls.setShuffle(true));
    act(() => result.current.controls.setShuffle(false));
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d", "x", "y", "e"]);
  });

  it("follows advancing pages past repeats and unavailable songs, then stops at a repeated cursor", async () => {
    const { result } = await setup();
    vi.mocked(api.getSongRadio)
      .mockResolvedValueOnce({ ...page, tracks: [t("c"), { ...t("x"), unavailable: true }], next_page: 2 })
      .mockResolvedValueOnce({ ...page, next_page: 2 });
    await act(async () => { result.current.controls.play(t("a"), queue4(), options); });
    expect(vi.mocked(api.getSongRadio).mock.calls.map(([, , opts]) => opts?.station))
      .toEqual([options.radio.station, options.radio.station]);
    expect(vi.mocked(api.getSongRadio).mock.calls.map(([seed, cursor]) => [seed, cursor]))
      .toEqual([["a", 1], ["a", 2]]);
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d", "e"]);
  });

  it("continues an evicted station from its current page without repeating the expired ID", async () => {
    const { result } = await setup();
    vi.mocked(api.getSongRadio)
      .mockRejectedValueOnce(new ApiError(404, "station not found"))
      .mockResolvedValueOnce({ ...page, next_page: 2 })
      .mockResolvedValueOnce({ ...page, tracks: [t("f")] });
    await act(async () => { result.current.controls.play(t("a"), queue4(), options); });
    expect(vi.mocked(api.getSongRadio).mock.calls.map(([seed, cursor, opts]) => [seed, cursor, opts?.station]))
      .toEqual([["a", 1, options.radio.station], ["a", 1, undefined], ["a", 2, undefined]]);
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d", "e", "f"]);
  });

  it("stops automatic retries if the seed is also missing", async () => {
    const { result } = await setup();
    const missing = new ApiError(404, "not found");
    vi.mocked(api.getSongRadio).mockRejectedValueOnce(missing).mockRejectedValueOnce(missing);
    await act(async () => { result.current.controls.play(t("a"), queue4(), options); });
    expect(api.getSongRadio).toHaveBeenCalledTimes(2);
    expect(ids(result.current.state.queue)).toEqual(["a", "b", "c", "d"]);
  });

  it("drops late pages after a new selection", async () => {
    const { result } = await setup();
    let finish!: (value: typeof page) => void;
    vi.mocked(api.getSongRadio).mockReturnValueOnce(new Promise((resolve) => { finish = resolve; }));
    act(() => result.current.controls.play(t("a"), queue4(), options));
    act(() => result.current.controls.play(t("z")));
    await act(async () => { finish(page); });
    expect(ids(result.current.state.queue)).toEqual(["z"]);
  });
});
