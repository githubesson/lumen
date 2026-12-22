// @vitest-environment jsdom
/** `useActiveLyric` on the real player clock, read by a child as in the apps. */
import { act, render } from "@testing-library/react";
import { createElement, useLayoutEffect } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { SyncedLine } from "../src/lyrics";
import type { AudioAdapter } from "../src/player/audio-adapter";
import { createAudioAdapterEmitter } from "../src/player/audio-adapter";
import type { PlayerClock, PlayerControls } from "../src/player/player-core";
import { useActiveLyric } from "../src/player/use-active-lyric";
import { usePlayerCore } from "../src/player/use-player-core";

vi.mock("../src/api", () => ({
  api: {
    updateNowPlaying: vi.fn(() => Promise.resolve()),
    recordPlay: vi.fn(() => Promise.resolve()),
    scrobbleTrack: vi.fn(() => Promise.resolve()),
  },
  streamUrl: (id: string) => `test://stream/${id}`,
}));

const lines: SyncedLine[] = [
  { time: 10, text: "one two three four", section: false, wordTimes: [10, 10.05, 10.1, 10.2] },
  { time: 90, text: "much later", section: false, wordTimes: [90, 90.4] },
];

const storage = { getItem: async () => null, setItem: async () => {}, removeItem: async () => {} };

/**
 * A player whose audio runs on the wall clock, `startDelay` after it is asked
 * for, and whose seeks take time to land. As on a phone, it reports its
 * position once a second.
 */
function createPlayer() {
  const { on, emit } = createAudioAdapterEmitter();
  let audio = { at: 0, since: 0, playing: false };
  let target: number | null = null;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const options = { startDelay: 0 };
  const heard = () =>
    audio.at + (audio.playing ? (performance.now() - audio.since) / 1000 : 0);
  const move = (at: number, playing = audio.playing) => {
    audio = { at, since: performance.now(), playing };
  };
  const ping = () => {
    if (target === null) emit("timeupdate");
    timer = setTimeout(ping, 1000);
  };
  const adapter: AudioAdapter = {
    load: () => move(0, false),
    play: async () => {
      emit("play");
      timer = setTimeout(() => {
        move(heard(), true);
        ping();
      }, options.startDelay);
    },
    pause: () => stop(),
    seek: (seconds) => { target = seconds; },
    setVolume: () => {},
    setMuted: () => {},
    currentTime: () => target ?? heard(),
    duration: () => 180,
    on,
    dispose: () => {},
  };
  const settle = (at: number) => {
    target = null;
    move(at);
    emit("seeked");
    if (audio.playing) emit("timeupdate");
  };
  const stop = () => {
    clearTimeout(timer);
    move(heard(), false);
  };
  return {
    adapter,
    emit,
    stop,
    options,
    land: () => settle(target!),
    refuse: () => settle(heard()),
  };
}

let controls: PlayerControls;
let clock: PlayerClock;
let committed: string[];
let shown: string;

function Lyrics({ time }: { time: PlayerClock }) {
  const { line, word } = useActiveLyric(lines, time, 180);
  useLayoutEffect(() => {
    shown = `${line}:${word}`;
    if (committed.at(-1) !== shown) committed.push(shown);
  });
  return null;
}
function App({ adapter, open }: { adapter: AudioAdapter; open: boolean }) {
  const player = usePlayerCore({ adapter, storage, interpolateProgress: true });
  useLayoutEffect(() => {
    controls = player.controls;
    clock = player.time;
  });
  return open ? createElement(Lyrics, { time: player.time }) : null;
}

const run = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

/** The song, stopped at `at` for long enough that no lyric timer is left. */
async function stoppedAt(at: number, open = true) {
  const player = createPlayer();
  const view = render(createElement(App, { adapter: player.adapter, open }));
  await act(async () => {
    controls.play({ id: "a", title: "A", duration_ms: 180_000 });
  });
  await act(async () => controls.pause());
  await act(async () => controls.seek(at));
  await act(async () => player.land());
  await run(2000);
  committed.length = 0;
  return { ...player, view };
}

beforeEach(() => {
  committed = [];
  vi.useFakeTimers();
});
afterEach(() => {
  vi.useRealTimers();
});

it("follows words from the moment playback resumes", async () => {
  await stoppedAt(10);
  expect(shown).toBe("0:0");
  expect(vi.getTimerCount()).toBe(0);
  await act(async () => controls.toggle());
  await run(52);
  expect(shown).toBe("0:1");
  await run(50);
  expect(shown).toBe("0:2");
  await run(100);
  expect(committed).toEqual(["0:0", "0:1", "0:2", "0:3"]);
});

it("waits for the audio when it is slow to start", async () => {
  const { options } = await stoppedAt(10);
  options.startDelay = 700;
  await act(async () => controls.toggle());
  await run(699);
  expect(clock.position()).toBe(10);
  expect(committed).toEqual(["0:0"]);
  await run(53);
  expect(committed).toEqual(["0:0", "0:1"]);
});

it("follows a seek too short to change the rounded time", async () => {
  const { land } = await stoppedAt(10);
  await act(async () => controls.seek(10.08));
  expect(shown).toBe("0:1");
  await act(async () => land());
  expect(shown).toBe("0:1");
  expect(clock.currentTime).toBe(10);
});

it("stays at a seek's target while the player gets there", async () => {
  const { land } = await stoppedAt(10);
  await act(async () => controls.toggle());
  await act(async () => controls.seek(90));
  // Longer than it takes to reach the next word.
  await run(1500);
  expect(clock.position()).toBe(90);
  expect(clock.currentTime).toBe(90);
  await act(async () => land());
  expect(committed).toEqual(["0:0", "1:0"]);
  await run(401);
  expect(shown).toBe("1:1");
});

it("waits for a slow start after a seek has settled", async () => {
  const { options, land } = await stoppedAt(10);
  options.startDelay = 700;
  await act(async () => controls.seek(90));
  await act(async () => controls.toggle());
  await act(async () => land());
  await run(650);
  expect(clock.position()).toBe(90);
  expect(shown).toBe("1:0");
  await run(460);
  expect(shown).toBe("1:1");
});

it("returns to the music when a seek fails", async () => {
  const { refuse } = await stoppedAt(10);
  await act(async () => controls.toggle());
  await act(async () => controls.seek(90));
  expect(shown).toBe("1:0");
  await run(60);
  await act(async () => refuse());
  expect(shown).toBe("0:1");
  await run(500);
  expect(clock.position()).toBeCloseTo(10.56, 2);
});

it("restarts with the song", async () => {
  await stoppedAt(10.11);
  expect(shown).toBe("0:2");
  await act(async () => controls.prev());
  // The seek to the start is still under way.
  expect(clock.position()).toBe(0);
  expect(shown).toBe("-1:null");
});

it("restarts with a repeated song", async () => {
  const { emit, land, options, stop } = await stoppedAt(90.5);
  await act(async () => controls.setRepeat("one"));
  await act(async () => controls.toggle());
  expect(shown).toBe("1:1");
  options.startDelay = 700;
  stop();
  await act(async () => emit("ended"));
  expect(clock.position()).toBe(0);
  expect(shown).toBe("-1:null");
  // The song that ended isn't heard again until it starts over.
  await act(async () => land());
  await run(650);
  expect(clock.position()).toBe(0);
  await run(100);
  expect(clock.position()).toBeCloseTo(0.05, 2);
});

it("holds the word when playback pauses between native updates", async () => {
  const { adapter } = await stoppedAt(10);
  await act(async () => controls.toggle());
  await run(111);
  expect(shown).toBe("0:2");
  await act(async () => controls.pause());
  // The player hasn't said where it stopped, only that it was at 10 before.
  expect(clock.position()).toBeCloseTo(10.11, 2);
  await run(500);
  expect(shown).toBe("0:2");
  expect(clock.position()).toBeCloseTo(adapter.currentTime(), 5);
});

it("opens at the exact word, without first guessing from the rounded time", async () => {
  // Rounds to 10, where the first line starts.
  const { adapter, view } = await stoppedAt(9.9, false);
  view.rerender(createElement(App, { adapter, open: true }));
  expect(committed).toEqual(["-1:null"]);
});
