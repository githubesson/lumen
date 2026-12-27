/**
 * Remote playback, target selection and offline fallback. Each client handles
 * its own command triggers, such as keyboard shortcuts or lock-screen controls.
 */

import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import type { PlaybackQueueSnapshot } from "./queue-sync";
import type { PlaybackActivity, TrackListItem } from "../api";
import { displayText } from "../format";
import { canonicalTrackId, playableTracks, playlistKey } from "../track";
import {
  clampVolume,
  extrapolatePosition,
  fisherYatesWithAnchor,
  trackIndex,
  type PlayerClock,
  type PlayerState,
  type RepeatMode,
  type TimeState,
} from "./player-core";
import {
  sendRemotePlaybackCommand,
  type PlaybackDevice,
  type PlaybackRemoteSessionSnapshot,
  type RemotePlaybackCommandAction,
  type RemotePlaybackCommandResult,
} from "./activity-sync";

/**
 * The slice of playback state that belongs to the *controlled* device.
 *
 * While a remote target is selected the UI must not show the local player's
 * volume or repeat mode, and the target only reports back on its next activity
 * heartbeat — so this is held locally and advanced optimistically.
 */
export interface ControlledPlaybackState {
  volume: number;
  muted: boolean;
  shuffle: boolean;
  repeat: RepeatMode;
}

/**
 * Devices that can be controlled from here: everyone except this device, that
 * is online and has opted into remote control.
 */
export function filterRemoteDevices(
  devices: PlaybackDevice[],
  selfDeviceId: string | null,
): PlaybackDevice[] {
  return devices.filter(
    (device) =>
      device.deviceId !== selfDeviceId &&
      device.online &&
      device.controlEnabled,
  );
}

/**
 * Return to local controls when fresh presence data removes the selected target.
 * Preserve the last snapshot while our own connection is down or awaiting its
 * first device list: neither condition confirms that the target went offline.
 */
export function useRemotePlaybackTarget(session: PlaybackRemoteSessionSnapshot, enabled = true) {
  const filteredDevices = useMemo(
    () => enabled ? filterRemoteDevices(session.devices, session.deviceId) : [],
    [enabled, session.devices, session.deviceId],
  );
  // A change to this device's own entry (its heartbeat echo) rebuilds
  // `session.devices`; keep the filtered list when its members are the same.
  // When they differ, this render already uses the new list.
  const [stableDevices, setStableDevices] = useState(filteredDevices);
  const sameMembers =
    stableDevices.length === filteredDevices.length &&
    filteredDevices.every((device, index) => device === stableDevices[index]);
  if (!sameMembers) setStableDevices(filteredDevices);
  const remoteDevices = sameMembers ? stableDevices : filteredDevices;
  const [selectedDevice, setSelectedDevice] = useState<PlaybackDevice | null>(null);
  // Explicitly disabling playback sync returns to local controls without
  // transferring playback or automatically reselecting on reconnect.
  const targetDevice = !enabled ? null : session.connected && session.devicesReady
    ? remoteDevices.find((device) => device.deviceId === selectedDevice?.deviceId) ?? null
    : selectedDevice;

  // Reconcile before children render so controls cannot route to a vanished
  // target for one extra render. Clearing selection also prevents an automatic
  // switch back to remote if that device later reconnects.
  if (selectedDevice !== targetDevice) {
    setSelectedDevice(targetDevice);
  }

  const setTargetDeviceId = useCallback((deviceId: string | null) => {
    setSelectedDevice(remoteDevices.find((device) => device.deviceId === deviceId) ?? null);
  }, [remoteDevices]);

  return {
    remoteDevices,
    targetDevice,
    targetDeviceId: targetDevice?.deviceId ?? null,
    setTargetDeviceId,
  };
}

/**
 * Advance the controlled state for a command the target accepted, so the UI
 * responds immediately instead of waiting a heartbeat. Unrecognized or
 * malformed arguments return the state unchanged rather than guessing.
 *
 * Setting a non-zero volume also clears mute, matching what every player does
 * when you drag the slider up from silence.
 */
export function optimisticControlledState(
  state: ControlledPlaybackState,
  action: RemotePlaybackCommandAction,
  args: Record<string, unknown>,
): ControlledPlaybackState {
  switch (action) {
    case "set_volume":
      return typeof args.volume === "number"
        ? {
            ...state,
            volume: clampVolume(args.volume),
            muted: args.volume > 0 ? false : state.muted,
          }
        : state;
    case "set_muted":
      return typeof args.muted === "boolean"
        ? { ...state, muted: args.muted }
        : state;
    case "set_shuffle":
      return typeof args.shuffle === "boolean"
        ? { ...state, shuffle: args.shuffle }
        : state;
    case "set_repeat":
      return args.repeat === "off" || args.repeat === "all" || args.repeat === "one"
        ? { ...state, repeat: args.repeat }
        : state;
    default:
      return state;
  }
}

/** The server accepts at most this many tracks in a play_track command. */
export const REMOTE_QUEUE_LIMIT = 50;

// A fresh read can give every row a new object and every copy of a TIDAL
// song a local ID. Find the same occurrence, even if other rows moved.
function previewPick(track: TrackListItem, preview: TrackListItem[], list: TrackListItem[]) {
  const same = list.indexOf(track);
  if (same >= 0 && list.lastIndexOf(track) === same) return same;
  const at = Math.max(0, trackIndex(preview, track));
  const key = playlistKey(track);
  const id = canonicalTrackId(track.id);
  const matches = (item: TrackListItem) => playlistKey(item) === key || canonicalTrackId(item.id) === id;
  let earlier = 0;
  for (let i = 0; i < at; i++) if (matches(preview[i])) earlier++;
  for (let i = 0; i < list.length; i++) {
    if (!matches(list[i])) continue;
    if (earlier === 0) return i;
    earlier--;
  }
  // An earlier copy can lose its local ID or disappear. Keep a match in
  // place, or one row up if its previous neighbour moved with it.
  if (list[at] && matches(list[at])) return at;
  if (at >= 2 && list[at - 1] && matches(list[at - 1]) &&
      playlistKey(list[at - 2]) === playlistKey(preview[at - 1])) return at - 1;
  // The pick disappeared. Keep it between the neighbours at its old position.
  const insert = Math.min(at, list.length);
  list.splice(insert, 0, track);
  return insert;
}

/** Unavailable rows cannot be flagged on the wire and must stay out of the window. */
export function remotePlayWindow(
  track: TrackListItem,
  queue: TrackListItem[] = [],
  shuffle = false,
  preview?: TrackListItem[],
) {
  const source = playableTracks(queue);
  const at = preview ? previewPick(track, playableTracks(preview), source) : trackIndex(source, track);
  if (at < 0) return { track, queue: [track], atEnd: true };
  const selected = preview ? source[at] : track;
  if (shuffle) {
    source.splice(at, 1);
    const rest = fisherYatesWithAnchor(source, null);
    return {
      track: selected,
      queue: [selected, ...rest.slice(0, REMOTE_QUEUE_LIMIT - 1)],
      atEnd: rest.length < REMOTE_QUEUE_LIMIT,
    };
  }
  // JSON loses object identity. The receiver starts at the first exact ID,
  // so retain every neighbour after the last earlier match and fill forwards.
  let start = Math.max(0, Math.min(at - 24, source.length - REMOTE_QUEUE_LIMIT));
  for (let i = at - 1; i >= start; i--) {
    if (source[i].id === selected.id) {
      start = i + 1;
      break;
    }
  }
  const end = start + REMOTE_QUEUE_LIMIT;
  return { track: selected, queue: source.slice(start, end), atEnd: end >= source.length };
}

export function buildRemoteQueue(
  track: TrackListItem,
  queue?: TrackListItem[],
): TrackListItem[] {
  return remotePlayWindow(track, queue).queue;
}

export { compactRemoteTrack } from "./queue-sync";

/**
 * The remote device's current position, extrapolated forward from the
 * heartbeat that reported it. Activity arrives every few seconds, so without
 * this the scrubber would visibly tick in jumps.
 *
 * Only a *playing* target advances; a paused one sits where it was reported.
 * Both are clamped to the track duration — the web copy skipped the clamp on
 * the paused branch, which let a stale heartbeat render a position past the
 * end of the track.
 */
export function remoteActivityTime(
  activity:
    | Pick<PlaybackActivity, "is_playing" | "position_sec" | "duration_sec" | "updated_at">
    | null
    | undefined,
): TimeState {
  if (!activity) return { currentTime: 0, duration: 0 };
  const duration = activity.duration_sec ?? 0;
  const updatedAt = Date.parse(activity.updated_at);
  const elapsed =
    activity.is_playing && Number.isFinite(updatedAt)
      ? (Date.now() - updatedAt) / 1000
      : 0;
  return {
    currentTime: extrapolatePosition(activity.position_sec, elapsed, duration),
    duration,
  };
}

/** Cadence for re-extrapolating a remote target's position between heartbeats. */
const REMOTE_CLOCK_TICK_MS = 250;

/**
 * {@link remoteActivityTime}, kept ticking. Heartbeats arrive every ~10s and
 * the extrapolation is only as fresh as its last call, so reading it from a
 * memo keyed on the heartbeat makes the position — and everything derived from
 * it, like synced lyrics — advance in ten-second leaps. This re-evaluates on a
 * timer while the target reports playing, matching the 250ms cadence local
 * playback gets from the rAF interpolation loop.
 *
 * `enabled` lets a platform stop the ticking when nothing is watching (the
 * phone passes its foreground state). A paused or absent target does not tick
 * either; its position is re-read only when the next heartbeat arrives.
 */
export function useRemoteActivityClock(
  activity: PlaybackActivity | null | undefined,
  enabled = true,
): PlayerClock {
  // Seeded from an effect rather than the initializer: `remoteActivityTime`
  // reads the wall clock, which render-phase code must not.
  const [time, setTime] = useState<TimeState>({ currentTime: 0, duration: 0 });
  // By value, since `activity` can be a fresh object every render: only a new
  // heartbeat replaces `read`, and with it the clock.
  const playing = !!activity?.is_playing;
  const positionSec = activity?.position_sec ?? 0;
  const durationSec = activity?.duration_sec ?? 0;
  const updatedAt = activity?.updated_at ?? "";
  const read = useCallback(
    () =>
      remoteActivityTime({
        is_playing: playing,
        position_sec: positionSec,
        duration_sec: durationSec,
        updated_at: updatedAt,
      }),
    [playing, positionSec, durationSec, updatedAt],
  );
  useEffect(() => {
    const sync = () => {
      const raw = read();
      // Same 250ms quantization local playback applies to its time state:
      // consumers re-render on the tick grid, not on every wall-clock read.
      const step = REMOTE_CLOCK_TICK_MS / 1000;
      const next = {
        currentTime: Math.round(raw.currentTime / step) * step,
        duration: raw.duration,
      };
      setTime((prev) =>
        prev.currentTime === next.currentTime && prev.duration === next.duration
          ? prev
          : next,
      );
    };
    sync();
    if (!enabled || !playing) return;
    const interval = setInterval(sync, REMOTE_CLOCK_TICK_MS);
    return () => clearInterval(interval);
  }, [enabled, playing, read]);
  return useMemo(() => ({ ...time, position: () => read().currentTime }), [time, read]);
}

/**
 * The remote device's current track as a `TrackListItem`, so the same now-playing
 * UI can render local and remote playback without branching.
 */
export function activityTrack(
  activity: PlaybackActivity | null | undefined,
): TrackListItem | null {
  if (!activity) return null;
  return {
    id: activity.track_id,
    title: activity.title,
    artist: activity.artist,
    album_id: activity.album_id,
    album_title: activity.album,
    cover_url: activity.cover_url,
    duration_ms: (activity.duration_sec ?? 0) * 1000,
  };
}

export interface UseRemotePlaybackCommandsOptions {
  /** Device being controlled, or null when playing locally. */
  targetDeviceId: string | null;
  /** This device's id, echoed back in the result of a failed send. */
  sourceDeviceId: string | null;
  /** Latest heartbeat from the target; drives volume/mute reconciliation. */
  targetActivity: PlaybackActivity | null | undefined;
  /** Seed for the controlled state before any target is picked. */
  initialState: ControlledPlaybackState;
  targetQueue?: PlaybackQueueSnapshot | null;
}

export interface UseRemotePlaybackCommandsReturn {
  controlled: ControlledPlaybackState;
  commandPending: boolean;
  lastCommandResult: RemotePlaybackCommandResult | null;
  sendCommand: (
    action: RemotePlaybackCommandAction,
    args?: Record<string, unknown>,
  ) => Promise<RemotePlaybackCommandResult>;
  /**
   * Reseed the controlled state and clear the last result. Call when switching
   * targets — the new device's volume and mute have nothing to do with the old
   * one's, and a stale error banner from the previous session is misleading.
   */
  seedControlled: (seed: ControlledPlaybackState) => void;
}

/**
 * Command dispatch and optimistic controlled state for a remote target.
 *
 * The pending count is a counter rather than a boolean because commands
 * overlap — holding a volume key fires several, and a boolean would clear the
 * spinner when the first one lands rather than the last.
 */
export function useRemotePlaybackCommands({
  targetDeviceId,
  sourceDeviceId,
  targetActivity,
  targetQueue,
  initialState,
}: UseRemotePlaybackCommandsOptions): UseRemotePlaybackCommandsReturn {
  const [controlled, setControlled] = useState<ControlledPlaybackState>(
    () => initialState,
  );
  const [pendingCommandCount, setPendingCommandCount] = useState(0);
  const [lastCommandResult, setLastCommandResult] =
    useState<RemotePlaybackCommandResult | null>(null);

  // A queued volume change may still be sent to the old device on cleanup.
  // Its reply must not apply to a later selection, even of the same device.
  const selection = useMemo(() => ({ sourceDeviceId, targetDeviceId }), [sourceDeviceId, targetDeviceId]);
  const active = useRef(selection);
  useLayoutEffect(() => {
    if (active.current === selection) return;
    active.current = selection;
    setPendingCommandCount(0);
    setLastCommandResult(null);
  }, [selection]);

  const activityVolume = targetActivity?.volume;
  const activityMuted = targetActivity?.muted;
  const queueShuffle = targetQueue?.shuffle;
  const queueRepeat = targetQueue?.repeat;

  // Reconcile controls with the target’s activity and actual queue order.
  useEffect(() => {
    if (!targetActivity) return;
    // Playback activity is an external device snapshot; controlled state must
    // reconcile when its reported volume or mute value changes.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    setControlled((current) => ({
      ...current,
      volume:
        typeof activityVolume === "number"
          ? clampVolume(activityVolume)
          : current.volume,
      muted: typeof activityMuted === "boolean" ? activityMuted : current.muted,
      shuffle: queueShuffle ?? current.shuffle,
      repeat: queueRepeat ?? current.repeat,
    }));
    // `targetActivity` itself is a fresh object on every heartbeat; depending
    // on it would re-run this on each poll even when nothing changed.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activityVolume, activityMuted, queueShuffle, queueRepeat, targetDeviceId]);

  const seedControlled = useCallback((seed: ControlledPlaybackState) => {
    setControlled(seed);
    setLastCommandResult(null);
  }, []);

  const sendCommand = useCallback<
    UseRemotePlaybackCommandsReturn["sendCommand"]
  >(
    async (action, args = {}) => {
      const { sourceDeviceId, targetDeviceId } = selection;
      if (!targetDeviceId) {
        const result: RemotePlaybackCommandResult = {
          commandId: "",
          sourceDeviceId: sourceDeviceId ?? "",
          targetDeviceId: "",
          status: "disconnected",
          error: "no remote playback device selected",
        };
        if (active.current === selection) setLastCommandResult(result);
        return result;
      }
      if (active.current === selection) setPendingCommandCount((count) => count + 1);
      try {
        const result = await sendRemotePlaybackCommand(
          targetDeviceId,
          action,
          args,
        );
        if (active.current !== selection) return result;
        if (result.status === "applied") {
          setControlled((current) =>
            optimisticControlledState(current, action, args),
          );
        }
        setLastCommandResult(result);
        return result;
      } finally {
        if (active.current === selection) setPendingCommandCount((count) => count - 1);
      }
    },
    [selection],
  );

  return {
    controlled,
    commandPending: pendingCommandCount > 0,
    lastCommandResult,
    sendCommand,
    seedControlled,
  };
}

/** Seed for {@link useRemotePlaybackCommands.seedControlled} when picking a target. */
export function controlledStateForDevice(
  device: PlaybackDevice | null | undefined,
  fallback: Pick<PlayerState, "volume" | "muted" | "shuffle" | "repeat">,
): ControlledPlaybackState {
  const activity = device?.activity;
  return {
    volume:
      typeof activity?.volume === "number"
        ? clampVolume(activity.volume)
        : fallback.volume,
    muted:
      typeof activity?.muted === "boolean" ? activity.muted : fallback.muted,
    shuffle: device?.queue?.shuffle ?? fallback.shuffle,
    repeat: device?.queue?.repeat ?? fallback.repeat,
  };
}

/** Present the selected device's state without modifying the local audio player. */
export function remotePlayerState(
  device: PlaybackDevice,
  controlled: ControlledPlaybackState,
): PlayerState {
  const snapshot = device.queue;
  const current = snapshot
    ? snapshot.tracks[snapshot.index] ?? null
    : activityTrack(device.activity);
  return {
    ...controlled,
    current,
    queue: snapshot?.tracks ?? (current ? [current] : []),
    index: snapshot?.index ?? 0,
    isPlaying: !!device.activity?.is_playing,
    // A failure is reported where it happened, not on the controlling device.
    playbackError: null,
  };
}

/**
 * Why the last command to a remote device failed, for an error banner or
 * tooltip; null when it was applied (or nothing has been sent).
 */
export function remoteCommandError(
  result: RemotePlaybackCommandResult | null | undefined,
): string | null {
  if (!result || result.status === "applied") return null;
  return result.error || `Command ${result.status}`;
}

/** Accessible name of the button that opens the playback device picker. */
export function playbackDeviceButtonLabel(
  targetDevice: Pick<PlaybackDevice, "deviceName"> | null | undefined,
): string {
  return targetDevice
    ? `Playback device: ${targetDevice.deviceName}`
    : "Choose playback device";
}

/** What a device row in the picker says about the device, and whether it is playing. */
export function playbackDeviceStatus(
  device: Pick<PlaybackDevice, "activity">,
): { label: string; playing: boolean } {
  // A heartbeat can carry no title (e.g. a track that is still loading);
  // "Playing · " with nothing after it reads as broken.
  const title = displayText(device.activity?.title);
  if (!title) return { label: "Online · Nothing playing", playing: false };
  const playing = !!device.activity?.is_playing;
  return { label: `${playing ? "Playing" : "Paused"} · ${title}`, playing };
}

export type PlaybackDeviceKind = "tablet" | "phone" | "web" | "desktop";

/**
 * The kind of device behind a published device name, for picking its icon. The
 * apps report "iPhone", "iPad", "Mobile" or "Desktop", browsers "Safari on
 * iPhone" or "Chrome on Windows" ("Web" before that).
 */
export function playbackDeviceKind(deviceName: string): PlaybackDeviceKind {
  if (/ipad|tablet/i.test(deviceName)) return "tablet";
  if (/iphone|android|mobile|phone/i.test(deviceName)) return "phone";
  if (/web|browser| on /i.test(deviceName)) return "web";
  return "desktop";
}
