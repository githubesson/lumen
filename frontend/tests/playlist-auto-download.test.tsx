import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { PlaylistTrackEntry } from "../src/api";
import PlaylistDetail from "../src/pages/PlaylistDetail";
import { ConfirmProvider } from "../src/context/Confirm";
import { clearResourceCache, readCache } from "../src/lib/resourceCache";

const mock = vi.hoisted(() => ({
  getPlaylist: vi.fn(),
  checkPlaylistTidalQuality: vi.fn(),
  listPlaylistTracksIfChanged: vi.fn(),
  listCollaborators: vi.fn(),
}));
vi.mock("../../core/src/api", async (original) => ({
  ...(await original<typeof import("../../core/src/api")>()),
  api: mock,
}));
const auth = vi.hoisted(() => ({ me: { id: "u1", role: "admin" } }));
vi.mock("../src/context/Auth", () => ({ useAuth: () => auth }));
const controls = vi.hoisted(() => ({ play: () => {}, shuffle: false }));
vi.mock("../src/context/Player", () => ({ usePlayer: () => controls, usePlayerControls: () => controls }));
const favorites = vi.hoisted(() => ({ isFavorite: () => false, toggle: () => Promise.resolve() }));
vi.mock("../src/context/Favorites", () => ({ useFavorites: () => favorites }));
const playlists = vi.hoisted(() => ({ data: [{ id: "p1" }], reload: () => Promise.resolve(), update: vi.fn() }));
vi.mock("../src/context/Playlists", () => ({ usePlaylists: () => playlists }));
vi.mock("../src/lib/keybindings", async (original) => ({
  ...(await original<typeof import("../src/lib/keybindings")>()),
  useKey: () => {},
  useModalKeyScope: () => {},
}));
vi.mock("../src/pages/playlist/PlaylistTracksPanel", () => ({ default: () => null }));

const NOW = Date.parse("2026-10-02T12:00:00Z");
const tidalRows = ["A", "B"].map(
  (title, position) =>
    ({ position, track_id: `t-${title}`, title, duration_ms: 1000, source: "tidal" }) as PlaylistTrackEntry,
);

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(NOW);
  mock.getPlaylist.mockResolvedValue({
    id: "p1",
    name: "Mix",
    visibility: "private",
    effective_role: "owner",
    owner_id: "u1",
    tidal_auto_download: true,
  });
  mock.listCollaborators.mockResolvedValue([]);
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  vi.useRealTimers();
  clearResourceCache();
});

async function renderPage() {
  render(
    <MemoryRouter initialEntries={["/playlists/p1"]}>
      <Routes><Route path="/playlists/:id" element={<PlaylistDetail />} /></Routes>
    </MemoryRouter>,
    { wrapper: ConfirmProvider },
  );
  await act(async () => {});
}

it("revalidates tracks separately from the playlist, its cover and collaborators", async () => {
  const tracks = [{ ...tidalRows[0], db_track_id: "db-A", album_id: "album" }];
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    etag: 'W/"v1"', data: { tracks, tidal_queued: 1 },
  });
  await renderPage();
  cleanup();

  mock.getPlaylist.mockResolvedValueOnce({
    id: "p1", name: "Renamed", visibility: "collaborative", effective_role: "editor", tidal_auto_download: true,
  });
  mock.listCollaborators.mockResolvedValueOnce([{ user_id: "u2", username: "Sam" }]);
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ etag: '"v1"', data: null });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls[1][1]).toBe('W/"v1"');
  expect(screen.getByText("Renamed")).toBeTruthy();
  expect(screen.getByRole("tab", { name: /Collaborators\s*1/ })).toBeTruthy();
  expect(screen.getByText("1 queued for download")).toBeTruthy();
  expect(playlists.update.mock.calls.at(-1)?.[0](playlists.data)).toMatchObject([
    { name: "Renamed", cover: { track_id: "db-A", album_id: "album" } },
  ]);
  expect(readCache<{ tracks: unknown }>("playlist:p1")?.tracks).toBe(tracks);

  // Only progress changed. The next visit must confirm the new answer.
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    etag: '"v2"', data: { tracks: [...tracks], tidal_queued: 0 },
  });
  await act(async () => { vi.advanceTimersByTime(20_000); });
  expect(mock.listPlaylistTracksIfChanged.mock.calls[2][1]).toBe('"v1"');
  cleanup();
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ data: null });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls[3][1]).toBe('"v2"');
  expect(screen.queryByText(/queued for download/)).toBeNull();
  await act(async () => { vi.advanceTimersByTime(60_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(4);
});

it("waits for confirmation before showing cached progress and resuming quality checks", async () => {
  const check = { total: 1, pending: 1, upgraded: 0, failed: 0 };
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    etag: "v1", data: { tracks: [], tidal_queued: 0, tidal_quality_check: check },
  });
  await renderPage();
  cleanup();
  let confirm!: () => void;
  mock.listPlaylistTracksIfChanged.mockImplementationOnce(() => new Promise((resolve) => {
    confirm = () => resolve({ data: null });
  }));
  await renderPage();
  fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
  expect(screen.queryByText("Checking…")).toBeNull();
  await act(async () => { vi.advanceTimersByTime(60_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(2);
  await act(async () => { confirm(); });
  expect(screen.getByRole("button", { name: "Checking…" })).toBeTruthy();
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    etag: "v2", data: { tracks: [], tidal_quality_check: { ...check, pending: 0, upgraded: 1 } },
  });
  await act(async () => { vi.advanceTimersByTime(20_000); });
  expect(screen.getByText(/1 upgraded/)).toBeTruthy();
});

it("keeps polls out of a foreground reload that is waiting for collaborators", async () => {
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    etag: "v1", data: { tracks: tidalRows, tidal_queued: 1 },
  });
  await renderPage();
  const check = { total: 1, pending: 1, upgraded: 0, failed: 0 };
  mock.checkPlaylistTidalQuality.mockResolvedValueOnce(check);
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    etag: "v2", data: { tracks: tidalRows, tidal_queued: 0, tidal_quality_check: check },
  });
  let finish!: () => void;
  mock.listCollaborators.mockImplementationOnce(() => new Promise((resolve) => {
    finish = () => resolve([]);
  }));
  fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Check for upgrades" })); });
  await act(async () => { document.dispatchEvent(new Event("visibilitychange")); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(2);
  expect(readCache<{ etag?: string }>("playlist:p1")?.etag).toBeUndefined();
  await act(async () => { finish(); });
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ data: null });
  await act(async () => { document.dispatchEvent(new Event("visibilitychange")); });
  expect(mock.listPlaylistTracksIfChanged.mock.calls[2][1]).toBe("v2");
});

it("refetches every 20 s while the server has entries queued", async () => {
  mock.listPlaylistTracksIfChanged.mockResolvedValue({
    etag: "v1",
    data: { tracks: tidalRows, tidal_queued: 1 },
  });
  await renderPage();
  expect(screen.getByText("1 queued for download")).toBeTruthy();

  await act(async () => { vi.advanceTimersByTime(20_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(2);
  expect(mock.listPlaylistTracksIfChanged.mock.calls[1].slice(0, 2)).toEqual(["p1", "v1"]);
});

it("doesn't count failed downloads as queued, and looks again when their retry is due", async () => {
  mock.listPlaylistTracksIfChanged.mockResolvedValue({
    etag: "v1",
    data: { tracks: tidalRows, tidal_queued: 0, tidal_retry_at: new Date(NOW + 3_600_000).toISOString() },
  });
  await renderPage();
  expect(screen.queryByText(/queued for download/)).toBeNull();

  await act(async () => { vi.advanceTimersByTime(60_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(1);

  // Unchanged (304): the retry is due now, so it keeps looking every 20 s.
  mock.listPlaylistTracksIfChanged.mockResolvedValue({ etag: "v1", data: null });
  await act(async () => { vi.advanceTimersByTime(3_600_000 - 60_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(2);
  await act(async () => { vi.advanceTimersByTime(20_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(3);
});

it("stops refetching once nothing is queued or waiting", async () => {
  mock.listPlaylistTracksIfChanged.mockResolvedValue({
    etag: "v1",
    data: { tracks: tidalRows, tidal_queued: 0 },
  });
  await renderPage();
  await act(async () => { vi.advanceTimersByTime(120_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(1);
});

it("stops polling when the page goes away mid-read", async () => {
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    etag: "v1",
    data: { tracks: tidalRows, tidal_queued: 1 },
  });
  // The next read is still out when the page unmounts; it settles on abort.
  mock.listPlaylistTracksIfChanged.mockImplementation(
    (_id: string, _etag: string, { signal }: { signal: AbortSignal }) =>
      new Promise((_resolve, reject) => {
        signal.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")));
      }),
  );
  await renderPage();
  await act(async () => { vi.advanceTimersByTime(20_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(2);

  cleanup();
  // Let the aborted read settle before the clock moves on.
  await act(async () => {});
  for (let i = 0; i < 6; i++) await act(async () => { vi.advanceTimersByTime(20_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(2);
});

it("checks saved tracks from Settings and polls until the server reports the upgrades", async () => {
  const check = { total: 2, pending: 2, upgraded: 0, failed: 0 };
  mock.checkPlaylistTidalQuality.mockResolvedValue(check);
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    etag: "v1", data: { tracks: [], tidal_queued: 0 },
  }).mockResolvedValueOnce({
    etag: "v2", data: { tracks: [], tidal_queued: 0, tidal_quality_check: check },
  }).mockResolvedValue({
    etag: "v3", data: { tracks: [], tidal_queued: 0, tidal_quality_check: { ...check, pending: 0, upgraded: 1 } },
  });
  await renderPage();
  fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Check for upgrades" })); });
  expect(mock.checkPlaylistTidalQuality).toHaveBeenCalledWith("p1");
  expect(screen.getByRole("button", { name: "Checking…" }).hasAttribute("disabled")).toBe(true);
  await act(async () => { vi.advanceTimersByTime(20_000); });
  expect(screen.getByText(/1 upgraded/)).toBeTruthy();
  await act(async () => { vi.advanceTimersByTime(20_000); });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(3);
});

it("hides quality checks until server auto-download is enabled", async () => {
  mock.getPlaylist.mockResolvedValue({ id: "p1", name: "Mix", effective_role: "owner", owner_id: "u1" });
  mock.listPlaylistTracksIfChanged.mockResolvedValue({ data: { tracks: [] } });
  await renderPage();
  fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
  expect(screen.queryByText("Check for upgrades")).toBeNull();
});
