import { ApiError, type TrackListItem } from "@music-library/core";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, type ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import PlaylistDetailScreen from "../app/(tabs)/(playlists)/[id]";
import { playlistTracksOptions } from "../lib/playlist-tracks-query";
import { qk } from "../lib/query-keys";
import { retryQuery } from "../lib/query-policy";
import { mountHeadless } from "./fixtures/headless-root";

const h = vi.hoisted(() => ({
  read: vi.fn(),
  rows: [] as string[],
  menu: undefined as { canEdit: boolean; tracks: TrackListItem[]; onToggleReorder: () => void } | undefined,
  selectSort: undefined as ((key: "title") => void) | undefined,
  pressPlay: undefined as (() => void) | undefined,
  play: vi.fn(),
  note: vi.fn(),
  sync: vi.fn(),
}));
vi.mock("react-native", () => ({
  View: ({ children }: { children?: ReactNode }) => children,
  Text: () => null,
  Pressable: ({ accessibilityLabel, onPress }: { accessibilityLabel: string; onPress: () => void }) => {
    if (accessibilityLabel === "Play playlist") h.pressPlay = onPress;
    return null;
  },
  StyleSheet: { create: (styles: unknown) => styles },
}));
vi.mock("expo-router", () => ({
  useLocalSearchParams: () => ({ id: "p" }),
  useRouter: () => ({}),
  Stack: {
    Screen: ({ options }: { options: { headerRight: () => { props: typeof h.menu } } }) => {
      h.menu = options.headerRight().props;
      return null;
    },
  },
}));
vi.mock("expo-router/react-navigation", () => ({ useHeaderHeight: () => 0 }));
vi.mock("expo-symbols", () => ({ SymbolView: () => null }));
vi.mock("expo-haptics", () => ({ selectionAsync: vi.fn(), impactAsync: vi.fn(), ImpactFeedbackStyle: {} }));
vi.mock("react-native-reorderable-list", () => ({}));
function List({ data, ListHeaderComponent }: { data: { track: TrackListItem }[]; ListHeaderComponent: ReactNode }) {
  h.rows = data.map(({ track }) => track.id);
  return ListHeaderComponent;
}
vi.mock("@shopify/flash-list", () => ({ FlashList: List }));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  useAuth: () => ({ me: { id: "u" } }),
  api: {
    getPlaylist: async () => ({ id: "p", name: "Mix", owner_id: "u", effective_role: "owner" }),
    playlistTracksUpdate: h.read,
  },
}));
vi.mock("../components/empty-state", () => ({
  retryAction: vi.fn(),
  EmptyState: ({ loading }: { loading: boolean }) => {
    h.rows = [loading ? "loading" : "error"];
    return null;
  },
}));
vi.mock("../components/cover-art", () => ({}));
vi.mock("../components/playlists/playlist-detail-header", () => ({
  PlaylistHero: () => null, PlaylistMoreMenu: () => null, PlaylistStatusGlyphs: () => null,
  SortMenuButton: ({ onSelect }: { onSelect: typeof h.selectSort }) => {
    h.selectSort = onSelect;
    return null;
  },
  PLAYLIST_CONTROL_SIZE: 40,
}));
vi.mock("../components/dock/dock-context", () => ({
  useBottomDockInset: () => 0, useDockControls: () => ({ expand: vi.fn() }), useDockScrollHandler: () => ({}),
}));
vi.mock("../components/swipe/swipeable-track-row", () => ({}));
vi.mock("../components/steady-reorderable-list", () => ({ SteadyReorderableList: List }));
vi.mock("../context/player", () => ({ usePlayerPlayback: () => ({ shuffle: false }), usePlayTrack: () => h.play }));
vi.mock("../lib/use-screen-poll", () => ({ useScreenPoll: () => () => false }));
vi.mock("../lib/use-play-queue", () => ({ usePlayQueue: () => vi.fn(), listPlaybackQueue: (tracks: TrackListItem[]) => tracks }));
vi.mock("../lib/use-track-row-presentation", () => ({}));
vi.mock("../lib/downloads", () => ({
  useDownloadedPlaylistTracks: () => [],
  downloadStore: { noteTracks: h.note },
  autoDownloadStore: { syncWithTracks: h.sync },
}));
vi.mock("../lib/offline-mode", () => ({ useIsOffline: () => false }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ color: {}, space: {} }) }));

const key = qk.playlistTracks("u", "p");
const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });
const full = (id: string) => ({
  data: { tracks: [{ position: 0, track_id: id, title: id, duration_ms: 1, added_at: "" }] },
  etag: id,
});
let client: QueryClient;
let unmount: () => Promise<void>;
let resolve: (value: ReturnType<typeof full>) => void;
let reject: (error: Error) => void;

beforeEach(async () => {
  vi.useFakeTimers();
  h.note.mockClear();
  h.sync.mockClear();
  h.read.mockReset().mockImplementation(() => new Promise((ok, fail) => { resolve = ok; reject = fail; }));
  client = new QueryClient({ defaultOptions: { queries: { retry: retryQuery } } });
  unmount = await mountHeadless(
    <QueryClientProvider client={client}><PlaylistDetailScreen /></QueryClientProvider>,
  );
  await advance(1);
  expect(h.rows).toEqual(["loading"]);
  await act(async () => { void client.invalidateQueries({ queryKey: key }); });
  await act(async () => resolve(full("First")));
});
afterEach(async () => {
  await unmount();
  client.clear();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("shows a stalled read through the phone retry without allowing edits or downloading it", async () => {
  await advance(5_000);
  expect(h.rows).toEqual(["First"]);
  expect(h.menu).toMatchObject({ canEdit: false, tracks: [] });
  await act(async () => reject(new ApiError(503, "down")));
  await advance(1_001);
  expect(h.read).toHaveBeenCalledTimes(3);
  await act(async () => reject(new ApiError(503, "still down")));
  await advance(1);
  expect(h.rows).toEqual(["First"]);
  expect(client.getQueryState(key)?.status).toBe("error");
  expect(client.getQueryData(key)).toBeUndefined();
  expect(h.note).not.toHaveBeenCalled();
  expect(h.sync).not.toHaveBeenCalled();
});

it("enables editing and syncing only the final rows", async () => {
  await act(async () => resolve(full("Final")));
  await advance(1);
  expect(h.rows).toEqual(["Final"]);
  expect(h.menu).toMatchObject({ canEdit: true, tracks: [{ id: "Final" }] });
  expect(h.note).toHaveBeenCalledOnce();
  expect(h.sync).toHaveBeenCalledExactlyOnceWith("p", [expect.objectContaining({ id: "Final" })], expect.anything());
});

it("hides sorting during reorder and plays the rows in their drag order", async () => {
  const saved = full("Zebra");
  saved.data.tracks.push({ ...full("Ant").data.tracks[0], position: 1 });
  await act(async () => resolve(saved));
  await advance(1);
  await act(async () => h.selectSort!("title"));
  expect(h.rows).toEqual(["Ant", "Zebra"]);
  h.selectSort = undefined;
  await act(async () => h.menu!.onToggleReorder());
  expect(h.selectSort).toBeUndefined();
  expect(h.rows).toEqual(["Zebra", "Ant"]);
  h.pressPlay!();
  expect(h.play.mock.calls[0]).toMatchObject([{ id: "Zebra" }, [{ id: "Zebra" }, { id: "Ant" }]]);
  await act(async () => h.menu!.onToggleReorder());
  expect(h.selectSort).toBeDefined();
});

it("retires the preview on a refusal", async () => {
  await advance(1);
  expect(h.rows).toEqual(["First"]);
  await act(async () => reject(new ApiError(403, "denied")));
  await advance(1);
  expect(h.rows).toEqual(["error"]);
  expect(h.read).toHaveBeenCalledTimes(2);
});

it("follows a new query under the same playlist key without remounting", async () => {
  await advance(1);
  expect(h.rows).toEqual(["First"]);
  await act(async () => client.removeQueries({ queryKey: key, exact: true }));
  const again = client.fetchQuery({ ...playlistTracksOptions("u", "p"), retry: false });
  await act(async () => { void client.invalidateQueries({ queryKey: key }); });
  await act(async () => resolve(full("Replacement")));
  await advance(1);
  const displayed = h.rows;
  const cached = client.getQueryData(key);
  await act(async () => resolve(full("Final")));
  await again;
  await advance(1);
  expect(displayed).toEqual(["Replacement"]);
  expect(cached).toBeUndefined();
  expect(h.rows).toEqual(["Final"]);
});
