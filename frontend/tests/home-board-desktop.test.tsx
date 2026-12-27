import { act, cleanup } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { TrackListItem } from "../src/api";
import { clearResourceCache } from "../src/lib/resourceCache";
import { deferred } from "./deferred";
import { renderHome } from "./home-board-helpers";
import { emptyReplay, january } from "./replay-fixtures";

const mock = vi.hoisted(() => ({
  recent: vi.fn(), tracks: vi.fn(), replay: vi.fn(), getAlbum: vi.fn(), getTweaks: vi.fn(),
}));
vi.mock("../../core/src/api", async (original) => ({
  ...await original<typeof import("../../core/src/api")>(),
  api: { listRecent: mock.recent, listTracks: mock.tracks, getReplay: mock.replay, getAlbum: mock.getAlbum },
}));
// The desktop app, which reads the saved board from its config file.
vi.mock("../src/lib/platform", async (original) => ({
  ...await original<typeof import("../src/lib/platform")>(),
  isElectron: () => true,
  getTweaks: mock.getTweaks,
  saveTweaks: async () => {},
  setTitleBarTheme: async () => {},
}));
vi.mock("../src/context/Auth", () => ({ useAuth: () => ({ me: { id: "user", username: "Listener" } }) }));
vi.mock("../src/context/Player", () => ({ usePlayerControls: () => ({ play: vi.fn() }) }));
vi.mock("../src/context/Favorites", () => ({
  useFavorites: () => ({ tracks: [], ids: new Set(), loaded: true, loading: false, error: null, refresh: vi.fn() }),
}));
vi.mock("../src/context/Playlists", () => ({
  usePlaylists: () => ({ data: [], loading: false, error: null, reload: vi.fn() }),
}));
vi.mock("../src/lib/useTrackContextMenu", () => ({ useTrackContextMenu: () => ({ bind: vi.fn(), menu: null }) }));

const track = (id: string): TrackListItem => ({ id, title: `Track ${id}`, artist: "Kestrel Bay", duration_ms: 1, source: "local" });
beforeEach(() => {
  vi.clearAllMocks();
  clearResourceCache();
  localStorage.clear();
  mock.recent.mockResolvedValue([track("r1")]);
  mock.tracks.mockResolvedValue([]);
  mock.getAlbum.mockResolvedValue(null);
  mock.replay.mockResolvedValue(emptyReplay);
});
afterEach(() => { cleanup(); vi.useRealTimers(); });

it("asks for the periods of the board it read, not the default board's first", async () => {
  vi.useFakeTimers({ toFake: ["Date"], now: january });
  const settings = deferred<unknown>();
  mock.getTweaks.mockReturnValue(settings.promise);
  await renderHome();
  // The default board would show the last 30 days; nothing asks yet.
  expect(mock.replay).not.toHaveBeenCalled();
  expect(mock.recent).not.toHaveBeenCalled();
  expect(mock.tracks).not.toHaveBeenCalled();

  await act(async () =>
    settings.resolve({ tweaks: { homeBoard: { panels: [{ id: "stats", kind: "stats", w: 6, h: 1, period: "this-month" }] } } }),
  );
  expect(mock.recent).not.toHaveBeenCalled();
  expect(mock.tracks).not.toHaveBeenCalled();
  expect(mock.replay).toHaveBeenCalledTimes(1);
  expect(mock.replay.mock.calls[0][0]).toEqual({
    from: "2027-01-01T00:00:00.000Z", to: "2027-02-01T00:00:00.000Z", bucket: "day",
  });
});
