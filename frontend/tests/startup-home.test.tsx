import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Link, MemoryRouter, Route, Routes } from "react-router-dom";
import type { Playlist, ReplayData, TrackListItem } from "../src/api";
import { FavoritesProvider } from "../src/context/Favorites";
import { PlaylistsProvider, usePlaylists } from "../src/context/Playlists";
import { ThemeProvider } from "../src/context/Theme";
import Home from "../src/pages/Home";
import { clearResourceCache } from "../src/lib/resourceCache";

const mock = vi.hoisted(() => ({
  recent: vi.fn(), tracks: vi.fn(), favorites: vi.fn(), favoriteIds: vi.fn(), playlists: vi.fn(), replay: vi.fn(),
  auth: { status: "authed", me: { id: "user", username: "Listener", must_reset_password: false } },
}));
vi.mock("../../core/src/auth/auth-core", () => ({ useAuth: () => mock.auth }));
vi.mock("../../core/src/api", async (original) => ({
  ...await original<typeof import("../../core/src/api")>(),
  api: {
    listRecent: mock.recent, listTracks: mock.tracks, listPlaylists: mock.playlists, getReplay: mock.replay,
    listFavoritesPage: mock.favorites, favoriteSummary: async () => ({ ids: await mock.favoriteIds(), tracks: [] }),
  },
}));
vi.mock("../src/context/Player", () => ({ usePlayer: () => ({ play: vi.fn() }), usePlayerControls: () => ({ play: vi.fn() }) }));
vi.mock("../src/lib/useTrackContextMenu", () => ({ useTrackContextMenu: () => ({ bind: vi.fn(), menu: null }) }));
vi.mock("../src/components/MediaCard", () => ({
  default: ({ title }: { title: string }) => <div>{title}</div>,
  MediaCardPlaceholders: () => null,
}));
vi.mock("../src/components/PlaylistCard", () => ({ default: ({ playlist }: { playlist: Playlist }) => <div>{playlist.name}</div> }));

const emptyReplay: ReplayData = {
  summary: { total_plays: 0, total_ms: 0, unique_tracks: 0, unique_artists: 0 },
  top_tracks: [], top_artists: [], top_albums: [], top_genres: [], activity: [], bucket: "day", available_years: [],
};

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: Error) => void;
  const promise = new Promise<T>((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
}

function Sidebar() {
  const { data } = usePlaylists();
  return <aside>{data?.map((playlist) => <span key={playlist.id}>{playlist.name}</span>)}</aside>;
}

function renderHome() {
  return render(
    <MemoryRouter>
      <ThemeProvider>
        <FavoritesProvider>
          <PlaylistsProvider>
            <Sidebar />
            <Link to="/library">Away</Link><Link to="/">Home</Link>
            <Routes><Route path="/" element={<Home />} /><Route path="/library" element={<div>Library</div>} /></Routes>
          </PlaylistsProvider>
        </FavoritesProvider>
      </ThemeProvider>
    </MemoryRouter>,
  );
}

beforeEach(() => {
  vi.clearAllMocks();
  clearResourceCache();
  for (const fn of [mock.recent, mock.tracks, mock.favorites, mock.favoriteIds, mock.playlists]) fn.mockResolvedValue([]);
  mock.replay.mockResolvedValue(emptyReplay);
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it("shows recent music before slower lists finish and shares the startup requests", async () => {
  const recent = deferred<TrackListItem[]>();
  const favorites = deferred<TrackListItem[]>();
  const playlists = deferred<Playlist[]>();
  mock.recent.mockReturnValue(recent.promise);
  mock.favorites.mockReturnValue(favorites.promise);
  mock.playlists.mockReturnValue(playlists.promise);
  renderHome();
  expect(screen.queryByText("Nothing ingested yet")).toBeNull();
  await act(async () => { recent.resolve([{ id: "track", title: "Ready to play", duration_ms: 180000 }]); });
  expect(screen.getByRole("heading", { name: "Ready to play" })).toBeTruthy();
  expect(screen.getByText("Loading playlists…")).toBeTruthy();
  expect(mock.favorites).toHaveBeenCalledTimes(1);
  expect(mock.playlists).toHaveBeenCalledTimes(1);
  await act(async () => { favorites.resolve([]); playlists.resolve([]); });
});

it("shows favorites from the first page alone, and asks for no more of a long list", async () => {
  mock.favorites.mockImplementation(async (limit: number) =>
    Array.from({ length: limit }, (_, i) => ({ id: `t${i}`, title: `Favorite ${i}`, duration_ms: 180000 })));
  mock.favoriteIds.mockReturnValue(deferred<string[]>().promise);
  renderHome();
  await act(async () => {});
  expect(screen.getByText("Favorite 0")).toBeTruthy();
  expect(mock.favorites).toHaveBeenCalledTimes(1);
  expect(mock.favoriteIds).toHaveBeenCalledTimes(1);
});

it("offers a retry for a failed section without discarding successful music", async () => {
  vi.spyOn(console, "warn").mockImplementation(() => {});
  mock.recent.mockResolvedValue([{ id: "track", title: "Still playable" }]);
  mock.favorites.mockRejectedValueOnce(new Error("offline"));
  renderHome();
  await act(async () => {});
  expect(screen.getByRole("heading", { name: "Still playable" })).toBeTruthy();
  const retry = screen.getByRole("button", { name: "Retry your favorites" });
  mock.favorites.mockResolvedValue([{ id: "favorite", title: "Recovered favorite" }]);
  mock.favoriteIds.mockResolvedValue(["favorite"]);
  await act(async () => { fireEvent.click(retry); });
  expect(screen.getByText("Recovered favorite")).toBeTruthy();
  expect(mock.favorites).toHaveBeenCalledTimes(2);
  expect(mock.recent).toHaveBeenCalledTimes(1);
});

it("revalidates shared lists when returning home after navigation", async () => {
  renderHome();
  await act(async () => {});
  expect(mock.playlists).toHaveBeenCalledTimes(1);
  expect(mock.favorites).toHaveBeenCalledTimes(1);
  await act(async () => { fireEvent.click(screen.getByText("Away")); });
  await act(async () => { fireEvent.click(screen.getByText("Home", { selector: "a" })); });
  expect(mock.playlists).toHaveBeenCalledTimes(2);
  expect(mock.favorites).toHaveBeenCalledTimes(2);
  expect(mock.favoriteIds).toHaveBeenCalledTimes(2);
});

it("keeps one shelf per populated list while revalidation is pending or fails", async () => {
  vi.spyOn(console, "warn").mockImplementation(() => {});
  mock.favorites.mockResolvedValueOnce([{ id: "favorite", title: "Saved favorite", duration_ms: 180000 }]);
  mock.favoriteIds.mockResolvedValue(["favorite"]);
  mock.playlists.mockResolvedValueOnce([{ id: "playlist", name: "Saved playlist" }]);
  renderHome();
  await act(async () => {});
  const favorites = deferred<TrackListItem[]>();
  const playlists = deferred<Playlist[]>();
  mock.favorites.mockReturnValueOnce(favorites.promise);
  mock.playlists.mockReturnValueOnce(playlists.promise);
  await act(async () => { fireEvent.click(screen.getByText("Away")); });
  await act(async () => { fireEvent.click(screen.getByText("Home", { selector: "a" })); });

  for (const title of ["Your favorites", "Playlists"]) {
    expect(screen.getAllByText(title, { exact: true })).toHaveLength(1);
  }
  expect(screen.getByText("Saved favorite")).toBeTruthy();
  expect(screen.getByText("Loading playlists…")).toBeTruthy();

  await act(async () => { favorites.reject(new Error("offline")); playlists.reject(new Error("offline")); });
  for (const title of ["Your favorites", "Playlists"]) {
    expect(screen.getAllByText(title, { exact: true })).toHaveLength(1);
  }
  expect(screen.getByText("Saved favorite")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Retry your favorites" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Retry playlists" })).toBeTruthy();
});
