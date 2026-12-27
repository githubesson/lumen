import { useCallback } from "react";
import * as Haptics from "expo-haptics";
import type { TrackListItem } from "@music-library/core";
import {
  startListPlayback,
  startShuffledListPlayback,
} from "@music-library/core/player/play-list";
import { usePlayerPlayback, usePlayTrack } from "../context/player";
import { listPlaybackQueue } from "./use-play-queue";

/** Resolve which tracks can start at press time, as offline state may change. */
export function useListPlaybackActions(tracks: readonly TrackListItem[]) {
  const play = usePlayTrack();
  const { shuffle } = usePlayerPlayback();
  const onPlay = useCallback(() => {
    const startable = listPlaybackQueue(tracks);
    if (startable.length === 0) return;
    void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Medium);
    startListPlayback(play, startable, shuffle);
  }, [play, shuffle, tracks]);
  const onShuffle = useCallback(() => {
    const startable = listPlaybackQueue(tracks);
    if (startable.length === 0) return;
    void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Medium);
    startShuffledListPlayback(play, startable);
  }, [play, tracks]);

  return { onPlay, onShuffle };
}
