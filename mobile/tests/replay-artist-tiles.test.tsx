import { act, useState, type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { replayRequest, type Period } from "@music-library/core";
import { qk } from "../lib/query-keys";
import ReplayScreen from "../app/(tabs)/(settings)/replay";
import { mountHeadless } from "./fixtures/headless-root";

interface Tile {
  title: string;
  accessibilityLabel: string;
  art: { kind: string; imageUrl?: string | null };
  onPress?: () => void;
}

const mock = vi.hoisted(() => ({
  push: vi.fn(),
  play: vi.fn(() => true),
  tiles: [] as Tile[],
  data: undefined as unknown,
  period: undefined as string | undefined,
  setParams: vi.fn(),
  selected: undefined as Period | undefined,
  select: (_period: Period) => {},
  query: undefined as { queryKey: unknown[]; queryFn: (context: { signal: AbortSignal }) => Promise<unknown> } | undefined,
  fetch: vi.fn(),
  generate: vi.fn(),
  image: vi.fn(),
  open: vi.fn(),
  actions: {} as Record<string, () => void>,
}));

vi.mock("react-native", () => ({
  Alert: { alert: vi.fn() },
  Platform: { OS: "android" },
  RefreshControl: () => null,
  ScrollView: ({ children }: { children: ReactNode }) => children,
  Share: { share: vi.fn() },
  View: ({ children }: { children: ReactNode }) => <div>{children}</div>,
}));
vi.mock("@tanstack/react-query", () => ({
  useQuery: (query: typeof mock.query) => {
    mock.query = query;
    return { data: mock.data, isLoading: false, isError: false, refetch: vi.fn() };
  },
  useQueryClient: () => ({ invalidateQueries: vi.fn() }),
}));
vi.mock("expo-file-system", () => ({
  Directory: class { create() {} },
  File: class {
    uri: string;
    constructor(_: unknown, name: string) { this.uri = "file:///cache/" + name; }
    create() {}
    write() {}
  },
  Paths: {},
}));
vi.mock("react-native-share", () => ({ default: { open: mock.open } }));
vi.mock("expo-router", () => ({
  useRouter: () => ({ push: mock.push, setParams: mock.setParams }),
  useLocalSearchParams() {
    const [params, setParams] = useState({ period: mock.period });
    mock.setParams.mockImplementation(setParams);
    return params;
  },
}));
vi.mock("expo-haptics", () => ({
  selectionAsync: vi.fn(),
  notificationAsync: vi.fn(),
  NotificationFeedbackType: {},
}));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  api: { getReplay: mock.fetch, generateReplayPlaylist: mock.generate, getReplayImage: mock.image },
  useAuth: () => ({ me: { id: "me" } }),
  useLocalDay: () => "2026-11-03",
}));
vi.mock("../context/player", () => ({ usePlayTrack: () => mock.play }));
vi.mock("../lib/use-play-queue", () => ({
  listPlaybackQueue: <T,>(tracks: T[]) => tracks,
  usePlayQueue: () => vi.fn(),
}));
vi.mock("../lib/use-pull-to-refresh", () => ({
  usePullToRefresh: () => ({ refreshing: false, onRefresh: vi.fn() }),
}));
vi.mock("../lib/app-resume", () => ({ subscribeAppActive: vi.fn() }));
vi.mock("../lib/share-dismissal", () => ({ isShareDismissal: () => false }));
vi.mock("../theme/theme", () => ({
  useTheme: () => ({
    color: { bg: "#000", fgMuted: "#888" },
    space: { sm: 8, lg: 16, xl: 24 },
  }),
}));
vi.mock("../components/dock/dock-context", () => ({
  useBottomDockInset: () => 0,
  useDockScrollHandler: () => ({}),
}));
vi.mock("../components/empty-state", () => ({ EmptyState: () => null }));
vi.mock("../components/horizontal-shelf", () => ({
  HorizontalShelf: ({ data, renderTile }: {
    data: unknown[];
    renderTile: (row: unknown, index: number) => ReactNode;
  }) => <ul>{data.map(renderTile)}</ul>,
}));
vi.mock("../components/section", () => ({
  Section: ({ children }: { children: ReactNode }) => <section>{children}</section>,
}));
vi.mock("../components/replay/activity-chart", () => ({ ActivityChart: () => null }));
vi.mock("../components/replay/genre-list", () => ({ GenreList: () => null }));
vi.mock("../components/replay/period-picker", () => ({
  PeriodPicker: ({ selected, onSelect }: { selected: Period; onSelect: (period: Period) => void }) => {
    mock.selected = selected;
    mock.select = onSelect;
    return null;
  },
}));
vi.mock("../components/replay/replay-action-button", () => ({
  ReplayActionButton: ({ label, onPress }: { label: string; onPress: () => void }) => {
    mock.actions[label] = onPress;
    return null;
  },
}));
vi.mock("../components/replay/replay-empty-state", () => ({ ReplayEmptyState: () => null }));
vi.mock("../components/replay/replay-hero", () => ({ ReplayHero: () => null }));
vi.mock("../components/replay/summary-grid", () => ({ SummaryGrid: () => null }));
vi.mock("../components/replay/top-track-list", () => ({ TopTrackList: () => null }));
vi.mock("../components/replay/ranked-shelf-tile", () => ({
  RANKED_TILE_SIZE: 128,
  RankedShelfTile: (props: Tile) => {
    mock.tiles.push(props);
    return null;
  },
}));

const track = (id: string, artist: string, artistId: string) => ({
  id,
  title: id,
  artist,
  artist_id: artistId,
  artists: [{ id: artistId, name: artist }],
  album_id: `album-${id}`,
  has_cover: true,
  plays: 1,
});

function render(topArtists: { id: string; name: string; plays: number; has_page?: boolean }[]) {
  mock.tiles = [];
  mock.data = {
    summary: { total_plays: 9, total_ms: 1000, unique_tracks: 2, unique_artists: 2 },
    available_years: [],
    top_tracks: [track("t1", "Library Artist", "lib"), track("t2", "Streamed Artist", "tidal")],
    top_artists: topArtists,
    top_albums: [],
    top_genres: [],
    activity: [],
    bucket: "month",
  };
  renderToStaticMarkup(<ReplayScreen />);
  return mock.tiles;
}

beforeEach(() => {
  mock.period = undefined;
  mock.push.mockClear();
  mock.play.mockClear();
});
afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals(); });

it("opens Replay on the Home shelf's period and defaults Settings to this year", () => {
  render([]);
  expect(mock.selected).toEqual({ kind: "this-year" });
  mock.period = "last-30";
  render([]);
  expect(mock.selected).toEqual({ kind: "last-30" });
  expect(mock.query!.queryKey).toEqual(qk.replay(replayRequest({ kind: "last-30" }).cacheKey));
});

it("follows Home links on a mounted Replay screen even after changing the picker", async () => {
  mock.data = undefined;
  const unmount = await mountHeadless(<ReplayScreen />);
  try {
    expect(mock.selected).toEqual({ kind: "this-year" });
    const openFromHome = async () => {
      await act(async () => mock.setParams({ period: "last-30" }));
      expect(mock.selected).toEqual({ kind: "last-30" });
      expect(mock.query!.queryKey).toEqual(qk.replay(replayRequest({ kind: "last-30" }).cacheKey));
    };
    await openFromHome();
    await act(async () => mock.select({ kind: "year", year: 2024 }));
    expect(mock.setParams).toHaveBeenLastCalledWith({ period: "year:2024" });
    expect(mock.selected).toEqual({ kind: "year", year: 2024 });
    await openFromHome();
  } finally {
    await unmount();
  }
});

it("moves the rolling window on refetch and shares and generates from the fetched range", async () => {
  vi.useFakeTimers({ now: new Date("2026-02-02T10:00:00Z") });
  mock.period = "last-30";
  render([]);
  mock.fetch.mockResolvedValue(mock.data);
  const { queryFn } = mock.query!;
  const signal = new AbortController().signal;
  await queryFn({ signal });
  vi.setSystemTime(new Date("2026-02-02T11:00:00Z"));
  const { from, to } = replayRequest({ kind: "last-30" }).range;
  mock.data = await queryFn({ signal });
  expect(mock.fetch).toHaveBeenLastCalledWith({ from, to, bucket: "day" }, { signal });
  vi.setSystemTime(new Date("2026-02-02T12:00:00Z"));
  renderToStaticMarkup(<ReplayScreen />);
  mock.generate.mockResolvedValue({ id: "p1" });
  mock.actions["Generate playlist"]();
  mock.actions["Share image"]();
  expect(mock.generate).toHaveBeenCalledWith(expect.objectContaining({ from, to }));
  expect(mock.image).toHaveBeenCalledWith(expect.objectContaining({ from, to }));
});

it("attaches the Replay PNG to the Android share sheet", async () => {
  mock.open.mockClear();
  render([]);
  mock.actions["Share image"]();
  await Promise.resolve();
  expect(mock.open).toHaveBeenCalledWith(expect.objectContaining({
    url: "file:///cache/replay-this-year.png", type: "image/png", failOnCancel: false,
  }));
});

it("opens the artist's page when the server says there is one", () => {
  const [tile] = render([{ id: "lib", name: "Library Artist", plays: 5, has_page: true }]);
  expect(tile.accessibilityLabel).toBe("View artist Library Artist");
  tile.onPress?.();
  expect(mock.push).toHaveBeenCalledWith({
    pathname: "/(tabs)/(settings)/artists/[id]",
    params: { id: "lib" },
  });
  expect(mock.play).not.toHaveBeenCalled();
});

it("plays a streamed artist's top tracks, rather than opening Not found", () => {
  const [tile] = render([{ id: "tidal", name: "Streamed Artist", plays: 4, has_page: false }]);
  expect(tile.accessibilityLabel).toBe("Play Streamed Artist");
  tile.onPress?.();
  expect(mock.push).not.toHaveBeenCalled();
  expect(mock.play).toHaveBeenCalledTimes(1);
  expect(mock.play.mock.calls[0]).toMatchObject([
    { id: "t2" },
    [{ id: "t2" }],
  ]);
});

it("does nothing for an artist with no page and no top tracks", () => {
  const [tile] = render([{ id: "gone", name: "Gone Artist", plays: 1 }]);
  expect(tile.accessibilityLabel).toBe("Gone Artist");
  expect(tile.onPress).toBeUndefined();
  expect(tile.art).toEqual({ kind: "artist", imageUrl: null });
});

it("shows a cover from the artist's own tracks", () => {
  const [tile] = render([{ id: "lib", name: "Library Artist", plays: 5, has_page: true }]);
  expect(tile.art.imageUrl).toContain("album-t1");
});
