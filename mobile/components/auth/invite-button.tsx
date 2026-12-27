import { Pressable, Text } from "react-native";
import { useRouter } from "expo-router";
import * as Haptics from "expo-haptics";
import { useTheme } from "../../theme/theme";

export function InviteButton({ compact = false }: { compact?: boolean }) {
  const router = useRouter();
  const theme = useTheme();
  return (
    <Pressable
      onPress={() => {
        void Haptics.selectionAsync();
        router.push("/(auth)/register");
      }}
      accessibilityRole="button"
      accessibilityLabel="Create an account with an invite"
      style={({ pressed }) => ({
        alignItems: "center",
        marginTop: compact ? 0 : theme.space.xs,
        paddingVertical: compact ? 8 : theme.space.md,
        opacity: pressed ? 0.6 : 1,
      })}
    >
      <Text style={{ color: theme.color.fgSubtle, fontSize: 15 }}>
        I have an invite
      </Text>
    </Pressable>
  );
}
