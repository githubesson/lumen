import { useCallback, useEffect, useMemo, useRef } from "react";
import type { TrackListItem } from "../api";
import { playlistKey } from "../track";
import type {
  PlaybackDevice,
  RemotePlaybackCommandAction,
  RemotePlaybackCommandResult,
} from "./activity-sync";
import {
  clampVolume,
  fisherYatesWithAnchor,
  nextRepeatMode,
  type PlayerControls,
} from "./player-core";
import {
  buildRemoteQueue,
  compactRemoteTrack,
  type ControlledPlaybackState,
} from "./remote-control";

type SendRemoteCommand = (
  action: RemotePlaybackCommandAction,
  args?: Record<string, unknown>,
) => Promise<RemotePlaybackCommandResult>;

export interface RoutedPlayerControlsOptions {
  controls: PlayerControls;
  targetDevice: PlaybackDevice | null;
  controlled: ControlledPlaybackState;
  sendCommand: SendRemoteCommand;
  /** Platform policy and feedback, only applied when starting local playback. */
  canPlayLocally?: (track: TrackListItem) => boolean;
}

/**
 * Minimum gap between `set_volume` commands to a remote device. A slider drag
 * changes the volume on every pointer move; each one would otherwise be a
 * socket round trip and a pending-command tick on the controller.
 */
export const REMOTE_VOLUME_INTERVAL_MS = 80;

/**
 * `set_volume` for the selected device, at most once per
 * {@link REMOTE_VOLUME_INTERVAL_MS}. The newest value inside an interval
 * replaces older ones and is always sent when it ends, so a drag lands where
 * it was released. A value still waiting when the target changes (or the
 * player unmounts) is sent at once, to the device it was meant for.
 */
function useThrottledRemoteVolume(sendCommand: SendRemoteCommand) {
  const throttle = useRef<{
    lastSentAt: number;
    pending: number | null;
    timer: ReturnType<typeof setTimeout> | null;
  }>({ lastSentAt: -Infinity, pending: null, timer: null });

  useEffect(() => {
    const state = throttle.current;
    return () => {
      if (state.timer !== null) clearTimeout(state.timer);
      state.timer = null;
      state.lastSentAt = -Infinity;
      const pending = state.pending;
      state.pending = null;
      if (pending !== null) void sendCommand("set_volume", { volume: pending });
    };
  }, [sendCommand]);

  return useCallback(
    (volume: number) => {
      const state = throttle.current;
      const wait = REMOTE_VOLUME_INTERVAL_MS - (Date.now() - state.lastSentAt);
      if (wait <= 0 && state.timer === null) {
        state.lastSentAt = Date.now();
        void sendCommand("set_volume", { volume });
        return;
      }
      state.pending = volume;
      if (state.timer !== null) return;
      state.timer = setTimeout(() => {
        state.timer = null;
        const value = state.pending;
        state.pending = null;
        if (value === null) return;
        state.lastSentAt = Date.now();
        void sendCommand("set_volume", { volume: value });
      }, Math.max(0, wait));
    },
    [sendCommand],
  );
}

/** One control surface for local audio and a selected remote playback device. */
export function useRoutedPlayerControls({
  controls,
  targetDevice,
  controlled,
  sendCommand,
  canPlayLocally,
}: RoutedPlayerControlsOptions): PlayerControls {
  const remoteTarget = targetDevice !== null;
  const remotePlaying = targetDevice?.activity?.is_playing;
  const remoteQueue = targetDevice?.queue;
  const localPlay = controls.play;
  // The last pick for the selected device. One still waiting for its list is
  // dropped by whatever comes next: another pick, a transport command (it
  // would undo a pause), or selecting another device.
  const latestPick = useRef<object>(undefined);
  useEffect(() => () => { latestPick.current = undefined; }, [sendCommand]);
  const sendTransport = useCallback<SendRemoteCommand>(
    (...command) => {
      latestPick.current = undefined;
      return sendCommand(...command);
    },
    [sendCommand],
  );
  const play = useCallback<PlayerControls["play"]>(
    (track, queue, options) => {
      // No device can play these, and checking first keeps a platform's
      // offline feedback from misreporting why.
      if (track.unavailable) return false;
      if (!remoteTarget) {
        if (canPlayLocally && !canPlayLocally(track)) return false;
        return localPlay(track, queue, options);
      }
      // The device gets a window of the queue, so shuffle the whole list
      // first; the mode follows once the device has accepted the start.
      const { shuffle, radio, rest } = options ?? {};
      const send = (list: TrackListItem[] | undefined, selected = track) => {
        const source = shuffle && list ? fisherYatesWithAnchor(list, selected.id) : list;
        const nextQueue = buildRemoteQueue(selected, source);
        void sendCommand("play_track", {
          track: compactRemoteTrack(selected),
          queue: nextQueue.map(compactRemoteTrack),
          ...(radio && { radio: { seed: radio.seed, next_page: radio.nextPage, station: radio.station } }),
        }).then((result) => {
          if (result.status === "applied" && shuffle !== undefined) {
            void sendCommand("set_shuffle", { shuffle });
          }
        });
      };
      const pick = (latestPick.current = {});
      // Nothing can join the device's queue later: when its window would reach
      // past the tracks at hand, the list has to be complete first.
      const loaded = queue?.at(-1)?.id;
      if (rest && (shuffle || !loaded || buildRemoteQueue(track, queue).some((item) => item.id === loaded))) {
        void rest().then((list) => {
          if (latestPick.current !== pick) return;
          if (list.some((item) => item.id === track.id)) return send(list);
          // A download can replace the selected preview row before the full
          // playlist arrives. Anchor the device window on the playable copy.
          const key = playlistKey(track);
          const copy = list.find((item) => !item.unavailable && playlistKey(item) === key);
          if (copy) return send(list, copy);
          // If the row disappeared, keep the pick at its preview position
          // so the device still receives its neighbours for Next and Previous.
          const at = Math.max(0, queue?.findIndex((item) => item.id === track.id) ?? 0);
          send([...list.slice(0, at), track, ...list.slice(at)]);
        }, () => {
          if (latestPick.current === pick) send(queue);
        });
      } else {
        send(queue);
      }
    },
    [canPlayLocally, localPlay, sendCommand, remoteTarget],
  );
  const sendVolume = useThrottledRemoteVolume(sendCommand);
  // Local only: devices have no command to insert into their queue yet, so
  // apps hide Play Next while controlling one. Its own callback, so list
  // rows holding it only re-render when the target comes or goes.
  const localPlayNext = controls.playNext;
  const playNext = useCallback<PlayerControls["playNext"]>(
    (tracks) => (remoteTarget ? false : localPlayNext(tracks)),
    [localPlayNext, remoteTarget],
  );

  return useMemo<PlayerControls>(
    () => ({
      play,
      playNext,
      resume: () => {
        if (remoteTarget) void sendTransport("set_playing", { playing: true });
        else controls.resume();
      },
      pause: () => {
        if (remoteTarget) void sendTransport("set_playing", { playing: false });
        else controls.pause();
      },
      toggle: () => {
        if (remoteTarget)
          void sendTransport("set_playing", {
            playing: !remotePlaying,
          });
        else controls.toggle();
      },
      next: () => {
        if (remoteTarget) void sendTransport("next");
        else controls.next();
      },
      prev: () => {
        if (remoteTarget) void sendTransport("previous");
        else controls.prev();
      },
      jumpTo: (index) => {
        if (!remoteTarget) controls.jumpTo(index);
        // Jumps index the device's own queue snapshot. One without a snapshot
        // ignores them rather than have its queue replaced by what's shown.
        else if (remoteQueue?.tracks[index]) {
          void sendTransport("jump_to", {
            index: remoteQueue.offset + index,
            track_id: remoteQueue.tracks[index].id,
            queue_revision: remoteQueue.revision,
          });
        }
      },
      seek: (seconds) => {
        if (remoteTarget) void sendTransport("seek", { position_sec: seconds });
        else controls.seek(seconds);
      },
      setVolume: (volume) => {
        if (remoteTarget) sendVolume(clampVolume(volume));
        else controls.setVolume(volume);
      },
      setMuted: (muted) => {
        if (remoteTarget) void sendCommand("set_muted", { muted });
        else controls.setMuted(muted);
      },
      toggleMute: () => {
        if (remoteTarget)
          void sendCommand("set_muted", { muted: !controlled.muted });
        else controls.toggleMute();
      },
      setShuffle: (shuffle) => {
        if (remoteTarget) void sendCommand("set_shuffle", { shuffle });
        else controls.setShuffle(shuffle);
      },
      toggleShuffle: () => {
        if (remoteTarget)
          void sendCommand("set_shuffle", { shuffle: !controlled.shuffle });
        else controls.toggleShuffle();
      },
      setRepeat: (repeat) => {
        if (remoteTarget) void sendCommand("set_repeat", { repeat });
        else controls.setRepeat(repeat);
      },
      cycleRepeat: () => {
        if (remoteTarget)
          void sendCommand("set_repeat", {
            repeat: nextRepeatMode(controlled.repeat),
          });
        else controls.cycleRepeat();
      },
    }),
    [
      controls,
      controlled.muted,
      controlled.shuffle,
      controlled.repeat,
      play,
      playNext,
      sendCommand,
      sendTransport,
      sendVolume,
      remoteTarget,
      remotePlaying,
      remoteQueue,
    ],
  );
}
