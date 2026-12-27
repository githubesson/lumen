import { act, cleanup, fireEvent, renderHook, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { Playlist, ReplayData, TrackListItem } from "../src/api";
import { clearResourceCache } from "../src/lib/resourceCache";
import { stubBoardLayout } from "./board-fill-layout";
import { january } from "./replay-fixtures";
import { useRoutedPlayerControls } from "@music-library/core/player/use-routed-player-controls";
import type { PlayerControls } from "@music-library/core/player/player-core";
import { arrange, order, panel, renderHome, savedBoard, shapeOf, tile, track } from "./home-board-helpers";

const mock = vi.hoisted(() => ({
  recent: vi.fn(), tracks: vi.fn(), replay: vi.fn(), getAlbum: vi.fn(), albumTracks: vi.fn(),
  playlistTracks: vi.fn(), fullPlaylist: vi.fn(), play: vi.fn(), bind: vi.fn(), playlists: [] as Playlist[] | null, playlistsFailed: false,
  targetDeviceId: null as string | null, close: vi.fn(),
}));
vi.mock("../../core/src/api", async (original) => ({
  ...await original<typeof import("../../core/src/api")>(),
  api: {
    listRecent: mock.recent, listTracks: mock.tracks, getReplay: mock.replay, getAlbum: mock.getAlbum,
    listAlbumTracks: mock.albumTracks, previewPlaylistTracks: mock.playlistTracks, listPlaylistTracks: mock.fullPlaylist,
  },
}));
vi.mock("../src/context/Auth", () => ({ useAuth: () => ({ me: { id: "user", username: "Listener" } }) }));
vi.mock("../src/context/Player", () => ({
  usePlayerControls: () => ({ play: mock.play }),
  useRemotePlayback: () => ({ targetDeviceId: mock.targetDeviceId }),
}));
vi.mock("../src/context/Favorites", () => ({
  useFavorites: () => ({ tracks: [], ids: new Set(), loaded: true, loading: false, error: null, refresh: vi.fn() }),
}));
vi.mock("../src/context/Playlists", () => ({
  // Null while the shell is still loading them, or when that failed.
  usePlaylists: () => ({
    data: mock.playlists,
    loading: mock.playlists === null && !mock.playlistsFailed,
    error: mock.playlistsFailed ? "Could not load playlists." : null,
    reload: vi.fn(),
  }),
}));
vi.mock("../src/lib/useTrackContextMenu", () => ({ useTrackContextMenu: () => ({ bind: mock.bind, menu: null, close: mock.close }) }));

const playlist = (id: string, name: string): Playlist => ({
  id, name, owner_id: "user", visibility: "private", is_smart: false, created_at: "", updated_at: "",
});

/** A period's numbers: the tracks and their plays, and whatever else a test needs. */
function replay(top: { id: string; plays: number }[], extra: Partial<ReplayData> = {}): ReplayData {
  return {
    summary: {
      total_plays: top.reduce((sum, t) => sum + t.plays, 0),
      total_ms: 5_400_000,
      unique_tracks: top.length,
      unique_artists: 2,
      headline_artist: { id: "ar-k", name: "Kestrel Bay", plays: 9 },
    },
    top_tracks: top.map((t) => ({ ...track(t.id, "Kestrel Bay"), plays: t.plays })),
    top_artists: [], top_albums: [], top_genres: [], activity: [], bucket: "day", available_years: [2024],
    ...extra,
  };
}

const thisYear = { from: "2027-01-01T00:00:00.000Z", to: "2028-01-01T00:00:00.000Z", bucket: "day" };
const replayRequests = () => mock.replay.mock.calls.map(([params]) => params);

beforeEach(() => {
  vi.clearAllMocks();
  mock.play.mockReset();
  mock.targetDeviceId = null;
  // jsdom doesn't lay out, and the dropdowns scroll their pick into view.
  Element.prototype.scrollIntoView = vi.fn();
  clearResourceCache();
  localStorage.clear();
  mock.playlists = [];
  mock.playlistsFailed = false;
  mock.recent.mockResolvedValue([track("r1", "Halden Marsh")]);
  mock.tracks.mockResolvedValue([track("n1", "Hana Okoro"), track("n2", "Halden Marsh")]);
  mock.getAlbum.mockResolvedValue(null);
  mock.replay.mockResolvedValue(replay([{ id: "a", plays: 9 }, { id: "b", plays: 5 }]));
});
afterEach(() => { cleanup(); vi.useRealTimers(); });

/** Picks `option` from the dropdown named `name`. */
async function pick(scope: ReturnType<typeof within>, name: string, option: string) {
  fireEvent.click(scope.getByRole("combobox", { name }));
  const choice = await scope.findByRole("option", { name: option });
  await act(async () => fireEvent.click(choice));
  // Gone, as it would be by the next click.
  await waitFor(() => expect(scope.queryByRole("listbox")).toBeNull());
}

it("shows the new kinds of panel, each from the period it was given", async () => {
  vi.useFakeTimers({ toFake: ["Date"], now: january });
  mock.playlists = [playlist("pl-1", "Late drives")];
  const entry = (id: string, artist: string, position: number) => ({ ...track(id, artist), track_id: id, position });
  mock.playlistTracks.mockResolvedValue({ tracks: [entry("p1", "Kestrel Bay", 0), entry("p2", "Hana Okoro", 1)] });
  mock.replay.mockResolvedValue(
    replay([{ id: "a", plays: 9 }, { id: "b", plays: 5 }], {
      top_albums: [{ id: "al-1", title: "Weather", artist: "Kestrel Bay", plays: 7 }],
      top_genres: [{ genre: "Ambient", plays: 3 }, { genre: "Jazz", plays: 1 }],
      activity: [{ bucket_start: new Date().toISOString().slice(0, 10) + "T00:00:00Z", plays: 4 }],
    }),
  );
  arrange({
    panels: [
      { id: "stats", kind: "stats", w: 2, h: 1, period: "this-year" },
      { id: "genres", kind: "genres", w: 2, h: 1, period: "this-year" },
      { id: "top-albums", kind: "top-albums", w: 2, h: 1, period: "this-year", title: "Most played albums" },
      { id: "activity", kind: "activity", w: 6, h: 1, period: "this-year" },
      { id: "added", kind: "added", w: 3, h: 1 },
      { id: "playlist", kind: "playlist", w: 3, h: 1, playlist: "pl-1" },
    ],
  });
  await renderHome();

  // Four panels on one period make one request for it.
  expect(replayRequests()).toEqual([thisYear]);
  const stats = within(panel("stats")!);
  expect(stats.getByText("This year")).toBeTruthy();
  expect(stats.getByText("Your listening")).toBeTruthy();
  expect([...panel("stats")!.querySelectorAll(".board-stat")].map((el) => el.textContent)).toEqual([
    "Plays14", "Listening time1h 30m", "Tracks2", "Artists2",
  ]);
  expect(stats.getByText("Kestrel Bay")).toBeTruthy();
  expect([...panel("genres")!.querySelectorAll(".board-genre-name")].map((el) => el.textContent)).toEqual(["Ambient", "Jazz"]);
  expect(within(panel("genres")!).getByText("75%")).toBeTruthy();
  // Renamed, and its covers open and play the album.
  const albums = within(panel("top-albums")!);
  expect(albums.getByText("Most played albums")).toBeTruthy();
  expect(albums.getByRole("link", { name: /Weather/ }).getAttribute("href")).toBe("/library?view=albums&album=al-1");
  expect(albums.getByRole("link", { name: "view all →" }).getAttribute("href")).toBe("/replay?period=this-year");
  expect(panel("activity")!.querySelector(".activity-chart")).toBeTruthy();
  // The newest tracks, from the request Albums and the hero share.
  expect(within(panel("added")!).getAllByRole("listitem").map((row) => row.querySelector(".card-title")!.textContent)).toEqual([
    "Play Track n1", "Play Track n2",
  ]);
  // A playlist's tracks, under its name; each plays the playlist from there.
  const pinned = within(panel("playlist")!);
  expect(pinned.getByText("Late drives")).toBeTruthy();
  expect(mock.playlistTracks).toHaveBeenCalledWith("pl-1", 32, expect.anything());
  fireEvent.click(pinned.getByRole("button", { name: "Play Track p2" }));
  expect(mock.play).toHaveBeenLastCalledWith(expect.objectContaining({ id: "p2" }), [
    expect.objectContaining({ id: "p1" }), expect.objectContaining({ id: "p2" }),
  ]);
  fireEvent.click(pinned.getByRole("button", { name: "Play all 2" }));
  expect(mock.play).toHaveBeenLastCalledWith(expect.objectContaining({ id: "p1" }), expect.any(Array));
  // An older server that ignores preview already returned the whole list.
  expect(mock.fullPlaylist).not.toHaveBeenCalled();
});

it("shares a bounded playlist preview and loads the queue only on Play all, row or context Play", async () => {
  mock.playlists = [playlist("pl-1", "Late drives")];
  // The positions include gaps where another user's uploads were omitted.
  const tracks = Array.from({ length: 70 }, (_, i) => ({
    ...track(`p${i}`, "Kestrel Bay"), track_id: `p${i}`, position: 2 * i,
  }));
  mock.playlistTracks.mockResolvedValue({ tracks: tracks.slice(0, 32), total: tracks.length });
  arrange({ panels: [
    { id: "playlist", kind: "playlist", w: 3, h: 1, playlist: "pl-1" },
    { id: "playlist-2", kind: "playlist", w: 3, h: 1, playlist: "pl-1" },
  ] });
  await renderHome();
  expect(mock.playlistTracks).toHaveBeenCalledExactlyOnceWith("pl-1", 32, { signal: expect.any(AbortSignal) });
  expect(mock.fullPlaylist).not.toHaveBeenCalled();
  const pinned = within(panel("playlist")!);
  expect(pinned.getAllByRole("listitem")).toHaveLength(5);
  const playAll = pinned.getByRole("button", { name: "Play all 70" });
  const row = pinned.getByRole("button", { name: "Play Track p2" });
  const menu = mock.bind.mock.calls.find(([t]) => t.id === "p3")![1];
  const ids = (queue: TrackListItem[]) => queue.map((t) => t.id);
  for (const [id, pick] of [
    ["p0", () => fireEvent.click(playAll)],
    ["p2", () => fireEvent.click(row)],
    ["p3", () => menu.onPlay()],
  ] as const) {
    pick();
    const [current, queue, options] = mock.play.mock.lastCall!;
    expect(current.id).toBe(id);
    expect(ids(queue)).toEqual(ids(tracks.slice(0, 32)));
    expect(options.previewTotal).toBe(70);
    mock.fullPlaylist.mockResolvedValueOnce({ tracks });
    await act(async () => { expect(ids(await options.rest())).toEqual(ids(tracks)); });
    expect(mock.fullPlaylist).toHaveBeenLastCalledWith("pl-1");
  }
  expect(mock.fullPlaylist).toHaveBeenCalledTimes(3);
});

it("shares a slow queue read across picks and retries after a connection failure", async () => {
  mock.playlists = [playlist("pl-1", "Late drives")];
  const tracks = ["a", "b", "c"].map((id, position) => ({ ...track(id, "Kestrel Bay"), track_id: id, position }));
  mock.playlistTracks.mockResolvedValue({ tracks: tracks.slice(0, 2), total: 3 });
  arrange({ panels: [{ id: "playlist", kind: "playlist", w: 6, h: 1, playlist: "pl-1" }] });
  await renderHome();
  let fail!: (error: Error) => void;
  const pending = new Promise<never>((_, reject) => { fail = reject; });
  mock.fullPlaylist.mockReturnValueOnce(pending).mockResolvedValueOnce({ tracks });
  // Like the real player, start the queue read at the time of each pick.
  const reads: Promise<TrackListItem[]>[] = [];
  mock.play.mockImplementation((_track, _queue, options) => { reads.push(options.rest()); });
  const play = screen.getByRole("button", { name: "Play all 3" });
  fireEvent.click(play);
  fireEvent.click(screen.getByRole("button", { name: "Play Track b" }));
  expect(mock.fullPlaylist).toHaveBeenCalledTimes(1);
  // The player compares promises to discard a superseded pick.
  expect(reads[0]).not.toBe(reads[1]);
  await act(async () => {
    fail(new Error("offline"));
    expect((await Promise.allSettled(reads)).map((r) => r.status)).toEqual(["rejected", "rejected"]);
  });
  expect(screen.getByRole("alert").textContent).toContain("Could not load the rest");
  fireEvent.click(play);
  expect((await reads[2]).map((t) => t.id)).toEqual(["a", "b", "c"]);
  expect(screen.queryByRole("alert")).toBeNull();
});

function pinRemotePlaylist() {
  mock.targetDeviceId = "desktop";
  mock.playlists = [playlist("pl-1", "Late drives")];
  arrange({ panels: [{ id: "playlist", kind: "playlist", w: 6, h: 1, playlist: "pl-1" }] });
  return Array.from({ length: 10_000 }, (_, position) => {
    const id = position === 2 ? "p0" : `p${position}`;
    return { ...track(id, "Kestrel Bay"), track_id: id, position };
  });
}

it("sends a complete remote window immediately so a later pick from another controller wins", async () => {
  const tracks = pinRemotePlaylist();
  mock.playlistTracks.mockImplementation(async (_id, limit) => ({ tracks: tracks.slice(0, limit), total: tracks.length }));
  let finish!: () => void;
  mock.fullPlaylist.mockReturnValue(new Promise((resolve) => { finish = () => resolve({ tracks }); }));
  const plays: { sender: string; track: TrackListItem; queue: TrackListItem[] }[] = [];
  function controller(sender: string) {
    return renderHook(() => useRoutedPlayerControls({
      controls: {} as PlayerControls,
      targetDevice: {
        deviceId: "desktop", deviceName: "Desktop", controlEnabled: true, online: true,
        capabilities: ["playback"], connectedAt: "", activity: null,
      },
      controlled: { volume: 1, muted: false, shuffle: false, repeat: "off" },
      sendCommand: async (_action, args) => {
        plays.push({ sender, ...JSON.parse(JSON.stringify(args)) });
        return { status: "applied", commandId: "id", sourceDeviceId: sender, targetDeviceId: "desktop" };
      },
    })).result;
  }
  const a = controller("A");
  const b = controller("B");
  mock.play.mockImplementation(a.current.play);
  await renderHome();
  fireEvent.click(screen.getAllByRole("button", { name: "Play Track p0" })[1]);
  const other = track("other", "Other");
  b.current.play(other, [other]);
  await act(async () => finish());
  expect(plays.map((event) => event.sender)).toEqual(["A", "B"]);
  const { queue, track: current } = plays[0];
  expect(queue).toHaveLength(50);
  const at = queue.findIndex((entry) => entry.id === current.id);
  expect(queue[at - 1].id).toBe("p1");
  expect(queue[at + 1].id).toBe("p3");
  expect(mock.fullPlaylist).not.toHaveBeenCalled();
});

it.each(["short", "unavailable"])("offers a retry instead of sending a partial remote queue (%s)", async (reason) => {
  const tracks = pinRemotePlaylist();
  const rows = tracks.slice(0, reason === "short" ? 32 : 81);
  if (reason === "unavailable") rows[45] = { ...rows[45], unavailable: true };
  mock.playlistTracks.mockResolvedValueOnce({ tracks: rows, total: tracks.length })
    .mockResolvedValueOnce({ tracks: tracks.slice(0, 81), total: tracks.length });
  mock.fullPlaylist.mockRejectedValueOnce(new Error("offline"));
  await renderHome();
  expect(screen.queryByRole("button", { name: /Play all/ })).toBeNull();
  expect(mock.bind).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Retry late drives" }));
  fireEvent.click(await screen.findByRole("button", { name: "Play all 10000" }));
  expect(mock.play.mock.lastCall).toHaveLength(2);
  expect(mock.play.mock.lastCall![1]).toHaveLength(81);
  expect(mock.fullPlaylist).toHaveBeenCalledOnce();
});

it("limits remote picks to the first 32 rows even when the last one needs 49 following songs", async () => {
  const tracks = pinRemotePlaylist();
  tracks[31] = { ...tracks[30], position: 31 };
  mock.playlistTracks.mockImplementation(async (_id, limit) => ({ tracks: tracks.slice(0, limit), total: tracks.length }));
  const restore = stubBoardLayout({ playlist: 52 * 100 });
  try {
    await renderHome();
    expect(screen.getAllByRole("listitem")).toHaveLength(32);
    fireEvent.click(screen.getAllByRole("button", { name: "Play Track p30" })[1]);
    const [selected, queue] = mock.play.mock.lastCall!;
    expect(selected).toBe(queue[31]);
    expect(queue.slice(31)).toHaveLength(50);
  } finally {
    restore();
  }
});

it.each([null, "desktop"])("keeps the menu's repeated pick when a cached playlist refreshes on %s", async (target) => {
  const tracks = pinRemotePlaylist();
  mock.targetDeviceId = target;
  let finish!: () => void;
  mock.playlistTracks.mockImplementation(async (_id, limit) => {
    if (mock.playlistTracks.mock.calls.length === 2) await new Promise<void>((resolve) => { finish = resolve; });
    return { tracks: tracks.slice(0, limit), total: tracks.length };
  });
  (await renderHome()).unmount();
  mock.bind.mockClear();
  await renderHome();
  const secondPick = () => mock.bind.mock.calls.findLast(([track]) => track.id === "p0")!;
  const [cached, menu] = secondPick();
  expect(menu.queue[2]).toBe(cached);
  await act(async () => finish());
  expect(secondPick()[0]).not.toBe(cached);
  menu.onPlay();
  expect(mock.play).toHaveBeenCalledOnce();
  const [selected, queue, options] = mock.play.mock.lastCall!;
  expect(selected).toBe(queue[2]);
  expect(queue[3].id).toBe("p3");
  expect(queue).toHaveLength(target ? 81 : 32);
  if (target) {
    expect(options).toBeUndefined();
  } else {
    mock.fullPlaylist.mockRejectedValueOnce(new Error("offline"));
    await act(async () => { await expect(options.rest()).rejects.toThrow("offline"); });
    expect(screen.getByRole("alert").textContent).toContain("Could not load the rest");
  }
});

it("clears an expansion error when the refreshed playlist fits in the preview", async () => {
  const tracks = pinRemotePlaylist();
  mock.targetDeviceId = null;
  let finish!: () => void;
  mock.playlistTracks.mockResolvedValueOnce({ tracks: tracks.slice(0, 32), total: tracks.length })
    .mockReturnValueOnce(new Promise((resolve) => {
      finish = () => resolve({ tracks: tracks.slice(0, 5), total: 5 });
    }));
  (await renderHome()).unmount();
  await renderHome();
  fireEvent.click(screen.getByRole("button", { name: "Play all 10000" }));
  mock.fullPlaylist.mockRejectedValueOnce(new Error("offline"));
  await act(async () => { await expect(mock.play.mock.lastCall![2].rest()).rejects.toThrow("offline"); });
  expect(screen.getByRole("alert").textContent).toContain("Could not load the rest");
  await act(async () => finish());
  expect(screen.getByRole("button", { name: "Play all 5" })).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("discards local preview actions and pending menus across target changes", async () => {
  const tracks = pinRemotePlaylist();
  mock.targetDeviceId = null;
  let finish!: () => void;
  mock.playlistTracks.mockImplementation(async (_id, limit) => {
    if (limit > 32) await new Promise<void>((resolve) => { finish = resolve; });
    return { tracks: tracks.slice(0, limit), total: tracks.length };
  });
  const view = await renderHome();
  const switchTo = (id: string | null) => {
    mock.targetDeviceId = id;
    view.rerender();
  };
  const menu = () => mock.bind.mock.calls.findLast(([t]) => t.id === "p3")![1];
  const localMenu = menu();
  mock.close.mockClear();
  switchTo("desktop");
  expect(mock.close).toHaveBeenCalled();
  expect(screen.queryByRole("button", { name: /Play all/ })).toBeNull();
  localMenu.onPlay();
  expect(mock.play).not.toHaveBeenCalled();
  await act(async () => finish());
  const desktopMenu = menu();
  desktopMenu.onPlay();
  expect(mock.play.mock.lastCall).toHaveLength(2);
  expect(mock.play.mock.lastCall![1]).toHaveLength(81);
  mock.close.mockClear();
  switchTo("phone");
  expect(mock.close).toHaveBeenCalled();
  desktopMenu.onPlay();
  expect(mock.play).toHaveBeenCalledOnce();
  switchTo(null);
  localMenu.onPlay();
  expect(mock.play).toHaveBeenCalledOnce();
  fireEvent.click(await screen.findByRole("button", { name: "Play all 10000" }));
  expect(mock.play.mock.lastCall![1]).toHaveLength(32);
  expect(mock.play.mock.lastCall![2].rest).toBeTypeOf("function");
});

it("offers retry after a preview request fails and uses a complete short preview as the queue", async () => {
  mock.playlists = [playlist("pl-1", "Late drives")];
  mock.playlistTracks.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce({
    tracks: [{ ...track("p1", "Kestrel Bay"), track_id: "p1", position: 4 }], total: 1,
  });
  arrange({ panels: [{ id: "playlist", kind: "playlist", w: 6, h: 1, playlist: "pl-1" }] });
  await renderHome();
  fireEvent.click(screen.getByRole("button", { name: "Retry late drives" }));
  fireEvent.click(await screen.findByRole("button", { name: "Play all 1" }));
  expect(mock.play).toHaveBeenLastCalledWith(expect.objectContaining({ id: "p1" }), [expect.objectContaining({ id: "p1" })]);
  expect(mock.fullPlaylist).not.toHaveBeenCalled();
});

it("asks for nothing from Replay when no panel shows a period", async () => {
  arrange({ panels: [{ id: "resume", kind: "resume", w: 6, h: 1 }, { id: "recent", kind: "recent", w: 6, h: 1 }] });
  await renderHome();
  expect(panel("recent")).toBeTruthy();
  expect(mock.replay).not.toHaveBeenCalled();
});

it("leaves off a playlist panel whose playlist is gone, without asking for it", async () => {
  mock.playlists = [playlist("pl-1", "Late drives")];
  arrange({
    panels: [
      { id: "recent", kind: "recent", w: 2, h: 1 },
      { id: "playlist", kind: "playlist", w: 2, h: 1, playlist: "pl-gone" },
    ],
  });
  await renderHome();
  expect(order()).toEqual(["recent"]);
  expect(mock.playlistTracks).not.toHaveBeenCalled();
  // The packed board widens what's left to close the gap.
  expect(shapeOf("recent")).toBe("6x1");
});

it("adds a panel for a period picked in Add a panel, at the end of the board", async () => {
  vi.useFakeTimers({ toFake: ["Date"], now: january });
  await renderHome("/?customize");
  const bar = within(screen.getByRole("region", { name: "Customize Home" }));
  await act(async () => fireEvent.click(bar.getByRole("button", { name: "Add panel" })));
  const dialog = within(await screen.findByRole("dialog", { name: "Add a panel" }));
  // A kind that can only be there once says it's on Home already.
  const recentRow = within(dialog.getByText("Recently played").closest("li")!);
  expect(recentRow.getByText("On Home")).toBeTruthy();

  const repeatRow = within(dialog.getByText("On repeat").closest("li")!);
  await pick(repeatRow, "Period for On repeat", "This year");
  await act(async () => fireEvent.click(repeatRow.getByRole("button", { name: "Add On repeat" })));
  await waitFor(() => expect(screen.queryByRole("dialog", { name: "Add a panel" })).toBeNull());

  expect(order().at(-1)).toBe("repeat-2");
  // Its tile and its panel say which period it shows.
  expect(panel("repeat-2")!.querySelector(".board-slot-note")!.textContent).toBe("This year");
  expect(panel("repeat-2")!.querySelector(".section-sub")!.textContent).toBe("This year");
  expect(replayRequests()).toEqual([
    { from: "2026-12-16T12:00:00.000Z", to: "2027-01-15T12:00:00.000Z", bucket: "day" },
    thisYear,
  ]);
  expect(savedBoard()!.panels!.at(-1)).toEqual({ id: "repeat-2", kind: "repeat", w: 2, h: 2, period: "this-year" });
  // Named with its period, as is its tile, beside the other On repeat.
  expect(bar.getByRole("status").textContent).toBe("On repeat (This year) added.");
  expect(tile("On repeat (This year)")).toBeTruthy();
  expect(tile("On repeat (Last 30 days)")).toBeTruthy();
  // Focus goes to the new panel, ready to move it.
  expect(document.activeElement).toBe(within(panel("repeat-2")!).getByRole("button", { name: /^Move/ }));
});

it("shows a hidden panel from Add a panel rather than adding a second one", async () => {
  arrange({ panels: [{ id: "recent", kind: "recent", w: 2, h: 1, hidden: true }, { id: "albums", kind: "albums", w: 4, h: 1 }] });
  await renderHome("/?customize");
  expect(mock.recent).not.toHaveBeenCalled();
  expect(mock.tracks).toHaveBeenCalledOnce();
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Add panel" })));
  const row = within(within(await screen.findByRole("dialog", { name: "Add a panel" })).getByText("Recently played").closest("li")!);
  await act(async () => fireEvent.click(row.getByRole("button", { name: "Show Recently played" })));
  expect(mock.recent).toHaveBeenCalledOnce();
  expect(within(panel("recent")!).getByRole("button", { name: "Play Track r1" })).toBeTruthy();
  expect(order()).toEqual(["recent", "albums"]);
  expect(savedBoard()!.panels!.map((p) => p.id)).toEqual(["recent", "albums"]);
});

it("changes a panel's period, name and size from its settings", async () => {
  await renderHome("/?customize");
  await act(async () =>
    fireEvent.click(tile("On repeat (Last 30 days)").getByRole("button", { name: /^Edit\s*On repeat \(Last 30 days\)$/ })),
  );
  const dialog = within(await screen.findByRole("dialog", { name: "Edit On repeat (Last 30 days)" }));

  await pick(dialog, "Shows", "All time");
  expect(panel("repeat")!.querySelector(".section-sub")!.textContent).toBe("All time");
  expect(replayRequests()).toContainEqual({ from: undefined, to: undefined, bucket: "day" });
  await pick(dialog, "Width", "Full");
  await pick(dialog, "Height", "Regular");
  expect(shapeOf("repeat")).toBe("6x1");

  // The name is saved when the dialog closes, not on every key.
  fireEvent.change(dialog.getByRole("textbox", { name: "Name" }), { target: { value: "Heavy rotation" } });
  expect(savedBoard()!.panels![1].title).toBeUndefined();
  await act(async () => fireEvent.click(dialog.getByRole("button", { name: "Done" })));
  expect(savedBoard()!.panels![1]).toEqual({ id: "repeat", kind: "repeat", w: 6, h: 1, title: "Heavy rotation", period: "all" });
  expect(tile("Heavy rotation (All time)")).toBeTruthy();
  expect(panel("repeat")!.querySelector(".section-title")!.textContent).toBe("Heavy rotation");
});

it("removes a panel from its settings, and asks before Reset drops added ones", async () => {
  arrange({
    panels: [
      { id: "recent", kind: "recent", w: 2, h: 1 },
      { id: "stats", kind: "stats", w: 2, h: 1 },
      { id: "genres", kind: "genres", w: 2, h: 1 },
    ],
  });
  await renderHome("/?customize");
  await act(async () => fireEvent.click(tile("Your listening (Last 30 days)").getByRole("button", { name: /^Edit/ })));
  const settings = within(await screen.findByRole("dialog", { name: "Edit Your listening (Last 30 days)" }));
  await act(async () => fireEvent.click(settings.getByRole("button", { name: "Remove panel" })));
  expect(order()).toEqual(["recent", "genres"]);
  expect(savedBoard()!.panels!.map((p) => p.id)).toEqual(["recent", "genres"]);
  // Focus goes to the panel after it.
  expect(document.activeElement).toBe(within(panel("genres")!).getByRole("button", { name: /^Move/ }));

  const bar = within(screen.getByRole("region", { name: "Customize Home" }));
  await act(async () => fireEvent.click(bar.getByRole("button", { name: "Reset" })));
  const confirm = within(await screen.findByRole("dialog", { name: "Reset Home?" }));
  expect(confirm.getByText(/the 1 panel you added \(\s*Top genres \(Last 30 days\)\) is removed/)).toBeTruthy();
  await act(async () => fireEvent.click(confirm.getByRole("button", { name: "Cancel" })));
  expect(savedBoard()!.panels!.map((p) => p.id)).toEqual(["recent", "genres"]);

  await act(async () => fireEvent.click(bar.getByRole("button", { name: "Reset" })));
  const again = within(await screen.findByRole("dialog", { name: "Reset Home?" }));
  await act(async () => fireEvent.click(again.getByRole("button", { name: "Reset Home" })));
  expect(savedBoard()).toBeUndefined();
  expect(order()).toEqual(["resume", "repeat", "recent", "favorites", "albums", "playlists", "artists"]);
});

it("offers a way back when every panel was removed", async () => {
  arrange({ panels: [] });
  await renderHome();
  expect(screen.getByText("There are no panels on Home.")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Customize Home" }));
  expect(screen.getByRole("button", { name: "Add panel" })).toBeTruthy();
});

it("sizes one request for the newest tracks for Albums and Recently added together", async () => {
  mock.tracks.mockResolvedValue([track("n1", "Hana Okoro", { album_id: "al-1", album_title: "Weather" })]);
  arrange({ panels: [{ id: "albums", kind: "albums", w: 3, h: 1 }, { id: "added", kind: "added", w: 3, h: 1 }] });
  await renderHome();
  expect(order()).toEqual(["albums", "added"]);
  expect(mock.tracks).toHaveBeenCalledTimes(1);
  expect(mock.tracks).toHaveBeenCalledWith(expect.objectContaining({ limit: 80 }));
});

it("shows a period's error once, in the first panel drawing on it", async () => {
  mock.replay.mockRejectedValue(new Error("offline"));
  arrange({
    panels: [
      { id: "stats", kind: "stats", w: 2, h: 1, period: "this-month" },
      { id: "genres", kind: "genres", w: 2, h: 1, period: "this-month" },
      { id: "recent", kind: "recent", w: 2, h: 1 },
    ],
  });
  await renderHome();
  expect(order()).toEqual(["stats", "recent"]);
  expect(within(panel("stats")!).getByText("Could not load what you've played this month.")).toBeTruthy();
  expect(within(panel("stats")!).getByRole("button", { name: "Retry your listening" })).toBeTruthy();
});

it("shows a period's error in the first panel that has something, not an empty one before it", async () => {
  mock.replay.mockResolvedValue(replay([{ id: "a", plays: 9 }]));
  arrange({
    panels: [
      { id: "genres", kind: "genres", w: 2, h: 1 },
      { id: "repeat", kind: "repeat", w: 2, h: 1 },
    ],
  });
  await renderHome();
  // No genre tags: Top genres is empty and off the board.
  expect(order()).toEqual(["repeat"]);

  // A revisit whose refresh fails: On repeat still has the last answer, and
  // carries the error; the empty Top genres doesn't come back to show it.
  cleanup();
  mock.replay.mockRejectedValue(new Error("offline"));
  await renderHome();
  expect(order()).toEqual(["repeat"]);
  expect(within(panel("repeat")!).getByRole("button", { name: "Retry on repeat" })).toBeTruthy();
});

it("puts Jump back in's own name over the hero", async () => {
  arrange({ panels: [{ id: "resume", kind: "resume", w: 6, h: 1, title: "Where I left off" }] });
  await renderHome();
  expect(panel("resume")!.querySelector(".hero-eyebrow")!.textContent).toBe("Where I left off");
});

it("saves a typed name when the field loses focus, or when Escape closes the dialog", async () => {
  await renderHome("/?customize");
  await act(async () => fireEvent.click(tile("Recently played").getByRole("button", { name: /^Edit/ })));
  const dialog = within(await screen.findByRole("dialog", { name: "Edit Recently played" }));
  const name = dialog.getByRole("textbox", { name: "Name" });
  fireEvent.change(name, { target: { value: "Lately" } });
  await act(async () => fireEvent.blur(name));
  expect(savedBoard()!.panels!.find((p) => p.id === "recent")!.title).toBe("Lately");

  fireEvent.change(name, { target: { value: "Just now" } });
  await act(async () => fireEvent.keyDown(window, { key: "Escape" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(savedBoard()!.panels!.find((p) => p.id === "recent")!.title).toBe("Just now");
});

it("shows a deleted playlist's panel as empty while customizing, and says why", async () => {
  mock.playlists = [playlist("pl-1", "Late drives")];
  arrange({ panels: [{ id: "playlist", kind: "playlist", w: 6, h: 1, playlist: "pl-gone" }] });
  await renderHome("/?customize");
  const gonePanel = panel("playlist")!;
  expect(gonePanel.querySelectorAll(".board-placeholder")).toHaveLength(0);
  expect(gonePanel.querySelector('[aria-busy="true"]')).toBeNull();
  expect(tile("Playlist").getByText("Its playlist was deleted. Pick another in Edit.")).toBeTruthy();
  expect(mock.playlistTracks).not.toHaveBeenCalled();
});

it("says so when no panel has anything to show yet, rather than that they're hidden", async () => {
  mock.recent.mockResolvedValue([]);
  arrange({ panels: [{ id: "recent", kind: "recent", w: 3, h: 1 }, { id: "favorites", kind: "favorites", w: 3, h: 1 }] });
  await renderHome();
  expect(order()).toEqual([]);
  expect(screen.getByText("None of Home's panels has anything to show yet.")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Customize Home" })).toBeTruthy();
});

it("waits for the user's playlists before asking for a pinned one's tracks", async () => {
  mock.playlists = null;
  mock.playlistTracks.mockResolvedValue({ tracks: [{ ...track("p1", "Kestrel Bay"), track_id: "p1", position: 0 }] });
  arrange({
    panels: [
      { id: "playlist", kind: "playlist", w: 3, h: 1, playlist: "pl-1" },
      { id: "playlist-2", kind: "playlist", w: 3, h: 1, playlist: "pl-gone" },
    ],
  });
  const view = await renderHome();
  // Placeholders meanwhile, not an error.
  expect(mock.playlistTracks).not.toHaveBeenCalled();
  expect(panel("playlist")!.querySelectorAll(".board-placeholder").length).toBeGreaterThan(0);
  expect(screen.queryByText("Could not load the playlist.")).toBeNull();

  // The list lands without the deleted one: only the other is asked for.
  mock.playlists = [playlist("pl-1", "Late drives")];
  view.rerender();
  await act(async () => {});
  expect(mock.playlistTracks.mock.calls.map(([id]) => id)).toEqual(["pl-1"]);
  expect(order()).toEqual(["playlist"]);
});

it("says there's nothing to pick for a deleted playlist's panel when no playlists are left", async () => {
  arrange({ panels: [{ id: "playlist", kind: "playlist", w: 6, h: 1, playlist: "pl-gone" }] });
  await renderHome("/?customize");
  expect(tile("Playlist").getByText("Its playlist was deleted, and there's no other to pick.")).toBeTruthy();
  await act(async () => fireEvent.click(tile("Playlist").getByRole("button", { name: /^Edit/ })));
  const dialog = within(await screen.findByRole("dialog", { name: "Edit Playlist" }));
  expect(dialog.getByText("There are no playlists to show. Make one, or remove this panel.")).toBeTruthy();
  expect(dialog.queryByRole("combobox", { name: "Playlist" })).toBeNull();
});

it("asks for a pinned playlist anyway when the playlists list can't be had", async () => {
  mock.playlists = null;
  mock.playlistsFailed = true;
  mock.playlistTracks.mockResolvedValue({ tracks: [{ ...track("p1", "Kestrel Bay"), track_id: "p1", position: 0 }] });
  arrange({ panels: [{ id: "playlist", kind: "playlist", w: 6, h: 1, playlist: "pl-1" }] });
  const view = await renderHome();
  expect(mock.playlistTracks).toHaveBeenCalledWith("pl-1", 32, expect.anything());
  expect(within(panel("playlist")!).getByRole("button", { name: "Play Track p1" })).toBeTruthy();

  // Retrying the list doesn't empty the panel or ask for its tracks again.
  mock.playlistsFailed = false;
  view.rerender();
  await act(async () => {});
  expect(within(panel("playlist")!).getByRole("button", { name: "Play Track p1" })).toBeTruthy();
  expect(mock.playlistTracks).toHaveBeenCalledTimes(1);
});

it("says another playlist can't be picked while the list is unavailable, not that there are none", async () => {
  mock.playlists = null;
  mock.playlistsFailed = true;
  mock.playlistTracks.mockResolvedValue({ tracks: [] });
  arrange({ panels: [{ id: "playlist", kind: "playlist", w: 6, h: 1, playlist: "pl-1" }] });
  await renderHome("/?customize");
  await act(async () => fireEvent.click(tile("Playlist").getByRole("button", { name: /^Edit/ })));
  const dialog = within(await screen.findByRole("dialog", { name: "Edit Playlist" }));
  expect(dialog.getByText("Your playlists aren't available right now, so another can't be picked.")).toBeTruthy();
});

it("picks a playlist for a new Playlist panel once the list comes, even after Add panel opened", async () => {
  mock.playlists = null;
  const view = await renderHome("/?customize");
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Add panel" })));
  const dialog = await screen.findByRole("dialog", { name: "Add a panel" });
  const row = () => within(within(dialog).getByText("Playlist").closest("li")!);
  expect(row().getByText("Playlists aren't available right now")).toBeTruthy();

  mock.playlists = [playlist("pl-1", "Late drives"), playlist("pl-2", "Morning")];
  view.rerender();
  await act(async () => {});
  expect(row().getByRole("combobox", { name: "Playlist for the new Playlist panel" }).textContent).toContain("Late drives");
  await act(async () => fireEvent.click(row().getByRole("button", { name: "Add Playlist" })));
  expect(savedBoard()!.panels!.at(-1)).toMatchObject({ kind: "playlist", playlist: "pl-1" });
});

it("adds the playlist the user picks over the one it would start on", async () => {
  mock.playlists = [playlist("pl-1", "Late drives"), playlist("pl-2", "Morning")];
  await renderHome("/?customize");
  await act(async () => fireEvent.click(screen.getByRole("button", { name: "Add panel" })));
  const dialog = await screen.findByRole("dialog", { name: "Add a panel" });
  const row = within(within(dialog).getByText("Playlist").closest("li")!);
  await pick(row, "Playlist for the new Playlist panel", "Morning");
  await act(async () => fireEvent.click(row.getByRole("button", { name: "Add Playlist" })));
  expect(savedBoard()!.panels!.at(-1)).toMatchObject({ kind: "playlist", playlist: "pl-2" });
});

it("changes which playlist a Playlist panel shows from its settings", async () => {
  mock.playlists = [playlist("pl-1", "Late drives"), playlist("pl-2", "Morning")];
  mock.playlistTracks.mockResolvedValue({ tracks: [] });
  arrange({ panels: [{ id: "playlist", kind: "playlist", w: 6, h: 1, playlist: "pl-1" }] });
  await renderHome("/?customize");
  await act(async () => fireEvent.click(tile("Late drives").getByRole("button", { name: /^Edit/ })));
  const dialog = within(await screen.findByRole("dialog", { name: "Edit Late drives" }));
  await pick(dialog, "Playlist", "Morning");
  expect(savedBoard()!.panels![0]).toMatchObject({ playlist: "pl-2" });
  expect(panel("playlist")!.querySelector(".section-title")!.textContent).toBe("Morning");
  expect(mock.playlistTracks.mock.calls.map(([id]) => id)).toEqual(["pl-1", "pl-2"]);
});

it("starts a second On repeat on another period, and names it by its period throughout", async () => {
  await renderHome("/?customize");
  const bar = within(screen.getByRole("region", { name: "Customize Home" }));
  await act(async () => fireEvent.click(bar.getByRole("button", { name: "Add panel" })));
  const dialog = await screen.findByRole("dialog", { name: "Add a panel" });
  const row = within(within(dialog).getByText("On repeat").closest("li")!);
  // The default board shows the last 30 days already.
  expect(row.getByRole("combobox", { name: "Period for On repeat" }).textContent).toContain("This year");
  await act(async () => fireEvent.click(row.getByRole("button", { name: "Add On repeat" })));
  expect(savedBoard()!.panels!.at(-1)).toMatchObject({ id: "repeat-2", period: "this-year" });

  const added = tile("On repeat (This year)");
  fireEvent.click(added.getByRole("button", { name: /^Move\s*On repeat \(This year\)$/ }));
  expect(bar.getByText("Choose where On repeat (This year) goes.")).toBeTruthy();
  fireEvent.click(added.getByRole("button", { name: /^Cancel move/ }));

  fireEvent.click(added.getByRole("button", { name: /^Hide\s*On repeat \(This year\)$/ }));
  expect(bar.getByRole("status").textContent).toBe("On repeat (This year) hidden.");
  const chip = within(bar.getByRole("group", { name: "Hidden panels" })).getByRole("button", { name: "Show On repeat (This year)" });
  expect(chip.textContent).toBe("On repeat (This year)");
  fireEvent.click(chip);
  expect(bar.getByRole("status").textContent).toBe("On repeat (This year) shown.");

  await act(async () => fireEvent.click(bar.getByRole("button", { name: "Reset" })));
  const confirm = within(await screen.findByRole("dialog", { name: "Reset Home?" }));
  expect(confirm.getByText(/\(\s*On repeat \(This year\)\) is removed/)).toBeTruthy();
});

it("refreshes a shared rolling period after midnight and charts the new result", async () => {
  vi.useFakeTimers({ toFake: ["Date"], now: january });
  arrange({ panels: [
    { id: "stats", kind: "stats", w: 2, h: 1, period: "last-30" },
    { id: "activity", kind: "activity", w: 4, h: 1, period: "last-30" },
  ] });
  await renderHome();
  const next = new Date(january.getTime() + 86400000);
  vi.setSystemTime(next);
  mock.replay.mockResolvedValue(replay([{ id: "today", plays: 17 }], {
    activity: [{ bucket_start: "2027-01-16T00:00:00.000Z", plays: 17 }],
  }));
  await act(async () => { document.dispatchEvent(new Event("visibilitychange")); });
  expect(replayRequests().map(({ to }) => to)).toEqual([january.toISOString(), next.toISOString()]);
  expect(within(panel("activity")!).getByTitle(/17 plays/)).toBeTruthy();
  expect(panel("stats")!.textContent).toContain("Plays17");
});

it("offers retry for failed sources when Jump back in is the only panel", async () => {
  arrange({ panels: [{ id: "resume", kind: "resume", w: 6, h: 1 }] });
  mock.recent.mockRejectedValueOnce(new Error("offline"));
  mock.tracks.mockRejectedValueOnce(new Error("offline"));
  await renderHome();
  const hero = within(panel("resume")!);
  expect(hero.queryByText(/sections below/)).toBeNull();
  await act(async () => fireEvent.click(hero.getByRole("button", { name: /Retry/ })));
  expect(mock.recent).toHaveBeenCalledTimes(2);
  expect(mock.tracks).toHaveBeenCalledTimes(2);
  expect(hero.getByText("Track r1")).toBeTruthy();
});
