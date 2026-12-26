import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, type PlaylistTrackEntry } from "../src/api";
import PlaylistDetail from "../src/pages/PlaylistDetail";
import { ConfirmProvider } from "../src/context/Confirm";
import { claimResourceCache, clearResourceCache, readCache, writeCache } from "../src/lib/resourceCache";

const mock = vi.hoisted(() => ({
  getPlaylist: vi.fn(),
  listPlaylistTracksIfChanged: vi.fn(),
  removePlaylistTrack: vi.fn(),
  listCollaborators: vi.fn(),
}));
vi.mock("../../core/src/api", async (original) => ({
  ...(await original<typeof import("../../core/src/api")>()),
  api: mock,
}));
const auth = vi.hoisted(() => ({ me: { id: "u1", role: "user" } }));
vi.mock("../src/context/Auth", () => ({ useAuth: () => auth }));
const controls = vi.hoisted(() => ({ play: () => {}, shuffle: false }));
vi.mock("../src/context/Player", () => ({ usePlayer: () => controls, usePlayerControls: () => controls }));
const favorites = vi.hoisted(() => ({ isFavorite: () => false, toggle: () => Promise.resolve() }));
vi.mock("../src/context/Favorites", () => ({ useFavorites: () => favorites }));
const playlists = vi.hoisted(() => ({ data: null, reload: () => Promise.resolve(), update: () => {} }));
vi.mock("../src/context/Playlists", () => ({ usePlaylists: () => playlists }));
vi.mock("../src/lib/keybindings", async (original) => ({
  ...(await original<typeof import("../src/lib/keybindings")>()),
  useKey: () => {},
  useModalKeyScope: () => {},
}));
vi.mock("../src/pages/playlist/PlaylistTracksPanel", () => ({
  default: ({ tracks, onRemove }: { tracks: PlaylistTrackEntry[]; onRemove: (position: number) => void }) => (
    <ul>
      {tracks.map((t) => (
        <li key={t.track_id}>
          <button type="button" onClick={() => onRemove(t.position)}>Remove {t.title}</button>
        </li>
      ))}
    </ul>
  ),
}));

const rows = (titles: string[]) =>
  titles.map((title, position) => ({ position, track_id: `t-${title}`, db_track_id: `db-${title}`, title, duration_ms: 1000, source: "local" }) as PlaylistTrackEntry);

beforeEach(() => {
  mock.getPlaylist.mockResolvedValue({ id: "p1", name: "Mix", visibility: "private", effective_role: "owner", owner_id: "u1" });
  mock.listPlaylistTracksIfChanged.mockResolvedValue({ etag: "v1", data: { tracks: rows(["A", "B", "C"]) } });
  mock.listCollaborators.mockResolvedValue([]);
});
afterEach(() => { cleanup(); vi.clearAllMocks(); clearResourceCache(); });

async function renderPage() {
  render(
    <MemoryRouter initialEntries={["/playlists/p1"]}>
      <Routes><Route path="/playlists/:id" element={<PlaylistDetail />} /></Routes>
    </MemoryRouter>,
    { wrapper: ConfirmProvider },
  );
  await act(async () => {});
}

it("queues a second remove behind one still in flight instead of dropping it", async () => {
  let finishFirst!: () => void;
  mock.removePlaylistTrack
    .mockImplementationOnce(() => new Promise<void>((resolve) => { finishFirst = resolve; }))
    .mockResolvedValueOnce(undefined);
  await renderPage();

  fireEvent.click(screen.getByRole("button", { name: "Remove A" }));
  // Optimistic: B moved up to position 0, so its remove targets 0 after A's.
  fireEvent.click(screen.getByRole("button", { name: "Remove B" }));
  await act(async () => {});
  expect(mock.removePlaylistTrack).toHaveBeenCalledTimes(1);

  mock.listPlaylistTracksIfChanged.mockResolvedValue({ etag: "v3", data: { tracks: rows(["C"]) } });
  await act(async () => { finishFirst(); });
  expect(mock.removePlaylistTrack.mock.calls).toEqual([["p1", 0, { track: "db-A" }], ["p1", 0, { track: "db-B" }]]);
  expect(screen.queryByRole("button", { name: "Remove B" })).toBeNull();
  expect(screen.getByRole("button", { name: "Remove C" })).toBeTruthy();
});

it("addresses a queued remove by the position the server will have given the row", async () => {
  // Position 1 belongs to a row this viewer can't see (another user's
  // personal upload). Removing A shifts it and B up one on the server, so the
  // queued remove of B has to target 1, not B's index 0 (the hidden row).
  mock.listPlaylistTracksIfChanged.mockResolvedValue({
    etag: "v1",
    data: {
      tracks: [
        { position: 0, track_id: "t-A", db_track_id: "db-A", title: "A", duration_ms: 1000, source: "local" },
        { position: 2, track_id: "t-B", db_track_id: "db-B", title: "B", duration_ms: 1000, source: "local" },
        { position: 3, track_id: "t-C", db_track_id: "db-C", title: "C", duration_ms: 1000, source: "local" },
      ] as PlaylistTrackEntry[],
    },
  });
  let finishFirst!: () => void;
  mock.removePlaylistTrack
    .mockImplementationOnce(() => new Promise<void>((resolve) => { finishFirst = resolve; }))
    .mockResolvedValueOnce(undefined);
  await renderPage();

  fireEvent.click(screen.getByRole("button", { name: "Remove A" }));
  fireEvent.click(screen.getByRole("button", { name: "Remove B" }));
  await act(async () => {});
  await act(async () => { finishFirst(); });
  expect(mock.removePlaylistTrack.mock.calls).toEqual([["p1", 0, { track: "db-A" }], ["p1", 1, { track: "db-B" }]]);
});

it("discards edits queued behind a failed one and reloads the server's rows", async () => {
  let failFirst!: (error: Error) => void;
  mock.removePlaylistTrack.mockImplementationOnce(
    () => new Promise<void>((_, reject) => { failFirst = reject; }),
  );
  await renderPage();

  fireEvent.click(screen.getByRole("button", { name: "Remove A" }));
  fireEvent.click(screen.getByRole("button", { name: "Remove B" }));
  await act(async () => {});
  await act(async () => { failFirst(new Error("nope")); });

  expect(mock.removePlaylistTrack).toHaveBeenCalledTimes(1);
  expect(screen.getByRole("button", { name: "Remove A" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Remove B" })).toBeTruthy();
  expect(await screen.findByText("Failed to remove track.")).toBeTruthy();
});

it("shows the playlist as it is now when the song has moved since", async () => {
  mock.removePlaylistTrack.mockRejectedValueOnce(
    new ApiError(409, "This playlist has changed. Check it and try again."),
  );
  await renderPage();

  // Someone else added a song at the top meanwhile.
  mock.listPlaylistTracksIfChanged.mockResolvedValue({ etag: "v2", data: { tracks: rows(["New", "A", "B", "C"]) } });
  fireEvent.click(screen.getByRole("button", { name: "Remove A" }));
  expect(await screen.findByText("This playlist has changed. Check it and try again.")).toBeTruthy();
  expect(mock.removePlaylistTrack.mock.calls).toEqual([["p1", 0, { track: "db-A" }]]);
  expect(screen.getByRole("button", { name: "Remove New" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Remove A" })).toBeTruthy();
});

it("drops the cached rows when an edit fails after leaving the page", async () => {
  let failRemove!: (error: Error) => void;
  mock.removePlaylistTrack.mockImplementationOnce(() => new Promise<void>((_, reject) => { failRemove = reject; }));
  const { unmount } = render(
    <MemoryRouter initialEntries={["/playlists/p1"]}>
      <Routes><Route path="/playlists/:id" element={<PlaylistDetail />} /></Routes>
    </MemoryRouter>,
    { wrapper: ConfirmProvider },
  );
  await act(async () => {});
  fireEvent.click(screen.getByRole("button", { name: "Remove A" }));
  await act(async () => {});
  expect(readCache<{ tracks: unknown[] }>("playlist:p1")?.tracks).toHaveLength(2);
  unmount();
  await act(async () => { failRemove(new Error("nope")); });
  expect(readCache("playlist:p1")).toBeUndefined();
});

it("keeps a revisit that verified optimistic rows before the edit response was lost", async () => {
  let fail!: () => void;
  mock.removePlaylistTrack.mockImplementationOnce(() => new Promise((_, reject) => {
    fail = () => reject(new TypeError("fetch failed"));
  }));
  await renderPage();
  await act(async () => { fireEvent.click(screen.getByText("Remove C")); });
  cleanup();

  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ etag: "v2", data: { tracks: rows(["A", "B"]) } });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls[1][1]).toBeUndefined();
  await act(async () => { fail(); });
  expect(readCache("playlist:p1")).toMatchObject({ etag: "v2" });
});

it("replaces a cached snapshot when play counts or hidden positions change", async () => {
  await renderPage();
  cleanup();
  const [a, b, c] = rows(["A", "B", "C"]);
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({
    etag: "v2", data: { tracks: [{ ...a, play_count: 7 }, b, { ...c, position: 4 }] },
  });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls[1][1]).toBe("v1");
  cleanup();
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ etag: "v2", data: null });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls[2][1]).toBe("v2");
  expect(readCache("playlist:p1")).toMatchObject({
    tracks: [{ play_count: 7 }, { title: "B" }, { position: 4 }],
  });
  mock.removePlaylistTrack.mockResolvedValueOnce(undefined);
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Remove C" })); });
  expect(mock.removePlaylistTrack.mock.calls[0][1]).toBe(4);
});

it("keeps a failed refresh visible, but drops the snapshot when access is lost", async () => {
  await renderPage();
  cleanup();
  mock.listPlaylistTracksIfChanged.mockRejectedValueOnce(new TypeError("fetch failed"));
  await renderPage();
  expect(screen.getByText("Failed to load playlist.")).toBeTruthy();
  expect(screen.getByText("Remove A")).toBeTruthy();
  cleanup();
  mock.getPlaylist.mockRejectedValueOnce(new ApiError(404, "Gone"));
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ data: null });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls[2][1]).toBe("v1");
  expect(screen.getByText(/no longer have access/)).toBeTruthy();
  expect(screen.queryByText("Remove A")).toBeNull();
  expect(readCache("playlist:p1")).toBeUndefined();
});

it("never validates incomplete or untagged rows and bounds recovery from an unexpected 304", async () => {
  writeCache("playlist:p1", {
    playlist: { id: "p1", name: "Mix" }, tracks: rows(["A"]), collabs: [], etag: "incomplete",
  });
  mock.listPlaylistTracksIfChanged
    .mockResolvedValueOnce({ data: null })
    .mockResolvedValueOnce({ data: { tracks: rows(["B"]) } });
  await renderPage();
  expect(screen.getByText("Remove B")).toBeTruthy();
  cleanup();
  mock.listPlaylistTracksIfChanged.mockResolvedValue({ data: null });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls.map((call) => call[1])).toEqual([
    undefined, undefined, undefined, undefined,
  ]);
  expect(screen.getByText("Failed to load playlist.")).toBeTruthy();
  expect(screen.getByText("Remove B")).toBeTruthy();
});

it("doesn't use a 304 with a different tag to relabel cached rows", async () => {
  await renderPage();
  cleanup();
  mock.listPlaylistTracksIfChanged
    .mockResolvedValueOnce({ etag: "other", data: null })
    .mockResolvedValueOnce({ etag: "v2", data: { tracks: rows(["New"]) } });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls[2][1]).toBeUndefined();
  expect(screen.getByText("Remove New")).toBeTruthy();
});

it("keeps an old account's late response from evicting the next account's rows", async () => {
  claimResourceCache("u1");
  await renderPage();
  cleanup();
  let deny!: () => void;
  mock.getPlaylist.mockImplementationOnce(() => new Promise((_, reject) => {
    deny = () => reject(new ApiError(404, "Gone"));
  }));
  await renderPage();
  cleanup();
  claimResourceCache("u2");
  mock.listPlaylistTracksIfChanged.mockResolvedValueOnce({ etag: "other", data: { tracks: rows(["New"]) } });
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls[2][1]).toBeUndefined();
  await act(async () => { deny(); });
  expect(readCache("playlist:p1")).toMatchObject({ etag: "other", tracks: [{ title: "New" }] });
  claimResourceCache(null);
});

it("ignores a late 304 after an edit and never validates optimistic rows", async () => {
  await renderPage();
  cleanup();
  let finish!: () => void;
  mock.listPlaylistTracksIfChanged.mockImplementationOnce(() => new Promise((resolve) => {
    finish = () => resolve({ etag: "v1", data: null });
  }));
  await renderPage();
  mock.removePlaylistTrack.mockResolvedValueOnce(undefined);
  mock.listPlaylistTracksIfChanged.mockRejectedValueOnce(new TypeError("fetch failed"));
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Remove A" })); });
  await act(async () => { finish(); });
  expect(screen.queryByText("Remove A")).toBeNull();
  cleanup();
  await renderPage();
  expect(mock.listPlaylistTracksIfChanged.mock.calls.map((call) => call[1])).toEqual([
    undefined, "v1", undefined, undefined,
  ]);
  expect(screen.getByText("Remove A")).toBeTruthy();
});

it("reloads details and collaborators when an edit supersedes the mount load", async () => {
  writeCache("playlist:p1", {
    playlist: { id: "p1", name: "Mix", visibility: "private", effective_role: "owner", owner_id: "u1" },
    tracks: rows(["A", "B", "C"]),
    collabs: [],
  });
  let finishMountLoad!: () => void;
  mock.getPlaylist.mockImplementationOnce(() => new Promise((resolve) => {
    finishMountLoad = () => resolve({ id: "p1", name: "Old name", visibility: "private", effective_role: "owner", owner_id: "u1" });
  }));
  mock.getPlaylist.mockResolvedValue({ id: "p1", name: "Renamed elsewhere", visibility: "private", effective_role: "owner", owner_id: "u1" });
  mock.removePlaylistTrack.mockResolvedValue(undefined);
  await renderPage();
  fireEvent.click(screen.getByRole("button", { name: "Remove A" }));
  await act(async () => {});
  await act(async () => { finishMountLoad(); });
  expect(mock.getPlaylist).toHaveBeenCalledTimes(2);
  expect(screen.getAllByText("Renamed elsewhere").length).toBeGreaterThan(0);
});
