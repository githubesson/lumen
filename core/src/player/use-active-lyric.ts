import { useLayoutEffect, useState } from "react";
import { activeLyric, type ActiveLyric, type SyncedLine } from "../lyrics";
import type { PlayerClock } from "./player-core";

/**
 * How far past a clock update words are timed. The clock updates every 250 ms
 * while it runs, so this only runs out once playback stops or nobody can see it.
 */
const LOOKAHEAD_MS = 1000;
/** Shortest wait before looking again, for audio that is behind the clock. */
const MIN_WAIT_MS = 16;
const NOT_STARTED = { line: -1, word: null };

/**
 * Where playback is in `lines`. The player's clock is too coarse for words sung
 * faster than it updates, so between its updates this waits for the moment the
 * next word or line starts. `lines` has to be stable between renders.
 */
export function useActiveLyric(
  lines: SyncedLine[],
  clock: PlayerClock,
  duration: number,
): Pick<ActiveLyric, "line" | "word"> {
  const [active, setActive] = useState<
    (Pick<ActiveLyric, "line" | "word"> & { lines: SyncedLine[] }) | null
  >(null);
  // Before paint, so new lyrics never show without their place in them.
  useLayoutEffect(() => {
    const deadline = performance.now() + LOOKAHEAD_MS;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const sync = () => {
      const position = clock.position();
      const { line, word, until } = activeLyric(lines, position, duration);
      setActive((shown) =>
        shown?.lines === lines && shown.line === line && shown.word === word
          ? shown
          : { lines, line, word },
      );
      // Rounded up: a timer that fires early would find nothing changed.
      const wait = Math.max(MIN_WAIT_MS, Math.ceil((until - position) * 1000));
      if (performance.now() + wait <= deadline) timer = setTimeout(sync, wait);
    };
    sync();
    return () => clearTimeout(timer);
  }, [lines, clock, duration]);
  return active?.lines === lines ? active : NOT_STARTED;
}
