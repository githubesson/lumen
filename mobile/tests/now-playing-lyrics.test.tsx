import { act, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import NowPlayingScreen from "../app/now-playing";
import { PadMiniPlayer } from "../components/dock/dock-mini-player";
import { mountHeadless, until } from "./fixtures/headless-root";

type Selector = {
  onTargetChange: (language: string) => void;
  onAction: () => void;
  error: string | null;
  busy: boolean;
  actionLabel: string;
};
type Controls = { queueOpen: boolean; lyricsOpen: boolean; onToggleLyricsOpen: () => void };
type Button = { accessibilityLabel: string; onPress: () => void };
const h = vi.hoisted(() => ({
  params: {} as Record<string, string>,
  push: vi.fn(),
  buttons: {} as Record<string, () => void>,
  controls: undefined as Controls | undefined,
  selector: undefined as Selector | undefined,
  firstTrack: "first",
  switchTrack: undefined as ((id: string) => void) | undefined,
  translate: vi.fn(),
}));
function button({ accessibilityLabel, onPress }: Button) {
  h.buttons[accessibilityLabel] = onPress;
  return null;
}
function box({ children }: { children?: ReactNode }) { return children; }

vi.mock("react-native", () => ({
  View: box, ScrollView: box, Text: () => null, Pressable: button,
  Platform: { Version: "18.0" },
  StyleSheet: { create: (styles: unknown) => styles },
  useWindowDimensions: () => ({ width: 1200, height: 900 }),
}));
vi.mock("react-native-reanimated", () => ({
  default: { View: box, Text: () => null },
  useAnimatedStyle: () => ({}), useSharedValue: () => ({ set: vi.fn() }),
  withSpring: vi.fn(), withTiming: vi.fn(), ReduceMotion: {}, Easing: { bezier: vi.fn() },
  FadeIn: { duration: vi.fn() }, FadeOut: { duration: vi.fn() },
}));
vi.mock("react-native-safe-area-context", () => ({ useSafeAreaInsets: () => ({ bottom: 0 }) }));
vi.mock("expo-haptics", () => ({ selectionAsync: vi.fn() }));
vi.mock("expo-router", () => ({ useRouter: () => ({ push: h.push }), useLocalSearchParams: () => h.params }));
vi.mock("expo-symbols", () => ({ SymbolView: () => null }));
vi.mock("expo-translate-text", () => ({ onTranslateTask: h.translate }));
vi.mock("@shopify/flash-list", () => ({}));
vi.mock("@tanstack/react-query", () => ({ useQuery: () => ({ data: { plainLyrics: "Sample line" } }) }));
vi.mock("../context/player", async () => {
  const { useState } = await import("react");
  return {
    useCurrentTrack() {
      const [id, setId] = useState(h.firstTrack);
      h.switchTrack = setId;
      return { id, title: "Test", artist: "Band" };
    },
    usePlaybackErrorMessage: () => null, useIsPlaying: () => true,
    usePlayerControls: () => ({}), usePlayerPlayback: () => ({ repeat: "off" }),
    usePlayerQueue: () => ({ queue: [], index: 0, progress: { upcoming: 0, offset: 0 } }),
  };
});
vi.mock("../context/favorites", () => ({ useFavorite: () => false, useFavoriteActions: () => ({}) }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ color: {}, space: { md: 12 } }) }));
vi.mock("../components/track-actions-menu", () => ({ TrackActionsMenuButton: () => null, useTrackActionModel: () => ({}) }));
vi.mock("../components/dock/dock-context", () => ({ DOCK: {}, useDockColors: () => ({}), useDockControls: () => ({}) }));
vi.mock("../components/dock/dock-surface", () => ({ DockSurface: () => null }));
vi.mock("../components/cover-art", () => ({ CoverArt: () => null }));
vi.mock("../lib/action-menu", () => ({}));
vi.mock("../components/now-playing/hero-meta", () => ({ HeroMeta: () => null, HERO_META_STAGE_HEIGHT: 50 }));
vi.mock("../components/now-playing/hero-artwork", () => ({ HeroArtwork: () => null }));
vi.mock("../components/now-playing/queue-section", () => ({ QueueSection: () => null }));
vi.mock("../components/now-playing/sheet-grabber", () => ({ SheetGrabber: () => null }));
vi.mock("../components/now-playing/glass-icon-button", () => ({ GlassIconButton: button }));
vi.mock("../components/now-playing/bottom-controls", () => ({
  NowPlayingBottomControls: (controls: Controls) => { h.controls = controls; return null; },
}));
vi.mock("../components/now-playing/lyrics-language-selector", async () => {
  const { useEffect } = await import("react");
  return {
    LyricsLanguageSelector(props: Selector) {
      useEffect(() => {
        h.selector = props;
        return () => { h.selector = undefined; };
      });
      return null;
    },
  };
});

let unmount: (() => Promise<void>) | undefined;
beforeEach(() => {
  vi.clearAllMocks();
  vi.stubEnv("EXPO_OS", "ios");
  vi.stubGlobal("__DEV__", false);
  h.params = {};
});
afterEach(async () => {
  await unmount?.();
  unmount = undefined;
  vi.useRealTimers();
  vi.unstubAllEnvs();
  vi.unstubAllGlobals();
});

it("opens the selected panel from the wide iPad dock", () => {
  vi.useFakeTimers();
  renderToStaticMarkup(<PadMiniPlayer />);
  for (const [label, expected] of [["Lyrics", "lyrics"], ["Queue", "queue"], ["Test by Band. Tap to open full player.", ""]] as const) {
    h.buttons[label]();
    vi.advanceTimersByTime(800);
    const route = h.push.mock.lastCall![0];
    h.params = route.params ?? {};
    renderToStaticMarkup(<NowPlayingScreen />);
    expect(h.controls).toMatchObject({ lyricsOpen: expected === "lyrics", queueOpen: expected === "queue" });
  }
});

it.each(["success", "failure"])("ignores an earlier translation's %s while translating the next song", async (result) => {
  h.firstTrack = "first-" + result;
  const first = Promise.withResolvers<{ translatedTexts: string[] }>();
  const next = Promise.withResolvers<{ translatedTexts: string[] }>();
  h.translate.mockReturnValueOnce(first.promise).mockReturnValueOnce(next.promise);
  unmount = await mountHeadless(<NowPlayingScreen />);
  await act(async () => h.controls!.onToggleLyricsOpen());
  const openSelector = () => act(async () => h.buttons["Lyrics translation languages"]());
  await openSelector();
  await act(async () => h.selector!.onTargetChange("fr"));
  await act(async () => h.selector!.onAction());
  await until(() => expect(h.translate).toHaveBeenCalledOnce());
  expect(h.selector!.busy).toBe(true);
  await act(async () => h.switchTrack!("next-" + result));
  await openSelector();
  expect(h.selector).toMatchObject({ busy: false, error: null });
  await act(async () => h.selector!.onAction());
  await until(() => expect(h.translate).toHaveBeenCalledTimes(2));
  await act(async () => {
    if (result === "success") first.resolve({ translatedTexts: ["Old translation"] });
    else first.reject(new Error("Earlier request failed"));
  });
  expect(h.selector).toMatchObject({ busy: true, error: null });
  await act(async () => next.resolve({ translatedTexts: ["New translation"] }));
  expect(h.selector).toBeUndefined();
  await openSelector();
  expect(h.selector).toMatchObject({ busy: false, error: null, actionLabel: "Hide translation" });
});
