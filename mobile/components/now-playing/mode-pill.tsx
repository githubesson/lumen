import { Pressable, StyleSheet } from "react-native";
import { SymbolView, type SymbolViewProps } from "expo-symbols";
import { AdaptiveGlass } from "../adaptive-glass";
import { useTheme } from "../../theme/theme";

export function ModePill({
  icon,
  selected,
  accessibilityLabel,
  onPress,
}: {
  icon: SymbolViewProps["name"];
  selected: boolean;
  accessibilityLabel: string;
  onPress: () => void;
}) {
  const theme = useTheme();
  const backgroundColor = selected
    ? theme.color.controlSelectedBg
    : theme.scheme === "dark"
      ? "rgba(255,255,255,0.10)"
      : "transparent";

  return (
    <AdaptiveGlass style={styles.shell} interactive>
      <Pressable
        onPress={onPress}
        accessibilityRole="button"
        accessibilityLabel={accessibilityLabel}
        accessibilityState={{ selected }}
        style={({ pressed }) => [
          styles.inner,
          { backgroundColor, opacity: pressed ? 0.6 : 1 },
        ]}
      >
        <SymbolView
          name={icon}
          size={20}
          weight="regular"
          tintColor={selected ? theme.color.onControlSelected : theme.color.fgSubtle}
        />
      </Pressable>
    </AdaptiveGlass>
  );
}

const styles = StyleSheet.create({
  shell: {
    flex: 0,
    width: 44,
    height: 44,
    borderRadius: 22,
    overflow: "hidden",
  },
  inner: {
    flex: 1,
    alignItems: "center",
    justifyContent: "center",
  },
});
