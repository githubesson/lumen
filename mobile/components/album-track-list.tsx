import type { ComponentPropsWithRef } from "react";
import { ScrollView, View } from "react-native";
import type { TrackListItem } from "@music-library/core";
import { useTheme } from "../theme/theme";
import { TRACK_FLASH_LIST_PERFORMANCE_PROPS } from "./list-performance";

// Keep FlashList's row container below the album header as a native view.
// Otherwise flattening can move its absolutely positioned rows into a
// different coordinate space. See Shopify/flash-list#2400.
function AlbumScrollView({ children, ...props }: ComponentPropsWithRef<typeof ScrollView>) {
  return (
    <ScrollView {...props}>
      <View collapsableChildren={false}>{children}</View>
    </ScrollView>
  );
}

// Album rows are exactly one swipe slot high, including rows with a feature
// credit. A recycled cell can take its final position before remeasurement.
function AlbumTrackCell({
  index,
  style,
  ...props
}: ComponentPropsWithRef<typeof View> & { index: number }) {
  const { height } = useTheme().row;
  return <View {...props} collapsable={false} style={[style, { top: index * height, height }]} />;
}

export const ALBUM_TRACK_LIST_PROPS = {
  ...TRACK_FLASH_LIST_PERFORMANCE_PROPS,
  renderScrollComponent: AlbumScrollView,
  CellRendererComponent: AlbumTrackCell,
  // Two appearances of the same recording need separate recycler slots.
  keyExtractor: (track: TrackListItem, index: number) => `${track.id}:${index}`,
};
