import React, { type ReactElement, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { Playlist, TrackListItem } from "@music-library/core";
import PlaylistPickerScreen from "../app/playlist-picker";
import { setPlaylistPickerTrack } from "../components/playlist-picker/subject";
import { playlist } from "./fixtures/playlist";

type Item = { type: string; id: string; name?: string };
const mock = vi.hoisted(() => ({
  playlists: undefined as Playlist[] | undefined,
  query: { isPlaceholderData: false, fetchStatus: "idle" },
  marksWait: "quiet" as "quiet" | "busy" | "given-up",
  presses: {} as Record<string, () => void>,
  trackId: "t1" as string | undefined,
  renderItem: undefined as ((info: { item: Item }) => ReactElement) | undefined,
  data: [] as Item[],
  back: vi.fn(),
  dismiss: vi.fn(),
  add: vi.fn(),
  show: vi.fn(),
}));

vi.mock("react-native", () => ({
  View: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  Text: ({ children }: { children?: ReactNode }) => <span>{children}</span>,
  TextInput: ({ placeholder }: { placeholder?: string }) => <input placeholder={placeholder} />,
  Pressable: ({
    children,
    accessibilityLabel,
    accessibilityHint,
    disabled,
    onPress,
  }: {
    children?: ReactNode;
    accessibilityLabel?: string;
    accessibilityHint?: string;
    disabled?: boolean;
    onPress?: () => void;
  }) => {
    if (accessibilityLabel && onPress) mock.presses[accessibilityLabel] = onPress;
    return (
      <button aria-label={accessibilityLabel} title={accessibilityHint} disabled={disabled}>
        {children}
      </button>
    );
  },
  ActivityIndicator: ({ accessibilityLabel }: { accessibilityLabel?: string }) => (
    <progress aria-label={accessibilityLabel} />
  ),
  Keyboard: { dismiss: mock.dismiss },
  PixelRatio: { get: () => 2 },
  StyleSheet: { create: <T,>(styles: T) => styles, hairlineWidth: 1, absoluteFill: {} },
}));
vi.mock("@shopify/flash-list", () => ({
  FlashList: ({
    data,
    renderItem,
    ListEmptyComponent,
  }: {
    data: Item[];
    renderItem: (info: { item: Item }) => ReactElement;
    ListEmptyComponent: ReactElement;
  }) => {
    mock.data = data;
    mock.renderItem = renderItem;
    return data.length ? (
      <ul>{data.map((item) => <li key={item.id}>{renderItem({ item })}</li>)}</ul>
    ) : (
      ListEmptyComponent
    );
  },
}));
vi.mock("expo-router", () => ({
  useLocalSearchParams: () => ({ trackId: mock.trackId }),
  useRouter: () => ({ back: mock.back }),
}));
vi.mock("expo-glass-effect", () => ({ isLiquidGlassAvailable: () => false }));
vi.mock("expo-haptics", () => ({ selectionAsync: vi.fn(async () => {}) }));
vi.mock("expo-symbols", () => ({ SymbolView: () => null }));
vi.mock("../lib/offline-mode", () => ({ useIsOffline: () => false }));
vi.mock("expo-image", () => ({
  Image: ({ source }: { source: { uri: string } }) => <img src={source.uri} alt="" />,
}));
vi.mock("@tanstack/react-query", () => ({
  useQuery: () => ({ data: mock.playlists, isError: false, ...mock.query }),
  useQueryClient: () => ({ getQueryData: () => undefined }),
}));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  api: {},
  useAuth: () => ({ me: { id: "u1" } }),
}));
vi.mock("../components/adaptive-glass", () => ({
  AdaptiveGlass: ({ children }: { children: ReactNode }) => <>{children}</>,
}));
vi.mock("../components/empty-state", () => ({
  EmptyState: ({ message, loading }: { message?: string; loading?: boolean }) => (
    <p>{loading ? "loading" : message}</p>
  ),
}));
vi.mock("../components/playlist-artwork", () => ({ PlaylistArtwork: () => null }));
vi.mock("../lib/downloads", () => ({ downloadStore: { coverUriFor: () => undefined } }));
vi.mock("../lib/recent-playlists", () => ({ loadRecentPlaylistIds: async () => [] }));
vi.mock("../lib/add-to-playlist", () => ({ addTrackToPlaylist: mock.add }));
vi.mock("../components/playlist-picker/marks-wait", () => ({
  useMarksWait: () => mock.marksWait,
}));
vi.mock("../components/add-confirmation/store", () => ({ showAddConfirmation: mock.show }));
vi.mock("../components/playlist-picker/measure", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../components/playlist-picker/measure")>()),
  measureRect: async () => ({ x: 24, y: 36, width: 48, height: 48 }),
  screenOffsetOfPress: async () => ({ x: 8, y: 410 }),
}));
vi.mock("../theme/theme", () => ({
  useTheme: () => ({
    scheme: "dark",
    color: {
      bg: "black", bgElev1: "#111", bgElev2: "#222", fg: "#FFFFFF", fgMuted: "gray",
      separator: "gray", accent: "#0A84FF", success: "green",
    },
    space: { xl: 24 },
  }),
  withAlpha: (color: string) => color,
}));

const track: TrackListItem = {
  id: "t1",
  title: "Missouri",
  artist: "Lil Uzi Vert",
  album_id: "a1",
  album_title: "Eternal Atake 2",
  duration_ms: 185000,
};

beforeEach(() => {
  vi.clearAllMocks();
  mock.trackId = "t1";
  mock.query = { isPlaceholderData: false, fetchStatus: "idle" };
  mock.marksWait = "quiet";
  mock.presses = {};
  mock.add.mockReturnValue(new Promise(() => {}));
  setPlaylistPickerTrack(track);
});

describe("PlaylistPickerScreen", () => {
  it("shows the track and marks only the playlists that already have it", () => {
    mock.playlists = [
      playlist("p1", "late night", { contains_track: true }),
      playlist("p2", "999", {
        owner_id: "kilo",
        owner_name: "kilo",
        visibility: "collaborative",
        effective_role: "editor",
        contains_track: false,
      }),
      playlist("p3", "gym", { contains_track: false }),
    ];
    const html = renderToStaticMarkup(<PlaylistPickerScreen />);
    expect(html).toContain("Missouri");
    expect(html).toContain("Lil Uzi Vert · Eternal Atake 2");
    expect(html).toContain("3:05");
    expect(html).toContain('placeholder="Find or name a new playlist"');
    expect(html.match(/>Added</g)).toHaveLength(1);
    expect(html).toContain('aria-label="late night" title="Already has this track." disabled=""');
    // Only the shared playlist gets a subtitle.
    expect(html).toContain("kilo · Collaborative");
    expect(html).not.toContain("Private");
  });

  it("leaves everything pickable for a server without the field", () => {
    mock.playlists = [playlist("p1", "late night"), playlist("p2", "gym")];
    const html = renderToStaticMarkup(<PlaylistPickerScreen />);
    expect(html).toContain('<button aria-label="late night"');
    expect(html).toContain('<button aria-label="gym"');
    expect(html).not.toContain(">Added<");
    expect(html).not.toContain("disabled");
  });

  it("holds the playlists until the server says which have the track", () => {
    // The cached plain list stands in, without the marks, while they load.
    mock.query = { isPlaceholderData: true, fetchStatus: "fetching" };
    mock.playlists = [playlist("p1", "late night")];
    const html = renderToStaticMarkup(<PlaylistPickerScreen />);
    expect(html).toContain(
      'aria-label="late night" title="Checking whether it already has this track." disabled=""',
    );
    // The usual quick answer shows nothing.
    expect(html).not.toContain("<progress");
    // A new playlist can't hold the track already, so it never waits.
    const newRow = renderToStaticMarkup(
      mock.renderItem!({ item: { type: "new", id: "new", name: "night drive" } }),
    );
    expect(newRow).toContain('aria-label="New playlist, night drive"');
    expect(newRow).not.toContain("disabled");
  });

  it("shows a slow answer, and stops holding the rows on a hung one", () => {
    mock.query = { isPlaceholderData: true, fetchStatus: "fetching" };
    mock.playlists = [playlist("p1", "late night")];
    mock.marksWait = "busy";
    let html = renderToStaticMarkup(<PlaylistPickerScreen />);
    expect(html).toContain('<progress aria-label="Checking which playlists have this track">');
    expect(html).toContain('aria-label="late night" title="Checking whether it already has this track." disabled=""');
    // A possible duplicate beats a sheet that ignores every tap.
    mock.marksWait = "given-up";
    html = renderToStaticMarkup(<PlaylistPickerScreen />);
    expect(html).toContain("<progress");
    expect(html).toContain('aria-label="late night" title="Adds the track to this playlist."');
    expect(html).not.toContain("disabled");
  });

  it("shows a reconnect message when no playlists are cached offline", () => {
    mock.query = { isPlaceholderData: false, fetchStatus: "paused" };
    mock.playlists = undefined;
    const html = renderToStaticMarkup(<PlaylistPickerScreen />);
    expect(html).toContain("Reconnect");
    expect(html).not.toContain("loading");
  });

  it("lets offline picks through, where the add's alert explains", () => {
    mock.query = { isPlaceholderData: true, fetchStatus: "paused" };
    mock.playlists = [playlist("p1", "late night")];
    const html = renderToStaticMarkup(<PlaylistPickerScreen />);
    expect(html).toContain('<button aria-label="late night"');
    expect(html).not.toContain("disabled");
  });

  it("says so when opened without a track, rather than listing playlists", () => {
    mock.trackId = undefined;
    mock.playlists = [playlist("p1", "late night")];
    const html = renderToStaticMarkup(<PlaylistPickerScreen />);
    expect(html).toContain("No track to add");
    expect(html).not.toContain("late night");
    expect(html).not.toContain("loading");
  });

  it("closes on the first tap and hands the add to the confirmation", async () => {
    const gym = playlist("p3", "gym", { contains_track: false });
    mock.playlists = [gym];
    renderToStaticMarkup(<PlaylistPickerScreen />);
    const row = mock.renderItem!({ item: mock.data[0] });
    const onPick = (row.props as { onPick: (...args: unknown[]) => void }).onPick;
    onPick({ kind: "existing", playlist: gym }, null, { nativeEvent: {} });
    onPick({ kind: "existing", playlist: gym }, null, { nativeEvent: {} });
    // The X while the pick is still measuring must not back out again.
    mock.presses.Close();
    await vi.waitFor(() => expect(mock.back).toHaveBeenCalled());

    expect(mock.add).toHaveBeenCalledTimes(1);
    expect(mock.add).toHaveBeenCalledWith(
      expect.objectContaining({ userId: "u1", trackId: "t1", target: { kind: "existing", playlist: gym } }),
    );
    expect(mock.dismiss).toHaveBeenCalled();
    expect(mock.show).toHaveBeenCalledTimes(1);
    expect(mock.show).toHaveBeenCalledWith(
      expect.objectContaining({
        from: { x: 32, y: 446, width: 48, height: 48 },
        playlistName: "gym",
        playlistArt: null,
        created: false,
        trackArt: {
          uri: "/api/albums/a1/cover?size=128",
          placeholder: "/api/albums/a1/cover?size=128",
        },
        done: mock.add.mock.results[0].value,
      }),
    );
    expect(mock.back).toHaveBeenCalledTimes(1);
  });
});
