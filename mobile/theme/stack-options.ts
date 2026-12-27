import type { ComponentProps } from "react";
import type { ColorValue } from "react-native";
import type { Stack } from "expo-router";

/** The object form of `Stack`'s `screenOptions` prop (excludes the callback
 *  form). Derived from the component so it tracks expo-router's own stack
 *  options now that the router no longer depends on react-navigation. */
type StackNavigationOptions = Exclude<
  NonNullable<ComponentProps<typeof Stack>["screenOptions"]>,
  (...args: never) => unknown
>;

/** Shared transparent stack headers use the navigation ThemeProvider's title color. */
export const stackScreenOptions = ({
  theme,
}: {
  theme: { colors: { text: ColorValue } };
}): StackNavigationOptions => ({
  headerTransparent: true,
  headerShadowVisible: true,
  headerLargeTitleShadowVisible: true,
  headerTitleStyle: { color: theme.colors.text },
  headerLargeStyle: { backgroundColor: "transparent" },
  headerStyle: { backgroundColor: "transparent" },
  headerLargeTitle: true,
  // `"none"` keeps the header chrome from adding a visible blur at rest;
  // iOS still paints the scroll-on shadow when content goes under.
  headerBlurEffect: "none",
  headerBackButtonDisplayMode: "minimal",
  contentStyle: { backgroundColor: "transparent" },
});
