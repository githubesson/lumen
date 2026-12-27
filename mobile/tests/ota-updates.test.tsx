import { act, type ReactNode } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { OtaUpdateRows } from "../components/ota-updates";
import { mountHeadless } from "./fixtures/headless-root";

const h = vi.hoisted(() => ({
  text: [] as string[],
  expand: undefined as (() => void) | undefined,
  checkError: undefined as Error | undefined,
}));
vi.mock("expo-constants", () => ({ default: { expoConfig: { version: "1.0" } } }));
vi.mock("expo-updates", () => ({
  isEnabled: true,
  useUpdates: () => ({
    currentlyRunning: { isEmbeddedLaunch: true },
    lastCheckForUpdateTimeSinceRestart: new Date("2026-02-01T10:00:00Z"),
    checkError: h.checkError,
  }),
}));
vi.mock("expo-symbols", () => ({ SymbolView: () => null }));
vi.mock("expo-haptics", () => ({ selectionAsync: vi.fn() }));
vi.mock("../components/settings/settings-card", () => ({ SETTINGS_INSET: 10 }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ color: {} }) }));
vi.mock("react-native", () => ({
  StyleSheet: { create: (styles: unknown) => styles },
  View: ({ children }: { children?: ReactNode }) => children,
  Text: ({ children }: { children: string }) => { h.text.push(children); return null; },
  Pressable: ({ children, accessibilityLabel, onPress }: {
    children: ReactNode; accessibilityLabel?: string; onPress: () => void;
  }) => {
    if (accessibilityLabel) h.expand = onPress;
    return children;
  },
}));

afterEach(() => vi.unstubAllGlobals());

it.each([true, false])("only shows a check time after a successful update check (failed = %s)", async (failed) => {
  h.checkError = failed ? new Error("No connection") : undefined;
  const unmount = await mountHeadless(<OtaUpdateRows />);
  h.text = [];
  await act(async () => h.expand!());
  await unmount();
  if (failed) {
    expect(h.text).toContain("No connection");
    expect(h.text.join(" ")).not.toContain("Up to date");
  } else {
    expect(h.text.join(" ")).toContain("Up to date — checked");
  }
});
