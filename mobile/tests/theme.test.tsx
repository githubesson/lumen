import { act } from "react";
import { expect, it, vi } from "vitest";
import { ThemeProvider, useThemeMode } from "../theme/theme";
import { mountHeadless } from "./fixtures/headless-root";

const h = vi.hoisted(() => ({ setItem: vi.fn(), setColorScheme: vi.fn() }));
vi.mock("react-native", () => ({
  Appearance: { setColorScheme: h.setColorScheme },
  useColorScheme: () => "light",
}));
vi.mock("@react-native-async-storage/async-storage", () => ({
  default: {
    getItem: async () => null,
    async setItem(key: string, value: string) {
      h.setItem(key, value);
      throw new Error("disk full");
    },
  },
}));

it("keeps the appearance for this session when saving fails", async () => {
  let choice!: ReturnType<typeof useThemeMode>;
  function Probe() {
    choice = useThemeMode();
    return null;
  }
  const unmount = await mountHeadless(<ThemeProvider><Probe /></ThemeProvider>);
  try {
    await act(async () => choice.setMode("dark"));
    expect(choice.mode).toBe("dark");
    expect(h.setColorScheme).toHaveBeenLastCalledWith("dark");
    expect(h.setItem).toHaveBeenCalledWith("mlib-theme-mode", "dark");
  } finally {
    await unmount();
    vi.unstubAllGlobals();
  }
});
