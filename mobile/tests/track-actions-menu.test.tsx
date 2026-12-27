import type { HostProps } from "@expo/ui/swift-ui";
import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { expect, it, vi } from "vitest";
import { TrackActionsContextMenu } from "../components/track-actions-menu";

const hostStyle = vi.hoisted(() => vi.fn());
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
    getOptionalSwiftUI: () => ({ Host, ContextMenu, Group: content, RNHostView: content }),
    swiftOnAppear: vi.fn(),
    swiftOnDisappear: vi.fn(),
  };
});
vi.mock("react-native", () => ({
  StyleSheet: { create: (styles: unknown) => styles },
  View: ({ children }: { children: ReactNode }) => <div>{children}</div>,
}));
vi.mock("expo-router", () => ({ useRouter: vi.fn(), useNavigationContainerRef: vi.fn() }));
vi.mock("expo-file-system", () => ({}));
vi.mock("expo-haptics", () => ({}));
vi.mock("expo-symbols", () => ({}));
vi.mock("@music-library/core", () => ({ useAuth: () => ({}), trackActions: () => ({}) }));
vi.mock("../components/adaptive-glass", () => ({ AdaptiveGlass: () => null }));
vi.mock("../components/track-menu-preview", () => ({ TrackMenuPreview: () => null }));
vi.mock("../context/favorites", () => ({ useFavorite: () => false, useFavoriteActions: () => ({}) }));
vi.mock("../context/player", () => ({
  useCanPlayNext: () => false,
  usePlayNext: vi.fn(),
  usePlayTrack: vi.fn(),
}));
vi.mock("../lib/offline-mode", () => ({ useTrackUnavailableOffline: () => false }));
vi.mock("../theme/theme", () => ({
  useTheme: () => ({ scheme: "dark", color: { bg: "black" }, row: { height: 56 } }),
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
