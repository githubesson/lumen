import { requireOptionalNativeModule } from "expo-modules-core";
import { Platform } from "react-native";

declare const require: (id: string) => unknown;

export type SwiftUIComponents = typeof import("@expo/ui/swift-ui");

let cachedSwiftUI: SwiftUIComponents | null | undefined;

export function getOptionalSwiftUI(): SwiftUIComponents | null {
  if (cachedSwiftUI !== undefined) return cachedSwiftUI;

  // Android registers ExpoUI for Compose, without SwiftUI menu views.
  if (Platform.OS !== "ios" || !requireOptionalNativeModule("ExpoUI")) {
    cachedSwiftUI = null;
    return cachedSwiftUI;
  }

  try {
    cachedSwiftUI = require("@expo/ui/swift-ui") as SwiftUIComponents;
  } catch (error) {
    console.warn(
      `ExpoUI is not available in this iOS binary. Rebuild the native app to enable Liquid Glass menus. ${
        error instanceof Error ? error.message : String(error)
      }`,
    );
    cachedSwiftUI = null;
  }

  return cachedSwiftUI;
}

const modifier = (type: string, params: Record<string, unknown> = {}) => ({
  $type: type,
  ...params,
});

export const swiftAccessibilityLabel = (label: string) =>
  modifier("accessibilityLabel", { label });

export const swiftButtonStyle = (
  style: "automatic" | "bordered" | "borderedProminent" | "borderless" | "glass" | "glassProminent" | "plain",
) => modifier("buttonStyle", { style });

export const swiftControlSize = (
  size: "mini" | "small" | "regular" | "large" | "extraLarge",
) => modifier("controlSize", { size });

export const swiftDisabled = (disabled = true) =>
  modifier("disabled", { disabled });

export const swiftFrame = (params: {
  width?: number;
  height?: number;
  minWidth?: number;
  maxWidth?: number;
  minHeight?: number;
  maxHeight?: number;
}) => modifier("frame", params);

export const swiftLabelStyle = (
  style: "automatic" | "iconOnly" | "titleAndIcon" | "titleOnly",
) => modifier("labelStyle", { style });

export const swiftOnAppear = (handler: () => void) =>
  modifier("onAppear", { eventListener: handler });

export const swiftOnDisappear = (handler: () => void) =>
  modifier("onDisappear", { eventListener: handler });
