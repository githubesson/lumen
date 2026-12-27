import { act, useRef, useState, type ComponentProps, type ReactNode } from "react";
import { expect, it, vi } from "vitest";
import FavoritesScreen from "../app/(tabs)/(favorites)";
import type { FavoritesList } from "../components/favorites/favorites-list";
import type { FavoritesMode } from "../lib/favorites-header";
import { mountHeadless } from "./fixtures/headless-root";

const scrollToOffset = vi.fn();
let selectMode: (mode: FavoritesMode) => void;
let loadRecent: () => void;
let layoutScreen: () => void;
let favorites: ComponentProps<typeof FavoritesList>;
let recent: ComponentProps<typeof FavoritesList>;

vi.mock("react-native", () => ({
  View: ({ children, onLayout }: {
    children: ReactNode;
    onLayout: (event: { nativeEvent: { layout: { height: number } } }) => void;
  }) => {
    layoutScreen = () => onLayout({ nativeEvent: { layout: { height: 800 } } });
    return children;
  },
}));
vi.mock("react-native-reanimated", () => ({
  useAnimatedRef: () => useRef({ scrollToOffset }),
  useSharedValue(initial: number) {
    const value = useRef(initial);
    return { get: () => value.current, set: (n: number) => { value.current = n; } };
  },
}));
vi.mock("react-native-safe-area-context", () => ({ useSafeAreaInsets: () => ({ top: 0 }) }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ color: {} }) }));
vi.mock("@music-library/core", () => ({ useAuth: () => ({ me: { id: "u" } }) }));
vi.mock("../context/favorites", () => ({ useFavoritesQuery: () => ({ data: [] }) }));
vi.mock("../lib/use-offline-favorites", () => ({ useOfflineFavorites: () => [] }));
vi.mock("@tanstack/react-query", () => ({
  useQuery() {
    const [data, setData] = useState<unknown[]>();
    loadRecent = () => setData([{ id: "recent" }]);
    return { data };
  },
}));
vi.mock("../components/favorites/favorites-nav-bar", () => ({
  FavoritesNavBar: ({ onSelectMode }: { onSelectMode: typeof selectMode }) => {
    selectMode = onSelectMode;
    return null;
  },
}));
vi.mock("../components/favorites/favorites-list", () => ({
  useFavoritesListModel: () => ({ tracks: [] }),
  FavoritesList: (props: ComponentProps<typeof FavoritesList>) => {
    if (props.mode === "favorites") favorites = props;
    else recent = props;
    return null;
  },
}));

it.each([
  { action: "cancels", visible: "Favorites", scrolls: 0 },
  { action: "applies", visible: "Recent", scrolls: 1 },
])("$action the deferred scroll if $visible is open when rows load", async ({ visible, scrolls }) => {
  scrollToOffset.mockClear();
  const unmount = await mountHeadless(<FavoritesScreen />);
  try {
    layoutScreen();
    favorites.offset.set(600);
    await act(() => selectMode("recent"));
    recent.onContentSizeChange("recent", 2000);
    expect(scrollToOffset).not.toHaveBeenCalled();
    if (visible === "Favorites") await act(() => selectMode("favorites"));
    await act(loadRecent);
    recent.onContentSizeChange("recent", 2000);
    expect(scrollToOffset).toHaveBeenCalledTimes(scrolls);
  } finally {
    await unmount();
    vi.unstubAllGlobals();
  }
});
