import { streamUrl } from "@music-library/core";
import { useAudioPlayer, useAudioPlayerStatus } from "expo-audio";
import * as Haptics from "expo-haptics";
import { useCallback, useEffect, useRef, useState, type ComponentProps } from "react";
import { Alert } from "react-native";
import { downloadStore } from "../../lib/downloads/download-store";
import { offlineStore } from "../../lib/offline-mode";
import { SnippetPanel } from "./snippet-panel";

type Selection = Omit<ComponentProps<typeof SnippetPanel>, "currentSec" | "playing" | "onTogglePreview">;

// Do not even allocate a native player until the listener asks for a preview.
// Only this subtree observes the 100 ms position updates.
export function SnippetPreview({ trackId, ...selection }: Selection & { trackId: string }) {
  const [source, setSource] = useState<{ uri: string; local: boolean }>();
  const stop = useCallback(() => setSource(undefined), []);
  useEffect(() => {
    if (!source || source.local) return;
    const stopOffline = () => {
      if (offlineStore.isOffline()) stop();
    };
    stopOffline();
    return offlineStore.subscribe(stopOffline);
  }, [source, stop]);

  if (source) {
    return <LoadedPreview selection={selection} uri={source.uri} onStop={stop} />;
  }
  return <SnippetPanel {...selection} playing={false} currentSec={selection.startSec} onTogglePreview={() => {
    if (selection.durationSec <= 0) return;
    const local = downloadStore.uriFor(trackId);
    if (!local && offlineStore.isOffline()) {
      Alert.alert("Preview unavailable", "Download this track to preview it offline.");
      return;
    }
    void Haptics.selectionAsync();
    setSource({ uri: local ?? streamUrl(trackId), local: !!local });
  }} />;
}

function LoadedPreview({ selection, uri, onStop }: {
  selection: Selection;
  uri: string;
  onStop: () => void;
}) {
  const { startSec, endSec } = selection;
  const player = useAudioPlayer({ uri }, { updateInterval: 100 });
  const status = useAudioPlayerStatus(player);
  const started = useRef(false);
  const seeking = useRef(true);

  useEffect(() => {
    if (!status.isLoaded) return;
    let active = true;
    seeking.current = true;
    const seek = async () => {
      try {
        await player.seekTo(startSec);
        if (!active) return;
        player.play();
        started.current = true;
        seeking.current = false;
      } catch {
        if (!active) return;
        Alert.alert("Couldn't preview snippet", "Please try again.");
        onStop();
      }
    };
    // Seek immediately on first play. Collapse a drag into one trailing seek.
    const timer = setTimeout(() => void seek(), started.current ? 100 : 0);
    return () => {
      active = false;
      clearTimeout(timer);
    };
  }, [onStop, player, startSec, status.isLoaded]);

  useEffect(() => {
    if (status.playbackState === "error" || status.didJustFinish ||
        (!seeking.current && status.playing && status.currentTime >= endSec)) {
      onStop();
    }
  }, [endSec, onStop, status.currentTime, status.didJustFinish, status.playbackState, status.playing]);

  return <SnippetPanel {...selection} playing currentSec={status.playing ? status.currentTime : startSec}
    onTogglePreview={onStop} />;
}
