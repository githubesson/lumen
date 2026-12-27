import { useCallback, useEffect, useRef, useState } from "react";
import {
  activityTrack,
  buildNowPlayingMetadata,
  getLatestPlaybackActivity,
  remoteActivityTime,
  type PlaybackDevice,
  subscribePlaybackActivity,
} from "@music-library/core";
import {
  signAlbumCoverUrl,
  type PlaybackActivity,
  type TrackListItem,
} from "../api";
import { usePlayer, usePlayerAdapter, useRemotePlayback } from "../context/Player";
import {
  clearDiscordActivity,
  isElectron,
  pushDiscordActivity,
} from "./platform";

type DiscordActivity = Parameters<typeof pushDiscordActivity>[0];

/**
 * Sends presence over IPC, skipping updates Discord already shows. One track
 * change reports three times (the track effect, `loadedmetadata`, `play`) and
 * remote heartbeats repeat unchanged state; each push is an IPC round trip and
 * a Discord RPC call. A playing update is the same when its implied start time
 * is within a second (elapsed seconds are floored).
 *
 * Only an update Discord confirmed (or one still in flight) suppresses
 * repeats: a failed push (Discord closed, reconnect backoff) must go out again
 * with the next event. The main process also retries it after its backoff.
 */
function createPresenceSender() {
  type Sent = { key: string; startSec: number | null; elapsedSec: number };
  let shown: Sent | null = null;
  let shownSeq = 0;
  let inFlight: Sent | null = null;
  let seq = 0;
  const same = (a: Sent | null, b: Sent) =>
    a?.key === b.key &&
    (b.startSec === null
      ? a.startSec === null && a.elapsedSec === b.elapsedSec
      : a.startSec !== null && Math.abs(a.startSec - b.startSec) < 1.5);
  return {
    async push(activity: DiscordActivity) {
      const { elapsedSec = 0, ...rest } = activity;
      const entry: Sent = {
        key: JSON.stringify(rest),
        startSec: activity.isPlaying ? Date.now() / 1000 - elapsedSec : null,
        elapsedSec,
      };
      if (same(inFlight ?? shown, entry)) return;
      const mySeq = ++seq;
      inFlight = entry;
      const result = await pushDiscordActivity(activity);
      if (inFlight === entry) inFlight = null;
      if (result?.ok && mySeq > shownSeq) {
        shown = entry;
        shownSeq = mySeq;
      }
    },
    clear() {
      shown = null;
      inFlight = null;
      // Pushes still in flight must not mark their state as shown.
      shownSeq = ++seq;
      return clearDiscordActivity();
    },
  };
}

interface SignedCoverCacheEntry {
  url: string;
  expiresAt: number; // unix seconds
}

/**
 * Push the currently playing track to Discord Rich Presence when running
 * inside Electron. No-ops in the browser build. The desktop app's local
 * now-playing API reports the same feed, so this runs with Discord off too.
 *
 * A selected remote device uses its activity timestamps; local adapter events
 * are ignored until playback returns to this desktop.
 *
 * Local pushes happen on raw adapter events, including the first `timeupdate`
 * after `waiting`. They read live `currentTime` / `duration` from the adapter,
 * so the embed updates the same frame the audio engine reacts. Avoids the
 * React-state round-trip and the 250 ms quantization in `usePlayerTime`.
 */
/**
 * How long a track's end waits for the queue to go on before the card comes
 * down: long enough for the next track (or a stream) to start.
 */
export const QUEUE_END_GRACE_MS = 3000;

export function useDiscordPresence() {
  const { current, isPlaying } = usePlayer();
  const adapter = usePlayerAdapter();
  const { targetDevice } = useRemotePlayback();
  const targetDeviceRef = useRef<PlaybackDevice | null>(null);
  const currentRef = useRef<TrackListItem | null>(null);
  const isPlayingRef = useRef(false);
  // The track whose end stopped playback (the queue ran out), until playing again.
  const endedTrackRef = useRef<string | null>(null);
  const queueEndTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);
  const coverUrlCacheRef = useRef<Map<string, SignedCoverCacheEntry>>(new Map());
  const remoteActivityPushedRef = useRef(false);
  const remoteActivityPendingRef = useRef(false);
  const remotePushGenerationRef = useRef(0);
  const [presence] = useState(createPresenceSender);
  const pushLocalActivityRef = useRef<
    (overrides?: { isPlaying?: boolean; elapsedSec?: number }) => void
  >(() => {});

  const pushRemoteActivity = useCallback(
    async (activity: PlaybackActivity | null) => {
      // An explicitly selected device owns presence, including its paused or
      // empty state. Other devices' broadcasts must not replace it.
      if (targetDeviceRef.current) activity = targetDeviceRef.current.activity;
      const localTrack = currentRef.current;
      // A playing local player stays authoritative. A paused local player only
      // yields to a remote device that is actually playing; paused remote
      // heartbeats must not replace (or leave behind) its local status.
      if (
        localTrack &&
        (isPlayingRef.current || !activity?.is_playing)
      ) {
        if (
          remoteActivityPushedRef.current ||
          remoteActivityPendingRef.current
        ) {
          pushLocalActivityRef.current({
            isPlaying: isPlayingRef.current,
          });
        }
        return;
      }

      const generation = ++remotePushGenerationRef.current;
      remoteActivityPendingRef.current = !!activity;
      if (!activity) {
        remoteActivityPushedRef.current = false;
        await presence.clear();
        return;
      }

      const track = activityTrack(activity)!;
      const coverUrl = await resolveSignedCoverUrl(
        track,
        coverUrlCacheRef.current,
      );
      if (
        generation !== remotePushGenerationRef.current ||
        (currentRef.current !== null &&
          (isPlayingRef.current || !activity.is_playing))
      ) {
        if (generation === remotePushGenerationRef.current) {
          remoteActivityPendingRef.current = false;
        }
        return;
      }
      remoteActivityPendingRef.current = false;
      remoteActivityPushedRef.current = true;
      // The text the OS now-playing surfaces show, cleaned up for display.
      const text = buildNowPlayingMetadata(track)!;
      await presence.push({
        trackId: activity.track_id,
        title: text.title,
        artist: text.artist,
        album: text.albumTitle,
        coverUrl,
        durationSec: activity.duration_sec,
        elapsedSec: Math.floor(remoteActivityTime(activity).currentTime),
        isPlaying: activity.is_playing,
      });
    },
    [presence],
  );

  // Push on every interesting adapter event. The adapter fires these directly
  // from the underlying audio element, so there's no quantization or rAF
  // delay between the user action and the Discord update.
  useEffect(() => {
    if (!isElectron()) return;

    const pushLocal = (overrides?: {
      isPlaying?: boolean;
      elapsedSec?: number;
    }) => {
      const track = currentRef.current;
      if (targetDeviceRef.current || !track) return;
      const generation = ++remotePushGenerationRef.current;
      remoteActivityPendingRef.current = false;
      remoteActivityPushedRef.current = false;
      // A finished queue leaves its last track loaded but stopped: take the
      // card down rather than showing it paused forever.
      if (!(overrides?.isPlaying ?? true) && endedTrackRef.current === track.id) {
        void presence.clear();
        return;
      }
      const cover = coverUrlCacheRef.current;
      const trackId = track.id;
      const duration = adapter.duration() || 0;
      const elapsed =
        overrides?.elapsedSec ?? Math.max(0, adapter.currentTime());
      const isPlaying = overrides?.isPlaying ?? true;
      void (async () => {
        const coverUrl = await resolveSignedCoverUrl(track, cover);
        if (
          generation !== remotePushGenerationRef.current ||
          targetDeviceRef.current !== null ||
          currentRef.current?.id !== trackId
        ) {
          return;
        }
        const text = buildNowPlayingMetadata(track)!;
        await presence.push({
          trackId,
          title: text.title,
          artist: text.artist,
          album: text.albumTitle,
          coverUrl,
          durationSec: duration > 0 ? duration : undefined,
          elapsedSec: Math.floor(elapsed),
          isPlaying,
        });
      })();
    };

    pushLocalActivityRef.current = pushLocal;
    const pushPreferred = (overrides: {
      isPlaying: boolean;
      elapsedSec?: number;
    }) => {
      if (targetDeviceRef.current) return;
      isPlayingRef.current = overrides.isPlaying;
      const remote = getLatestPlaybackActivity();
      if (!overrides.isPlaying && remote?.is_playing) {
        void pushRemoteActivity(remote);
      } else {
        pushLocal(overrides);
      }
    };

    const cancelQueueEnd = () => {
      if (queueEndTimerRef.current) clearTimeout(queueEndTimerRef.current);
      queueEndTimerRef.current = null;
    };
    let waiting = false;
    const offPlay = adapter.on("play", () => {
      waiting = false;
      cancelQueueEnd();
      endedTrackRef.current = null;
      pushPreferred({ isPlaying: true });
    });
    // Recovery can resume the clock without a new play event. Correct the
    // card once, without treating buffering as a user pause.
    const offWaiting = adapter.on("waiting", () => {
      waiting = true;
    });
    const offTime = adapter.on("timeupdate", () => {
      if (!waiting) return;
      waiting = false;
      if (isPlayingRef.current) pushLocal();
    });
    // Every track's end fires `pause`, then `ended`, and the paused card is
    // out by then. When the queue goes on, the next track (or a repeat)
    // starts playing within moments; when it ran out, nothing does, and the
    // card comes down rather than staying paused. As with a pause, a device
    // that's playing elsewhere keeps its card.
    const offEnded = adapter.on("ended", () => {
      const ended = currentRef.current?.id ?? null;
      endedTrackRef.current = ended;
      cancelQueueEnd();
      queueEndTimerRef.current = setTimeout(() => {
        queueEndTimerRef.current = null;
        if (isPlayingRef.current || currentRef.current?.id !== ended) return;
        pushPreferred({ isPlaying: false });
      }, QUEUE_END_GRACE_MS);
    });
    const offPause = adapter.on("pause", () =>
      pushPreferred({ isPlaying: false }),
    );
    // `repeat:one` is handled by the core (ended → seek(0) → play), so the
    // loop reset reaches us via `seeked`. Non-loop track ends arrive as a
    // `current` change, which the track-change effect below handles.
    const offSeeked = adapter.on("seeked", () =>
      pushPreferred({ isPlaying: isPlayingRef.current }),
    );
    const offMeta = adapter.on("loadedmetadata", () =>
      pushPreferred({ isPlaying: isPlayingRef.current }),
    );

    return () => {
      pushLocalActivityRef.current = () => {};
      cancelQueueEnd();
      offPlay();
      offWaiting();
      offTime();
      offEnded();
      offPause();
      offSeeked();
      offMeta();
    };
  }, [adapter, presence, pushRemoteActivity]);

  // Track, play-state and target changes re-evaluate which device owns presence.
  // A new local track starts at elapsedSec=0 until the adapter reports more.
  useEffect(() => {
    if (!isElectron()) return;
    // The adapter can still hold the previous track's time during a switch.
    const changedTrack = !targetDeviceRef.current && current?.id !== currentRef.current?.id;
    targetDeviceRef.current = targetDevice;
    currentRef.current = targetDevice ? null : current;
    isPlayingRef.current = isPlaying;
    if (targetDevice) {
      void pushRemoteActivity(targetDevice.activity);
      return;
    }
    if (!current) {
      void pushRemoteActivity(getLatestPlaybackActivity());
      return;
    }
    const remote = getLatestPlaybackActivity();
    if (!isPlaying && remote?.is_playing) {
      void pushRemoteActivity(remote);
    } else {
      pushLocalActivityRef.current({ isPlaying, elapsedSec: changedTrack ? 0 : undefined });
    }
  }, [current, isPlaying, pushRemoteActivity, targetDevice]);

  // The player-owned WebSocket publishes live snapshots from other signed-in
  // devices. Keep Discord mirrored while this desktop player is not actively
  // playing, including when it still has a paused track loaded.
  useEffect(() => {
    if (!isElectron()) return;
    return subscribePlaybackActivity((activity) => {
      if (!targetDeviceRef.current) void pushRemoteActivity(activity);
    });
  }, [pushRemoteActivity]);

  // Signing out unmounts the shell without unloading the window. Invalidate
  // both local and remote cover lookups before clearing the shared feed.
  useEffect(() => {
    if (!isElectron()) return;
    const clear = () => {
      remotePushGenerationRef.current += 1;
      void presence.clear();
    };
    window.addEventListener("beforeunload", clear);
    return () => {
      window.removeEventListener("beforeunload", clear);
      clear();
    };
  }, [presence]);
}

/** Renders nothing; mounts the presence sync (lazy-loaded by the shell). */
export default function DiscordPresence() {
  useDiscordPresence();
  return null;
}

/**
 * Resolve the cover URL to ship with a Discord activity push. Discord's media
 * proxy fetches `large_image` server-side without user cookies, so it can
 * only use public URLs: remote (TIDAL) covers arrive as the backend's authed
 * `/api/covers/remote?url=…` proxy path and must be unwrapped back to the
 * public CDN URL, while local covers need the signed backend path.
 *
 * Returns undefined when the track has no usable cover or signing failed;
 * Electron then falls back to the uploaded "lumen" asset
 * key on Discord's side.
 */
async function resolveSignedCoverUrl(
  track: TrackListItem,
  cache: Map<string, SignedCoverCacheEntry>,
): Promise<string | undefined> {
  if (track.cover_url) {
    const publicUrl = publicCoverUrl(track.cover_url);
    if (publicUrl) return publicUrl;
    // Same-origin authed path Discord can't fetch — fall through to the
    // signed album cover, or the Discord-side asset fallback.
  }
  if (!track.album_id) return undefined;
  const nowSec = Math.floor(Date.now() / 1000);
  const cached = cache.get(track.album_id);
  // Refresh 10 minutes before expiry so a slow sign request doesn't leave us
  // shipping an already-expired URL.
  if (cached && cached.expiresAt - nowSec > 600) {
    return toAbsolute(cached.url);
  }
  try {
    const res = await signAlbumCoverUrl(track.album_id);
    cache.set(track.album_id, { url: res.url, expiresAt: res.expires_at });
    return toAbsolute(res.url);
  } catch {
    return undefined;
  }
}

/**
 * Extract a publicly fetchable URL from a track's cover_url, or undefined if
 * there isn't one. The backend's `/api/covers/remote?url=…` proxy carries the
 * original CDN URL in its query string; other cross-origin URLs (e.g. raw
 * CDN links in activity rows written before the proxy existed) are already
 * public. Anything else same-origin is auth-gated and useless to Discord.
 */
function publicCoverUrl(coverUrl: string): string | undefined {
  const abs = toAbsolute(coverUrl);
  if (!abs) return undefined;
  try {
    const u = new URL(abs);
    if (u.pathname.endsWith("/api/covers/remote")) {
      return u.searchParams.get("url") ?? undefined;
    }
    if (u.origin !== window.location.origin) return abs;
    return undefined;
  } catch {
    return undefined;
  }
}

function toAbsolute(relOrAbs: string): string | undefined {
  try {
    return new URL(relOrAbs, window.location.origin).toString();
  } catch {
    return undefined;
  }
}
