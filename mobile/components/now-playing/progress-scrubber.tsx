import { useEffect, useRef, useState } from "react";
import {
  StyleSheet,
  Text,
  View,
  type StyleProp,
  type ViewStyle,
} from "react-native";
import Slider from "@react-native-community/slider";
import type { TimeState } from "@music-library/core";
import { formatDurationSec } from "../../lib/format";
import { useTheme } from "../../theme/theme";

/** The shared clock owns playback time. A gesture overrides it until seek confirmation. */
export function ProgressScrubber({
  time,
  onSeek,
  style,
}: {
  time: TimeState;
  /** Receives the committed position in seconds after a drag ends. */
  onSeek: (seconds: number) => void;
  style?: StyleProp<ViewStyle>;
}) {
  const theme = useTheme();
  const dragging = useRef(false);
  const [preview, setPreview] = useState<number | null>(null);
  const [pending, setPending] = useState<{ from: number; to: number } | null>(null);
  // A remote seek can land after release. Drop the override on the next
  // report, or after a short timeout if the device rejected the command.
  const committed = pending?.from === time.currentTime ? pending.to : null;
  if (pending && pending.from !== time.currentTime) setPending(null);
  useEffect(() => {
    if (!pending) return;
    const timer = setTimeout(() => setPending(null), 1500);
    return () => clearTimeout(timer);
  }, [pending]);
  const displayTime = preview ?? committed ?? time.currentTime;
  const progress = time.duration > 0 ? Math.min(1, displayTime / time.duration) : 0;
  const remaining = Math.max(0, time.duration - displayTime);
  const commitSeek = (value: number) => {
    dragging.current = false;
    setPreview(null);
    if (time.duration <= 0) return;
    const to = value * time.duration;
    setPending({ from: time.currentTime, to });
    onSeek(to);
  };

  return (
    <View style={[styles.container, style]}>
      <Slider
        accessibilityLabel="Playback position"
        accessibilityValue={{ text: `${formatDurationSec(displayTime)} of ${formatDurationSec(time.duration)}` }}
        disabled={time.duration <= 0}
        style={{ height: 44 }}
        value={progress}
        minimumValue={0}
        maximumValue={1}
        onSlidingStart={() => {
          dragging.current = true;
          setPreview(displayTime);
        }}
        onValueChange={(value) => {
          // Native accessibility adjustments can emit value changes without
          // touch-start/end events. Commit those changes immediately.
          if (dragging.current) setPreview(value * time.duration);
          else commitSeek(value);
        }}
        onSlidingComplete={commitSeek}
        minimumTrackTintColor={theme.color.overlayStrong}
        maximumTrackTintColor={theme.color.overlayMuted}
        thumbTintColor="transparent"
      />
      <View style={styles.timesRow}>
        <Text style={[styles.timeText, { color: theme.color.fgMuted }]}>
          {formatDurationSec(displayTime)}
        </Text>
        <Text style={[styles.timeText, { color: theme.color.fgMuted }]}>
          {"-" + formatDurationSec(remaining)}
        </Text>
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  container: {
    width: "100%",
  },
  timesRow: {
    flexDirection: "row",
    justifyContent: "space-between",
    marginTop: 2,
  },
  timeText: {
    fontSize: 12,
    fontVariant: ["tabular-nums"],
  },
});
