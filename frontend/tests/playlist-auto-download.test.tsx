import { act, cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, type PlaylistTrackEntry } from "../src/api";
import { renderPage } from "./playlist-page";
import { claimResourceCache, clearResourceCache, readCache } from "../src/lib/resourceCache";
import { advanceAuthGeneration } from "../../core/src/api-transport";

const mock = vi.hoisted(() => ({
  getPlaylist: vi.fn(),
  checkPlaylistTidalQuality: vi.fn(),
  listPlaylistTracksIfChanged: vi.fn(),
  listCollaborators: vi.fn(),
  listTracks: vi.fn(),
  addPlaylistTracks: vi.fn(),
  updatePlaylist: vi.fn(),
  removePlaylistCover: vi.fn(),
  removePlaylistTrack: vi.fn(),
  setPlaylistTidalAutoDownload: vi.fn(),
}));
vi.mock("../../core/src/api", async (original) => ({
  ...(await original<typeof import("../../core/src/api")>()),
  api: mock,
}));
const auth = vi.hoisted(() => ({ me: { id: "u1", role: "admin" } }));
vi.mock("../src/context/Auth", () => ({ useAuth: () => auth }));
const playlists = vi.hoisted(() => ({ data: [{ id: "p1" }], reload: vi.fn(), update: vi.fn() }));
vi.mock("../src/context/Playlists", () => ({ usePlaylists: () => playlists }));
vi.mock("../src/pages/playlist/PlaylistTracksPanel", () => ({
  default: ({ onRemove }: { onRemove: (position: number) => void }) =>
    <button onClick={() => onRemove(0)}>Remove first track</button>,
}));

const NOW = Date.parse("2026-10-02T12:00:00Z");
const mix = {
  id: "p1", name: "Mix", visibility: "private", effective_role: "owner", owner_id: "u1", tidal_auto_download: true,
};
const tidalRows = ["A", "B"].map(
  (title, position) =>
    ({ position, track_id: `t-${title}`, title, duration_ms: 1000, source: "tidal" }) as PlaylistTrackEntry,
);

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(NOW);
  mock.getPlaylist.mockResolvedValue(mix);
  mock.listPlaylistTracksIfChanged.mockResolvedValue({ etag: "v1", data: { tracks: tidalRows, tidal_queued: 0 } });
  mock.listCollaborators.mockResolvedValue([]);
});
afterEach(() => {
  cleanup();
  auth.me.id = "u1";
  playlists.data = [{ id: "p1" }];
  vi.resetAllMocks();
  vi.useRealTimers();
  clearResourceCache();
  claimResourceCache(null);
});

async function rename() {
  fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
  fireEvent.change(screen.getByDisplayValue("Mix"), { target: { value: "Renamed" } });
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Save" })); });
}

it.each(["before the save answers", "during the reload"])(
  "updates the sidebar when leaving a cached playlist %s",
  async (when) => {
    await renderPage();
    cleanup();
    playlists.update.mockClear();
    // The edit starts from cached data before this visit's older read returns.
    let finishVisit!: () => void;
    mock.getPlaylist.mockImplementationOnce(() => new Promise((resolve) => {
      finishVisit = () => resolve(mix);
    }));
    await renderPage();
    let saved!: () => void;
    let refreshed!: () => void;
    mock.updatePlaylist.mockImplementationOnce(() => new Promise<void>((resolve) => { saved = resolve; }));
    mock.getPlaylist.mockImplementationOnce(() => new Promise((resolve) => {
      refreshed = () => resolve({ ...mix, name: "Renamed" });
    }));
    await rename();
    if (when === "before the save answers") cleanup();
    await act(async () => { saved(); });
    if (when === "during the reload") cleanup();
    expect(mock.getPlaylist).toHaveBeenCalledTimes(3);
    await act(async () => { refreshed(); });
    await act(async () => { finishVisit(); });
    expect(playlists.update).toHaveBeenCalledTimes(1);
    expect(playlists.update.mock.calls[0][0](playlists.data)).toMatchObject([{ name: "Renamed" }]);
  },
);

it.each(["cover", "auto-download"])("refreshes the sidebar after leaving mid-%s change", async (field) => {
  mock.getPlaylist.mockResolvedValueOnce({ ...mix, custom_cover: "old" });
  await renderPage();
  playlists.update.mockClear();
  fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
  const updated = field === "cover" ? mix : { ...mix, custom_cover: "old", tidal_auto_download: false };
  const change = field === "cover" ? mock.removePlaylistCover : mock.setPlaylistTidalAutoDownload;
  let saved!: () => void;
  change.mockImplementationOnce(() => new Promise((resolve) => { saved = () => resolve(updated); }));
  mock.getPlaylist.mockResolvedValueOnce(updated);
  fireEvent.click(field === "cover" ? screen.getByRole("button", { name: "Remove" }) : screen.getByRole("switch"));
  cleanup();
  await act(async () => { saved(); });
  expect(playlists.update).toHaveBeenCalledTimes(1);
  const row = playlists.update.mock.calls[0][0](playlists.data)[0];
  expect(row.custom_cover).toBe(field === "cover" ? undefined : "old");
  expect(row.tidal_auto_download).toBe(field === "cover");
});

it.each(["rename", "cover"])("updates the sidebar when a revisit finishes before a pending %s", async (field) => {
  mock.getPlaylist.mockResolvedValue({ ...mix, custom_cover: "old" });
  await renderPage();
  const updated = field === "rename" ? { ...mix, name: "Renamed", custom_cover: "old" } : mix;
  const change = field === "rename" ? mock.updatePlaylist : mock.removePlaylistCover;
  let saved!: () => void;
  change.mockImplementationOnce(() => new Promise((resolve) => { saved = () => resolve(updated); }));
  if (field === "rename") {
    await rename();
  } else {
    fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
    fireEvent.click(screen.getByRole("button", { name: "Remove" }));
  }
  cleanup();
  await renderPage();
  if (field === "cover") cleanup();
  playlists.update.mockClear();
  mock.getPlaylist.mockResolvedValue(updated);
  await act(async () => { saved(); });
  expect(playlists.update).toHaveBeenCalledTimes(1);
  const row = playlists.update.mock.calls[0][0](playlists.data)[0];
  expect(row.name).toBe(updated.name);
  expect(row.custom_cover).toBe(field === "cover" ? undefined : "old");
});

it.each(["revisit", "poll", "removal", "failed removal", "early failure"])(
  "updates the saved name when a %s changes the cache across navigation",
  async (event) => {
    const tracks = tidalRows.map((row) => ({ ...row, db_track_id: row.track_id }));
    mock.listPlaylistTracksIfChanged.mockResolvedValue({ etag: "v1", data: { tracks, tidal_queued: 1 } });
    await renderPage();
    let fail!: () => void;
    let saved!: () => void;
    let finishDetails!: () => void;
    let finishTracks!: () => void;
    const failed = event === "failed removal" || event === "early failure";
    if (failed) {
      mock.removePlaylistTrack.mockImplementationOnce(() => new Promise((_, reject) => {
        fail = () => reject(new TypeError("fetch failed"));
      }));
      await act(async () => { fireEvent.click(screen.getByText("Remove first track")); });
    }
    mock.updatePlaylist.mockImplementationOnce(() => new Promise<void>((resolve) => { saved = resolve; }));
    await rename();
    cleanup();
    if (event === "revisit") {
      // The revisit reads "Mix" now, but cannot commit until its tracks arrive.
      mock.listPlaylistTracksIfChanged.mockImplementationOnce(() => new Promise((resolve) => {
        finishTracks = () => resolve({ etag: "v1", data: null });
      }));
    }
    if (!failed) await renderPage();
    mock.getPlaylist.mockImplementationOnce(() => new Promise((resolve) => {
      finishDetails = () => resolve({ ...mix, name: "Renamed" });
    }));
    if (event === "early failure") await act(async () => { fail(); });
    await act(async () => { saved(); });
    if (event === "failed removal") await act(async () => { fail(); });
    if (failed) expect(readCache("playlist:p1")).toBeUndefined();
    if (event === "revisit") await act(async () => { finishTracks(); });
    if (event === "poll") {
      mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ etag: "v2", data: { tracks, tidal_queued: 0 } });
      await act(async () => { document.dispatchEvent(new Event("visibilitychange")); });
      expect(readCache("playlist:p1")).toMatchObject({ etag: "v2" });
    }
    if (event === "removal") {
      mock.removePlaylistTrack.mockResolvedValueOnce({ etag: "v2" });
      await act(async () => { fireEvent.click(screen.getByText("Remove first track")); });
      expect(readCache("playlist:p1")).toMatchObject({ etag: "v2" });
    }
    playlists.update.mockClear();
    await act(async () => { finishDetails(); });
    expect(playlists.update).toHaveBeenCalledTimes(1);
    expect(playlists.update.mock.calls[0][0](playlists.data)).toMatchObject([{ name: "Renamed" }]);
  },
);

it("discards a failed removal after leaving even if a quality check updated the cache", async () => {
  await renderPage();
  let fail!: () => void;
  mock.removePlaylistTrack.mockImplementationOnce(() => new Promise((_, reject) => {
    fail = () => reject(new TypeError("fetch failed"));
  }));
  await act(async () => { fireEvent.click(screen.getByText("Remove first track")); });
  mock.checkPlaylistTidalQuality.mockResolvedValueOnce({ total: 2, pending: 0, upgraded: 0, failed: 0 });
  fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Check for upgrades" })); });
  expect(mock.checkPlaylistTidalQuality).toHaveBeenCalledOnce();
  cleanup();
  await act(async () => { fail(); });
  expect(readCache("playlist:p1")).toBeUndefined();
});

it.each(["quality check", "second removal", "late quality check"])(
  "does not recache failed rows through a %s on a revisit",
  async (change) => {
    await renderPage();
    let fail!: () => void;
    mock.removePlaylistTrack.mockImplementationOnce(() => new Promise((_, reject) => {
      fail = () => reject(new TypeError("fetch failed"));
    }));
    const remove = () => act(async () => { fireEvent.click(screen.getByText("Remove first track")); });
    await remove();
    cleanup();
    mock.listPlaylistTracksIfChanged.mockImplementationOnce(() => new Promise(() => {}));
    await renderPage();
    mock.listPlaylistTracksIfChanged.mockRejectedValue(new TypeError("fetch failed"));
    if (change === "late quality check") await act(async () => { fail(); });
    if (change === "second removal") {
      mock.removePlaylistTrack.mockResolvedValueOnce(undefined);
      await remove();
      expect(mock.removePlaylistTrack).toHaveBeenCalledTimes(2);
    } else {
      mock.checkPlaylistTidalQuality.mockResolvedValueOnce({ total: 2, pending: 0, upgraded: 0, failed: 0 });
      fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
      await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Check for upgrades" })); });
      expect(mock.checkPlaylistTidalQuality).toHaveBeenCalledOnce();
    }
    cleanup();
    if (change !== "late quality check") await act(async () => { fail(); });
    expect(readCache<{ tracks: unknown }>("playlist:p1")?.tracks ?? null).toBeNull();
  },
);

it("can still load after an unsuccessful sign-out leaves the same page mounted", async () => {
  await renderPage();
  advanceAuthGeneration();
  playlists.update.mockClear();
  mock.getPlaylist.mockResolvedValue({ ...mix, name: "Renamed" });
  await rename();
  expect(playlists.update).toHaveBeenCalledTimes(1);
  expect(playlists.update.mock.calls[0][0](playlists.data)).toMatchObject([{ name: "Renamed" }]);
});

it.each(["pending", "failed"])("keeps a saved name and its seed rows across a %s refresh", async (mode) => {
  await renderPage();
  cleanup();
  if (mode === "pending") mock.listPlaylistTracksIfChanged.mockImplementation(() => new Promise(() => {}));
  else mock.listPlaylistTracksIfChanged.mockRejectedValue(new TypeError("fetch failed"));
  await renderPage();
  await rename();
  cleanup();
  await renderPage();
  expect(readCache("playlist:p1")).toMatchObject({
    playlist: { name: "Renamed" }, tracks: tidalRows, download: { tidal_queued: 0 }, etag: "v1",
  });
  fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
  fireEvent.change(screen.getByPlaceholderText("Optional"), { target: { value: "New description" } });
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Save" })); });
  expect(mock.updatePlaylist.mock.lastCall?.[1]).toMatchObject({ name: "Renamed", description: "New description" });
});

it("keeps a later rename without retaining rows from a failed removal", async () => {
  let fail!: () => void;
  await renderPage();
  mock.removePlaylistTrack.mockImplementationOnce(() => new Promise((_, reject) => {
    fail = () => reject(new TypeError("fetch failed"));
  }));
  await act(async () => { fireEvent.click(screen.getByText("Remove first track")); });
  cleanup();
  mock.listPlaylistTracksIfChanged.mockRejectedValue(new TypeError("fetch failed"));
  await renderPage();
  await rename();
  cleanup();
  await act(async () => { fail(); });
  expect(readCache("playlist:p1")).toMatchObject({ playlist: { name: "Renamed" }, tracks: null });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.lastCall?.[1]).toBeUndefined();
});

it.each(["first visit", "revisit"])("finishes a %s when sign-out fails during the read", async (visit) => {
  if (visit === "revisit") {
    await renderPage();
    cleanup();
  }
  let finish!: () => void;
  mock.getPlaylist.mockImplementationOnce(() => new Promise((resolve) => {
    finish = () => resolve({ ...mix, name: "Fresh" });
  }));
  await renderPage();
  advanceAuthGeneration();
  await act(async () => { finish(); });
  expect(screen.getAllByText("Fresh").length).toBeGreaterThan(0);
});

it("offers the edit receipt again after a failed reload and a confirming poll", async () => {
  const tracks = tidalRows.map((row) => ({ ...row, db_track_id: row.track_id }));
  mock.listPlaylistTracksIfChanged.mockResolvedValue({ etag: "v1", data: { tracks, tidal_queued: 1 } });
  await renderPage();
  mock.getPlaylist.mockRejectedValueOnce(new TypeError("fetch failed"));
  await rename();
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ etag: "v1", data: null });
  await act(async () => { document.dispatchEvent(new Event("visibilitychange")); });
  fireEvent.click(screen.getByRole("tab", { name: "Tracks" }));
  mock.removePlaylistTrack.mockResolvedValueOnce({ etag: "v2" });
  await act(async () => { fireEvent.click(screen.getByText("Remove first track")); });
  expect(mock.removePlaylistTrack.mock.calls[0][2]).toMatchObject({ base: "v1" });
  expect(mock.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(3);
});

it("ignores an older save's reload once a new visit has refreshed the sidebar", async () => {
  await renderPage();
  let finish!: () => void;
  mock.getPlaylist.mockImplementationOnce(() => new Promise((resolve) => {
    finish = () => resolve({ ...mix, name: "Renamed" });
  }));
  await rename();
  cleanup();
  mock.getPlaylist.mockResolvedValueOnce({ ...mix, name: "Newest" });
  await renderPage();
  playlists.update.mockClear();
  await act(async () => { finish(); });
  expect(playlists.update).not.toHaveBeenCalled();
  expect(readCache("playlist:p1")).toMatchObject({ playlist: { name: "Newest" } });
});

it("clears lost access after navigation, unless a newer visit has replaced the snapshot", async () => {
  await renderPage();
  cleanup();
  async function leaveDuringRead() {
    let deny!: () => void;
    mock.getPlaylist.mockImplementationOnce(() => new Promise((_, reject) => {
      deny = () => reject(new ApiError(404, "Gone"));
    }));
    await renderPage();
    cleanup();
    return deny;
  }
  const stale = await leaveDuringRead();
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ etag: "v2", data: { tracks: [] } });
  await renderPage();
  cleanup();
  await act(async () => { stale(); });
  expect(readCache("playlist:p1")).toMatchObject({ etag: "v2" });
  expect(playlists.reload).not.toHaveBeenCalled();

  const current = await leaveDuringRead();
  await act(async () => { current(); });
  expect(readCache("playlist:p1")).toBeUndefined();
  expect(playlists.reload).toHaveBeenCalledTimes(1);
});

it("doesn't follow up a previous account's save in a new session", async () => {
  claimResourceCache("u1");
  await renderPage();
  let saved!: () => void;
  mock.updatePlaylist.mockImplementationOnce(() => new Promise<void>((resolve) => { saved = resolve; }));
  await rename();
  cleanup();
  advanceAuthGeneration();
  auth.me.id = "u2";
  claimResourceCache("u2");
  mock.getPlaylist.mockResolvedValueOnce({ ...mix, name: "Other", owner_id: "u2" });
  await renderPage();
  playlists.update.mockClear();
  await act(async () => { saved(); });
  expect(mock.getPlaylist).toHaveBeenCalledTimes(2);
  expect(mock.listPlaylistTracksIfChanged.mock.calls[1][1]).toBeUndefined();
  expect(playlists.update).not.toHaveBeenCalled();
  expect(readCache("playlist:p1")).toMatchObject({ playlist: { name: "Other" } });
});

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
  const { signal } = mock.listPlaylistTracksIfChanged.mock.calls[1][2];
  expect(signal.aborted).toBe(false);
  cleanup();
  expect(signal.aborted).toBe(true);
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

it("lets the same playlist add tracks twice with a fresh selection", async () => {
  mock.listTracks.mockResolvedValue(["One", "Two"].map((title) => ({ id: title, title, duration_ms: 1 })));
  await renderPage();
  for (const title of ["One", "Two"]) {
    fireEvent.click(screen.getByRole("button", { name: "Add tracks" }));
    await act(async () => { await vi.advanceTimersByTimeAsync(250); });
    expect(screen.getByText("0 selected")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Cancel" }).hasAttribute("disabled")).toBe(false);
    fireEvent.click(screen.getByRole("checkbox", { name: new RegExp(title) }));
    await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Add 1" })); });
    expect(mock.addPlaylistTracks).toHaveBeenLastCalledWith("p1", [title]);
    await act(async () => { await vi.advanceTimersByTimeAsync(300); });
  }
});

it.each([false, true])("shows a collaborator read failure and retries it with cached rows = %s", async (cached) => {
  const collaborator = { user_id: "u2", username: "Sam", role: "editor", status: "accepted", invited_at: "2026-01-01" };
  if (cached) {
    mock.listCollaborators.mockResolvedValueOnce([collaborator]);
    await renderPage();
    cleanup();
    // With a known owner in the sidebar this visit starts both reads together.
    playlists.data = [mix];
  }
  mock.listCollaborators.mockRejectedValueOnce(new Error()).mockResolvedValueOnce([{ ...collaborator, username: "Taylor" }]);
  await renderPage();
  fireEvent.click(screen.getByRole("tab", { name: /Collaborators/ }));
  expect(screen.getByRole("alert").textContent).toMatch(/load collaborators/i);
  expect(!!screen.queryByText("Sam")).toBe(cached);
  expect(screen.queryByText("No collaborators yet.")).toBeNull();
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Try again" })); });
  expect(screen.getByText("Taylor")).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
});

it("describes the same cover fallback as the sidebar when only the second track has an album", async () => {
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    data: { tracks: [tidalRows[0], { ...tidalRows[1], album_id: "album" }] },
  });
  await renderPage();
  expect(playlists.update.mock.calls.at(-1)?.[0](playlists.data)).toMatchObject([
    { cover: { track_id: "t-B", album_id: "album" } },
  ]);
  fireEvent.click(screen.getByRole("tab", { name: "Settings" }));
  expect(screen.getByText(/first track with an album/i)).toBeTruthy();
});
