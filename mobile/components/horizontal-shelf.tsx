import type { ReactElement } from "react";
import { FlatList, View, type StyleProp, type ViewStyle } from "react-native";
import { useTheme } from "../theme/theme";

/** Fixed-width tiles keep a long discography cheap to lay out and scroll. */
export function HorizontalShelf<T extends { id: string }>({
  style,
  inset = 0,
  data,
  tileWidth,
  renderTile,
}: {
  style?: StyleProp<ViewStyle>;
  /** Extra room before and after the shelf for a centred iPad column. */
  inset?: number;
  data: readonly T[];
  tileWidth: number;
  renderTile: (item: T, index: number) => ReactElement;
}) {
  const theme = useTheme();
  const gap = theme.space.md;
  const padding = theme.space.lg + inset;
  return (
    <FlatList
      horizontal
      showsHorizontalScrollIndicator={false}
      data={data}
      keyExtractor={(item) => item.id}
      renderItem={({ item, index }) => renderTile(item, index)}
      initialNumToRender={4}
      maxToRenderPerBatch={3}
      windowSize={2}
      getItemLayout={(_, index) => ({
        index,
        length: tileWidth,
        offset: padding + index * (tileWidth + gap),
      })}
      ItemSeparatorComponent={() => <View style={{ width: gap }} />}
      contentContainerStyle={{ paddingHorizontal: padding }}
      style={style}
    />
  );
}
