// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { SyncedLine } from "../src/lyrics";
import type { PlayerClock } from "../src/player/player-core";
import { useActiveLyric } from "../src/player/use-active-lyric";

// Four words in a third of a second: more than one per clock update.
const lines: SyncedLine[] = [
  { time: 10, text: "one two three four", section: false, wordTimes: [10, 10.09, 10.2, 10.31] },
  { time: 12, text: "[Chorus]", section: true },
];

/** A player: `position` runs on while it plays, and `clock` updates every 250 ms. */
let playhead: { at: number; since: number; playing: boolean };
const position = () =>
  playhead.at + (playhead.playing ? (performance.now() - playhead.since) / 1000 : 0);
const clock = (): PlayerClock => ({
  currentTime: Math.round(position() * 4) / 4,
  duration: 60,
  position,
});
const start = (at: number, playing = true) => {
  playhead = { at, since: performance.now(), playing };
};

function setup() {
  const seen: string[] = [];
  const hook = renderHook(
    (props: { lines: SyncedLine[]; clock: PlayerClock }) => {
      const active = useActiveLyric(props.lines, props.clock, 60);
      const shown = `${active.line}:${active.word}`;
      if (seen.at(-1) !== shown) seen.push(shown);
      return active;
    },
    { initialProps: { lines, clock: clock() } },
  );
  const run = (ms: number) => act(() => vi.advanceTimersByTime(ms));
  const update = (next = lines) => hook.rerender({ lines: next, clock: clock() });
  return { ...hook, seen, run, update };
}

beforeEach(() => {
  vi.useFakeTimers();
});
afterEach(() => {
  vi.useRealTimers();
});

it("changes words when they start, not when the clock updates", () => {
  start(9.8);
  const { result, run, seen } = setup();
  expect(result.current).toMatchObject({ line: -1, word: null });
  run(199);
  expect(result.current.line).toBe(-1);
  run(2);
  expect(result.current).toMatchObject({ line: 0, word: 0 });
  run(90);
  expect(result.current.word).toBe(1);
  run(110);
  expect(result.current.word).toBe(2);
  run(110);
  expect(result.current.word).toBe(3);
  expect(seen).toEqual(["-1:null", "0:0", "0:1", "0:2", "0:3"]);
});

it("goes by the exact position, not the rounded clock", () => {
  // Rounded, this is 10.25, which is past the third word.
  start(10.15, false);
  const { result } = setup();
  expect(result.current.word).toBe(1);
});

it("keeps going while the clock updates, and stops by itself once it doesn't", () => {
  start(9);
  const { result, run, update } = setup();
  for (let ms = 0; ms < 3000; ms += 250) {
    run(250);
    update();
  }
  expect(result.current).toMatchObject({ line: 1, word: null });
  // Nothing is left to wait for, playing or paused just before a word.
  expect(vi.getTimerCount()).toBe(0);
  start(10.08, false);
  update();
  expect(vi.getTimerCount()).toBe(1);
  run(1100);
  expect(result.current).toMatchObject({ line: 0, word: 0 });
  expect(vi.getTimerCount()).toBe(0);
});

it("follows a seek and never shows an old song's position in new lyrics", () => {
  start(10.32);
  const { result, seen, update } = setup();
  expect(result.current).toMatchObject({ line: 0, word: 3 });
  start(10);
  update();
  expect(result.current).toMatchObject({ line: 0, word: 0 });

  start(0);
  seen.length = 0;
  update([{ time: 5, text: "another song", section: false }]);
  expect(seen).toEqual(["-1:null"]);
});

it("drops its timer when the lyrics close", () => {
  start(9.9);
  const { unmount } = setup();
  expect(vi.getTimerCount()).toBe(1);
  unmount();
  expect(vi.getTimerCount()).toBe(0);
});
