import { type ReactNode } from "react";
import { Text } from "react-native";
import { useTheme } from "../theme/theme";

/** Muted caption above section titles and feature cards (home shelves). */
export function Eyebrow({ children }: { children: ReactNode }) {
  const theme = useTheme();
  return (
    <Text style={{ color: theme.color.fgMuted, fontSize: 13 }}>
      {children}
    </Text>
  );
}
