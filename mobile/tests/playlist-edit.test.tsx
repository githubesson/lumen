import React, { type ReactElement, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, expect, it, vi } from "vitest";
import type { Playlist } from "@music-library/core";
import EditPlaylistScreen from "../app/(tabs)/(playlists)/edit/[id]";
import PlaylistsScreen from "../app/(tabs)/(playlists)";
import CollaboratorsScreen from "../app/(tabs)/(playlists)/collaborators/[id]";

type HeaderOptions = {
  headerLeft: () => ReactElement<{ label: string; onPress: () => void }>;
  headerRight: () => ReactElement<{ label: string; disabled: boolean; onPress: () => void }>;
};
const mock = vi.hoisted(() => ({
  playlist: undefined as Playlist | undefined,
  options: undefined as HeaderOptions | undefined,
  back: vi.fn(),
  mutate: vi.fn(),
  failed: false,
  paused: false,
  refetch: vi.fn(),
  retry: undefined as (() => void) | undefined,
}));
vi.mock("react-native", () => ({
  ActivityIndicator: () => <p>loading</p>,
  FlatList: ({ ListEmptyComponent }: { ListEmptyComponent: ReactNode }) => ListEmptyComponent,
  RefreshControl: () => null,
  useWindowDimensions: () => ({ width: 400 }),
  View: ({ children }: { children: ReactNode }) => <div>{children}</div>,
}));
vi.mock("expo-router", () => ({
  Stack: {
    Screen: ({ options }: { options: HeaderOptions }) => {
      mock.options = options;
      return null;
    },
  },
  useLocalSearchParams: () => ({ id: "p1" }),
  useRouter: () => ({ back: mock.back }),
}));
vi.mock("@tanstack/react-query", () => ({
  useQuery: () => ({
    data: mock.playlist, isError: mock.failed, refetch: mock.refetch,
    fetchStatus: mock.paused ? "paused" : "idle",
  }),
  useQueryClient: () => ({ invalidateQueries: vi.fn() }),
  useMutation: () => ({ mutate: mock.mutate, isPending: false, isError: false }),
}));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  api: {},
  useAuth: () => ({ me: { id: "owner", role: "user" } }),
}));
vi.mock("../components/empty-state", () => ({
  retryAction: (query: { refetch: () => void }) => ({ onPress: query.refetch }),
  EmptyState: ({ message, action, loading }: { message?: string; action?: { onPress: () => void }; loading?: boolean }) => {
    mock.retry = action?.onPress;
    return <p>{loading ? "loading" : message}</p>;
  },
}));
vi.mock("../components/playlist-tile", () => ({ PlaylistTile: () => null }));
vi.mock("../components/primitives", () => ({}));
vi.mock("../components/dock/dock-context", () => ({
  useBottomDockInset: () => 0, useDockScrollHandler: () => ({}),
}));
vi.mock("../lib/use-pull-to-refresh", () => ({ usePullToRefresh: () => ({}) }));
vi.mock("../lib/downloads", () => ({}));
vi.mock("../components/segmented-control", () => ({}));
vi.mock("expo-haptics", () => ({}));
vi.mock("../components/form-field", () => ({ FormError: () => null }));
vi.mock("../components/form-screen", () => ({
  FormScreen: ({ children }: { children: ReactNode }) => <main>{children}</main>,
}));
vi.mock("expo-symbols", () => ({ SymbolView: () => null }));
vi.mock("../components/playlist-fields", () => ({
  PlaylistFields: ({ name, description }: { name: string; description: string }) => (
    <form>
      <input value={name} readOnly />
      <textarea value={description} readOnly />
    </form>
  ),
}));
vi.mock("../components/playlists/playlist-cover-field", () => ({ PlaylistCoverField: () => null }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ color: { bg: "black", fgMuted: "gray" }, space: { lg: 16 } }) }));

function playlist(overrides: Partial<Playlist> = {}): Playlist {
  return {
    id: "p1",
    owner_id: "owner",
    name: "Road trip",
    description: "Windows down",
    visibility: "private",
    is_smart: false,
    created_at: "2026-01-01T00:00:00Z",
    updated_at: "2026-01-01T00:00:00Z",
    effective_role: "owner",
    ...overrides,
  };
}

beforeEach(() => {
  mock.failed = false;
  mock.paused = false;
  mock.retry = undefined;
  mock.refetch.mockClear();
  mock.options = undefined;
  mock.back.mockClear();
  mock.mutate.mockClear();
});

it.each([
  { page: "playlist editor", Screen: EditPlaylistScreen },
  { page: "playlist grid", Screen: PlaylistsScreen },
  { page: "collaborator list", Screen: CollaboratorsScreen },
])("offers a retry after failure and reconnect guidance offline in the $page", ({ Screen }) => {
  mock.playlist = undefined;
  mock.failed = true;
  const html = renderToStaticMarkup(<Screen />);
  expect(html).toContain("load");
  expect(html).not.toContain("loading");
  expect(html).not.toContain("yet");
  mock.retry?.();
  expect(mock.refetch).toHaveBeenCalledOnce();
  mock.failed = false;
  mock.paused = true;
  expect(renderToStaticMarkup(<Screen />)).toContain("Reconnect");
});

it("keeps the editor mounted when refreshing a cached playlist fails", () => {
  mock.playlist = playlist();
  mock.failed = true;
  expect(renderToStaticMarkup(<EditPlaylistScreen />)).toContain("Windows down");
});

it("waits for the playlist before showing the form", () => {
  mock.playlist = undefined;
  const html = renderToStaticMarkup(<EditPlaylistScreen />);
  expect(html).toContain("loading");
  expect(html).not.toContain("<form>");
  expect(mock.options?.headerRight().props).toMatchObject({ label: "Save", disabled: true });
  const cancel = mock.options?.headerLeft().props;
  expect(cancel?.label).toBe("Cancel");
  cancel?.onPress();
  expect(mock.back).toHaveBeenCalledOnce();
});

it("fills the form from the playlist", () => {
  mock.playlist = playlist();
  const html = renderToStaticMarkup(<EditPlaylistScreen />);
  expect(html).toContain('value="Road trip"');
  expect(html).toContain("Windows down");
  expect(mock.options?.headerRight().props).toMatchObject({ label: "Save", disabled: false });
});

it("saves nothing when no field changed, so older details can't overwrite newer ones", () => {
  mock.playlist = playlist();
  renderToStaticMarkup(<EditPlaylistScreen />);
  mock.options?.headerRight().props.onPress();
  expect(mock.mutate).not.toHaveBeenCalled();
  expect(mock.back).toHaveBeenCalledOnce();
});
