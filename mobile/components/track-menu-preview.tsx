import { StyleSheet, Text, View, useWindowDimensions } from "react-native";
import type { TrackListItem } from "@music-library/core";
import { CoverArt } from "./cover-art";
import { DOCK, useDockColors } from "./dock/dock-context";
import { DockSurface } from "./dock/dock-surface";
import { formatDurationMs } from "../lib/format";
import type { TrackRowPresentation } from "../lib/use-track-row-presentation";

/** Keeps the pill phone-sized on iPad instead of spanning the screen. */
const PREVIEW_MAX_WIDTH = 480;
const COVER_SIZE = 36;

/**
 * What press-and-hold lifts above the track menu: the track on the dock's
 * own glass pill, sized like the phone mini-player. Only a press that is
 * held or an open menu mounts the artwork, text and glass.
 *
 * The root view must stay the same view for the row's life: SwiftUI hosts
 * that exact view in the preview, so a swapped-in root never shows.
 */
export function TrackMenuPreview({
  track,
  presentation,
  active,
}: {
  track: TrackListItem;
  presentation: TrackRowPresentation;
  active: boolean;
}) {
  const { width } = useWindowDimensions();
  const size = {
    width: Math.min(width - DOCK.phoneMiniMargin * 2, PREVIEW_MAX_WIDTH),
    height: DOCK.miniHeight,
  };
  return (
    <View
      collapsable={false}
      pointerEvents="none"
      style={size}
    >
      {active ? <PreviewContent track={track} presentation={presentation} /> : null}
    </View>
  );
}

function PreviewContent({
  track,
  presentation,
}: {
  track: TrackListItem;
  presentation: TrackRowPresentation;
}) {
  const colors = useDockColors();
  return (
    <View style={[styles.pill, { borderColor: colors.border }]}>
      <DockSurface />
      <View style={[styles.row, presentation.dimmed && styles.dimmed]}>
        <CoverArt track={track} size={COVER_SIZE} transitionMs={0} />
        <View style={styles.meta}>
          <Text
            numberOfLines={1}
            style={{ fontSize: 15, fontWeight: "600", color: colors.active }}
          >
            {presentation.title}
          </Text>
          {presentation.subtitle ? (
            <Text numberOfLines={1} style={{ fontSize: 13, color: colors.muted }}>
              {presentation.subtitle}
            </Text>
          ) : null}
        </View>
        <Text style={{ fontSize: 13, color: colors.muted }}>
          {formatDurationMs(track.duration_ms)}
        </Text>
      </View>
    </View>
  );
}

const styles = StyleSheet.create({
  pill: {
    flex: 1,
    borderRadius: DOCK.miniHeight / 2,
    borderCurve: "continuous",
    overflow: "hidden",
    borderWidth: StyleSheet.hairlineWidth,
  },
  row: {
    flex: 1,
    flexDirection: "row",
    alignItems: "center",
    gap: 8,
    paddingLeft: 12,
    paddingRight: 18,
  },
  // Fades the content only: alpha on the glass or its ancestors drops the
  // effect for good (see DockSurface).
  dimmed: {
    opacity: 0.4,
  },
  meta: {
    flex: 1,
    minWidth: 0,
    paddingHorizontal: 2,
  },
});
