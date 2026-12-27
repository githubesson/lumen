import type { HostProps } from "@expo/ui/swift-ui";
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { expect, it, vi } from "vitest";
import { TrackActionsContextMenu, TrackActionsMenuButton } from "../components/track-actions-menu";
import type { ActionMenuItem } from "../lib/action-menu";
import { ListRow } from "../components/list-row";

const hostStyle = vi.hoisted(() => vi.fn());
const h = vi.hoisted(() => ({
  hasSwift: true, show: vi.fn(), toggle: vi.fn(),
  press: () => {}, hold: () => {},
}));
vi.mock("../lib/action-menu", () => ({ showActionMenu: h.show }));
vi.mock("../components/optional-swift-ui", () => {
  const content = ({ children }: { children: ReactNode }) => children;
  const ContextMenu = Object.assign(content, {
    Items: () => null,
    Trigger: content,
    Preview: () => null,
  });
  const Host = ({ children, ignoreSafeArea, style }: HostProps) => {
    hostStyle(style);
    return <section data-ignore-safe-area={ignoreSafeArea}>{children}</section>;
  };
  return {
    getOptionalSwiftUI: () => h.hasSwift ? { Host, ContextMenu, Group: content, RNHostView: content } : null,
    swiftOnAppear: vi.fn(),
    swiftOnDisappear: vi.fn(),
  };
});
vi.mock("react-native", () => ({
  Pressable: ({ onPress, onLongPress }: Record<string, (event: unknown) => void>) => {
    const event = { nativeEvent: { target: 42 } };
    h.press = () => onPress(event);
    h.hold = () => onLongPress(event);
    return null;
  },
  Text: () => null,
  StyleSheet: { create: (styles: unknown) => styles },
  View: ({ children }: { children: ReactNode }) => <div>{children}</div>,
}));
vi.mock("expo-router", () => ({ useRouter: vi.fn(), useNavigationContainerRef: vi.fn() }));
vi.mock("expo-file-system", () => ({}));
vi.mock("expo-haptics", () => ({ selectionAsync: vi.fn(), impactAsync: vi.fn(), ImpactFeedbackStyle: { Light: "light" } }));
vi.mock("expo-symbols", () => ({}));
vi.mock("@music-library/core", () => ({ useAuth: () => ({}), trackActions: () => ({}) }));
vi.mock("../components/adaptive-glass", () => ({ AdaptiveGlass: () => null }));
vi.mock("../components/track-menu-preview", () => ({ TrackMenuPreview: () => null }));
vi.mock("../context/favorites", () => ({ useFavorite: () => false, useFavoriteActions: () => ({ toggle: h.toggle }) }));
vi.mock("../context/player", () => ({
  useCanPlayNext: () => false,
  usePlayNext: vi.fn(),
  usePlayTrack: vi.fn(),
}));
vi.mock("../lib/offline-mode", () => ({ useTrackUnavailableOffline: () => false }));
vi.mock("../theme/theme", () => ({
  useTheme: () => ({ scheme: "dark", color: { bg: "black" }, row: { height: 56 }, space: {} }),
}));

it("opts the track's SwiftUI menu trigger out of the navigation bar inset", () => {
  const track = { id: "t1", title: "Intro", duration_ms: 1000 };
  const html = renderToStaticMarkup(
    <TrackActionsContextMenu
      track={track}
      height={64}
      presentation={{
        title: track.title, artist: "", subtitle: "", dimmed: false, removed: false,
        accessibilityLabel: track.title, accessibilityHint: undefined,
      }}
      favorite={false}
      showPlayNext={false}
      toggleFav={vi.fn()}
      onPlayNext={vi.fn()}
    >
      <button>{track.title}</button>
    </TrackActionsContextMenu>,
  );
  expect(html).toContain('data-ignore-safe-area="container"');
  expect(hostStyle).toHaveBeenCalledWith(expect.arrayContaining([{ height: 64 }]));
  expect(html).toContain("<button>Intro</button>");
});

it("opens working actions from the button and row long press without ExpoUI", () => {
  h.hasSwift = false;
  const track = { id: "gone", title: "Removed", duration_ms: 10, unavailable: true };
  const onPress = vi.fn();
  const pickFavorite = () => {
    const items: ActionMenuItem[] = h.show.mock.lastCall![0].items;
    expect(items.find(({ label }) => label === "Play")?.disabled).toBe(true);
    expect(items.find(({ label }) => label === "Download file…")?.disabled).toBe(true);
    items.find(({ label }) => label === "Add to favorites")!.onPress();
  };
  try {
    renderToStaticMarkup(<TrackActionsMenuButton track={track} accessibilityLabel="More actions" />);
    h.press();
    pickFavorite();
    renderToStaticMarkup(
      <TrackActionsContextMenu
        track={track} height={56}
        presentation={{
          title: track.title, artist: "", subtitle: "", dimmed: true, removed: true,
          accessibilityLabel: track.title, accessibilityHint: "Press and hold for more actions.",
        }}
        favorite={false} showPlayNext={false} toggleFav={h.toggle} onPlayNext={vi.fn()}
      >
        <ListRow title={track.title} disabled onPress={onPress} />
      </TrackActionsContextMenu>,
    );
    h.hold();
    expect(h.show).toHaveBeenCalledTimes(2);
    pickFavorite();
    expect(h.toggle).toHaveBeenCalledTimes(2);
    expect(h.toggle).toHaveBeenLastCalledWith(track);
    expect(onPress).not.toHaveBeenCalled();
  } finally {
    h.hasSwift = true;
  }
});
