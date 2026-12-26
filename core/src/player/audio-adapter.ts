/**
 * Platform-agnostic audio playback surface consumed by `usePlayerCore`.
 * The web implementation wraps an HTMLAudioElement; the mobile implementation
 * wraps `expo-audio`'s `useAudioPlayer`. As long as events fire and the state
 * queries return sensible numbers, the shared hook behaves identically.
 *
 * Event semantics (normalized across platforms):
 *   - `loadedmetadata`: duration is now available.
 *   - `timeupdate`:     periodic (platform-defined cadence) position ping, and
 *                       one as the audio starts moving, also after `seeked`.
 *                       None while a seek is under way or playback waits for
 *                       data.
 *   - `play`:           playback requested, including resume from pause.
 *   - `waiting`:        playback needs more data. The next `timeupdate` resumes
 *                       the clock without a pause or a new play request.
 *   - `pause`:          genuine pause (programmatic, user or system); excludes
 *                       buffering, source changes and natural track end.
 *   - `seeked`:         seek over and position settled: at its target, or
 *                       where it was if the platform couldn't seek.
 *   - `ended`:          reached end of source.
 *   - `error`:          the current source failed to load or play and won't
 *                       recover on its own; only `load` brings it back. Never
 *                       fired for a source passed to `prepareNext` until it
 *                       is activated.
 *
 * Every call to `on` must return an unsubscribe function.
 */
export type AudioAdapterEvent =
  | "loadedmetadata"
  | "timeupdate"
  | "play"
  | "waiting"
  | "pause"
  | "seeked"
  | "ended"
  | "error";

export interface AudioAdapter {
  /** Replace the current source; does not auto-play. */
  load(url: string): void;
  /** Begin loading the next source without disturbing current playback. */
  prepareNext?(url: string): void;
  /**
   * Promote and start a source previously passed to `prepareNext`. Returns
   * false when it is not ready so the core can fall back to `load` + `play`.
   */
  activatePrepared?(url: string): boolean;
  /**
   * Start a source previously passed to `prepareNext` while the current one
   * plays on, fading the current out and it in over `seconds`; the current
   * one then stops. From then on it is the current source, as after
   * `activatePrepared`, and only its events fire. Returns false when it is not
   * ready, or the platform can't fade, and changes nothing then.
   */
  crossfadeToPrepared?(url: string, seconds: number): boolean;
  /** Cancel and release any source prepared for a future transition. */
  clearPrepared?(): void;
  /**
   * Begin playback (or resume). Must be idempotent when already playing.
   * Resolves on success; rejects if the platform refused (e.g. web autoplay
   * block) so the hook can flip `isPlaying` back to false.
   */
  play(): Promise<void>;
  /** Pause playback. Must be idempotent when already paused. */
  pause(): void;
  /** Seek to position in seconds. Must clamp or ignore out-of-range values gracefully. */
  seek(seconds: number): void;
  /** Set volume in [0, 1]. */
  setVolume(v: number): void;
  /** Set muted flag independently of volume. */
  setMuted(m: boolean): void;
  /** Current playhead position in seconds; a seek's target while it is under way. */
  currentTime(): number;
  /** Total duration in seconds, or NaN/0 if unknown. */
  duration(): number;
  /** Subscribe to an event. Returns an unsubscribe function. */
  on(event: AudioAdapterEvent, handler: () => void): () => void;
  /**
   * What the platform said about the latest `error`, for the failure's
   * details; null when it said nothing.
   */
  errorDetail?(): string | null;
  /** Release any resources held by this adapter. */
  dispose(): void;
}

export interface AudioAdapterEmitter {
  /** `AudioAdapter.on`: subscribe to an event; returns an unsubscribe function. */
  on(event: AudioAdapterEvent, handler: () => void): () => void;
  /** Call every handler subscribed to `event`. */
  emit(event: AudioAdapterEvent): void;
  /** Drop every subscription; for `AudioAdapter.dispose`. */
  clear(): void;
}

/**
 * The listener registry behind `AudioAdapter.on`. Adapters funnel their native
 * events through one of these, so repeated `on()` calls don't each attach a
 * native listener.
 */
export function createAudioAdapterEmitter(): AudioAdapterEmitter {
  const listeners = new Map<AudioAdapterEvent, Set<() => void>>();
  return {
    on(event, handler) {
      let set = listeners.get(event);
      if (!set) {
        set = new Set();
        listeners.set(event, set);
      }
      set.add(handler);
      return () => {
        set.delete(handler);
      };
    },
    emit(event) {
      const set = listeners.get(event);
      if (!set) return;
      for (const handler of set) handler();
    },
    clear() {
      listeners.clear();
    },
  };
}
