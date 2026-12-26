/** Opening a list in the car: cached rows at once, the server's when they land. */
import { ApiError, type TrackListItem } from "@music-library/core";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { CarPlayBridge } from "../components/carplay-bridge";
import { playlistTracksOptions } from "../lib/playlist-tracks-query";
import { invalidateLibrary, qk } from "../lib/query-keys";
import type { CarPlayListTemplate, CarPlaySelectEvent } from "../modules/carplay";
import { mountHeadless } from "./fixtures/headless-root";

const h = vi.hoisted(() => ({
  select: (_: CarPlaySelectEvent) => {},
  push: vi.fn(async (_: CarPlayListTemplate) => {}),
  update: vi.fn(async (_: CarPlayListTemplate) => {}),
  finish: vi.fn(async (_: string) => {}),
  play: vi.fn((..._: unknown[]) => true),
  listPlaylistTracksIfChanged: vi.fn(),
  offline: false,
  session: 0,
}));
vi.mock("../modules/carplay", () => {
  const listen = () => ({ remove() {} });
  const nothing = async () => {};
  return {
    addCarPlayAlbumArtistListener: listen,
    addCarPlayConnectListener: listen,
    addCarPlayDisconnectListener: listen,
    addCarPlayNowPlayingButtonListener: listen,
    addCarPlayProtectedDataListener: listen,
    addCarPlayUpNextListener: listen,
    addCarPlaySelectListener: (listener: typeof h.select) => {
      h.select = listener;
      return listen();
    },
    canSelectCarPlayTab: () => true,
    carPlayListLimits: () => ({ maximumItemCount: 100, maximumSectionCount: 10, maximumImagesPerRow: 5 }),
    configureCarPlayNowPlaying: nothing,
    finishCarPlaySelection: h.finish,
    isCarPlayAvailable: () => true,
    isCarPlayConnected: () => true,
    isCarPlayProtectedDataAvailable: () => true,
    isCarPlayTabsSupported: () => true,
    pushCarPlayList: h.push,
    pushCarPlayNowPlaying: nothing,
    selectCarPlayTab: nothing,
    setCarPlayRootList: nothing,
    setCarPlayRootTabs: nothing,
    updateCarPlayList: h.update,
  };
});
vi.mock("@music-library/core", async (importOriginal) => {
  const pending = () => new Promise(() => {});
  const auth = { status: "authed", me: { id: "u", must_reset_password: false }, refresh: pending };
  return {
    ...(await importOriginal<typeof import("@music-library/core")>()),
    api: {
      listRecent: pending, listPlaylists: pending, listAlbumsPage: pending,
      listPlaylistTracksIfChanged: h.listPlaylistTracksIfChanged,
    },
    useAuth: () => auth,
    watchSession: () => {
      const session = h.session;
      return () => h.session !== session;
    },
  };
});
vi.mock("../context/favorites", () => ({
  favoritesQueryOptions: () => ({ queryKey: ["favorites"], queryFn: () => new Promise(() => {}) }),
  useFavorite: () => false,
  useFavoriteActions: () => ({ toggle: () => {} }),
}));
vi.mock("../context/player", () => {
  const controls = { play: h.play };
  const queue = { queue: [], index: 0, progress: { upcoming: 0 } };
  const playback = { shuffle: false, repeat: "off" };
  return {
    isPlayingRemotely: () => false,
    useCurrentTrack: () => null,
    usePlayerControls: () => controls,
    usePlayerPlayback: () => playback,
    usePlayerQueue: () => queue,
    usePlayTrack: () => h.play,
  };
});
vi.mock("../lib/downloads", () => ({
  downloadStore: { coverUriFor: () => undefined, albumCoverUriFor: () => undefined },
}));
vi.mock("../lib/offline-mode", () => ({
  isTrackPlayableOffline: () => true,
  offlineStore: { isOffline: () => h.offline },
  startableTracks: <T,>(tracks: T[]) => tracks,
  useIsOffline: () => h.offline,
}));
vi.mock("../lib/use-offline-favorites", () => ({ useOfflineFavorites: () => undefined }));

const entry = (id: string) => ({ position: 0, track_id: id, title: id, duration_ms: 1, added_at: "" });
const rows = (template: CarPlayListTemplate) => template.sections
  .flatMap((section) => section.items.map((item) => item.id))
  .filter((id) => id.startsWith("track:"));
/** The pushed playlist's latest in-place update, if any. */
const updated = () =>
  h.update.mock.calls.map(([template]) => template).findLast(({ id }) => id === opened().id);
const opened = () => h.push.mock.calls[0][0];

let client: QueryClient;
let unmount: () => Promise<void>;
const key = qk.playlistTracks("u", "p");
let answer: {
  resolve: (result: { data: { tracks: unknown[] } | null; etag?: string }) => void;
  reject: (error: Error) => void;
};

beforeEach(async () => {
  for (const mock of [h.push, h.update, h.finish, h.play]) mock.mockClear();
  h.offline = false;
  h.listPlaylistTracksIfChanged.mockReset().mockImplementation(
    () => new Promise((resolve, reject) => { answer = { resolve, reject }; }),
  );
  client = new QueryClient();
  client.setQueryData(key, { tracks: [entry("Old A"), entry("Old B")], etag: "v1" }, { updatedAt: 1 });
  unmount = await mountHeadless(
    <QueryClientProvider client={client}><CarPlayBridge /></QueryClientProvider>,
  );
});
afterEach(async () => {
  await unmount();
  client.clear();
  vi.unstubAllGlobals();
});

const tap = (itemId: string, templateId = "tab:playlists") =>
  act(async () => h.select({ selectionId: "tap", templateId, itemId }));

it("opens a cached playlist while the server is silent, and frees the row", async () => {
  await tap("playlist:p");
  expect(rows(opened())).toEqual(["track:Old A", "track:Old B"]);
  expect(h.finish).toHaveBeenCalledWith("tap");
  expect(h.listPlaylistTracksIfChanged).toHaveBeenCalledOnce();
  expect(updated()).toBeUndefined();
});

it("validates a stale copy once without rebuilding the list, then opens it fresh", async () => {
  const cached = client.getQueryData(key);
  await tap("playlist:p");
  expect(h.listPlaylistTracksIfChanged).toHaveBeenCalledWith("p", "v1", { signal: expect.any(AbortSignal) });
  await act(async () => answer.resolve({ data: null }));
  expect(client.getQueryData(key)).toBe(cached);
  expect(updated()).toBeUndefined();
  await tap("playlist:p");
  expect(h.listPlaylistTracksIfChanged).toHaveBeenCalledOnce();
});

it("keeps a newer playlist if it arrives during validation", async () => {
  await tap("playlist:p");
  const latest = client.setQueryData(key, { tracks: [entry("New")], etag: "v2" });
  await act(async () => answer.resolve({ data: null }));
  expect(client.getQueryData(key)).toBe(latest);
  expect(rows(updated()!)).toEqual(["track:New"]);
});

it("replaces the open list's rows, and what they play, when the refresh lands", async () => {
  await tap("playlist:p");
  await act(async () => answer.resolve({ data: { tracks: [entry("New"), entry("Old A")] }, etag: "v2" }));
  expect(client.getQueryData(key)).toMatchObject({ etag: "v2" });
  expect(rows(updated()!)).toEqual(["track:New", "track:Old A"]);
  expect(h.push).toHaveBeenCalledOnce();

  await tap("track:New", opened().id);
  const [track, queue] = h.play.mock.calls[0] as [TrackListItem, TrackListItem[]];
  expect(track.id).toBe("New");
  expect(queue.map(({ id }) => id)).toEqual(["New", "Old A"]);
});

it("keeps the cached rows when the refresh fails", async () => {
  await tap("playlist:p");
  await act(async () => answer.reject(new TypeError("Network request failed")));
  expect(updated()).toBeUndefined();
});

it("empties the open list when the server refuses it, and forgets the copy", async () => {
  await tap("playlist:p");
  await act(async () => answer.reject(new ApiError(404, "not found")));
  expect(rows(updated()!)).toEqual([]);
  expect(client.getQueryData(key)).toBeUndefined();
});

it("doesn't delete a newer copy when an earlier read is refused", async () => {
  await tap("playlist:p");
  const latest = client.setQueryData(key, { tracks: [entry("New")], etag: "v2" });
  await act(async () => answer.reject(new ApiError(404, "not found")));
  expect(rows(updated()!)).toEqual([]);
  expect(client.getQueryData(key)).toBe(latest);
});

it("stops showing a list that was evicted during validation", async () => {
  await tap("playlist:p");
  const { signal } = h.listPlaylistTracksIfChanged.mock.calls[0][2];
  await act(async () => client.removeQueries({ queryKey: key }));
  expect(signal.aborted).toBe(true);
  expect(rows(updated()!)).toEqual([]);
  expect(client.getQueryData(key)).toBeUndefined();
});

it("still waits for a list with nothing cached", async () => {
  await tap("playlist:q");
  expect(h.push).not.toHaveBeenCalled();
  await act(async () => answer.resolve({ data: { tracks: [entry("Only"), entry("Two")] } }));
  expect(rows(opened())).toEqual(["track:Only", "track:Two"]);
  expect(updated()).toBeUndefined();
});

it("opens a cold playlist once with current rows after a library change during selection", async () => {
  const cold = qk.playlistTracks("u", "q");
  await tap("playlist:q");
  await act(async () => invalidateLibrary(client));
  await act(async () => answer.resolve({ data: { tracks: [entry("Before")] }, etag: "v1" }));
  expect(h.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(2);
  expect(client.getQueryData(cold)).toBeUndefined();
  expect(h.push).not.toHaveBeenCalled();
  expect(h.finish).not.toHaveBeenCalled();

  await act(async () => answer.resolve({ data: { tracks: [entry("After")] }, etag: "v2" }));
  expect(rows(opened())).toEqual(["track:After"]);
  expect(client.getQueryData(cold)).toMatchObject({ etag: "v2" });
  expect(h.push).toHaveBeenCalledOnce();
  expect(h.finish).toHaveBeenCalledOnce();
});

it("keeps a warm playlist stale if the read after a library change fails", async () => {
  const cached = client.getQueryData(key);
  await tap("playlist:p");
  await act(async () => invalidateLibrary(client));
  await act(async () => answer.resolve({ data: null }));
  await act(async () => answer.reject(new TypeError("Network request failed")));
  expect(h.listPlaylistTracksIfChanged).toHaveBeenCalledTimes(2);
  expect(rows(opened())).toEqual(["track:Old A", "track:Old B"]);
  expect(updated()).toBeUndefined();
  expect(client.getQueryData(key)).toBe(cached);
  expect(client.getQueryState(key)?.isInvalidated).toBe(true);
  expect(h.finish).toHaveBeenCalledOnce();
});

it("reads only the cache offline", async () => {
  h.offline = true;
  await tap("playlist:p");
  expect(rows(opened())).toEqual(["track:Old A", "track:Old B"]);
  expect(h.listPlaylistTracksIfChanged).not.toHaveBeenCalled();
});

async function interruptColdRead() {
  const cold = qk.playlistTracks("u", "q");
  await tap("playlist:q");
  await act(async () => invalidateLibrary(client));
  await act(async () => answer.resolve({ data: { tracks: [entry("First")] }, etag: "v1" }));
  expect(client.getQueryData(cold)).toBeUndefined();
  expect(h.push).not.toHaveBeenCalled();
  return cold;
}

it.each([new TypeError("disconnected"), new ApiError(503, "unavailable")])(
  "shows the first cold answer only in the car if the recheck fails with %s",
  async (error) => {
    const cold = await interruptColdRead();
    const shared = client.fetchQuery({ ...playlistTracksOptions("u", "q"), retry: false });
    const rejected = expect(shared).rejects.toBe(error);
    await act(async () => answer.reject(error));
    await rejected;
    expect(rows(opened())).toEqual(["track:First"]);
    expect(client.getQueryData(cold)).toBeUndefined();
    expect(client.getQueryState(cold)?.status).toBe("error");
    expect(h.push).toHaveBeenCalledOnce();
    expect(h.finish).toHaveBeenCalledOnce();
    await tap("track:First", opened().id);
    expect(h.play).toHaveBeenCalledOnce();
  },
);

it.each([401, 403, 404, 410])("does not use a cold answer when the recheck refuses with %i", async (status) => {
  const cold = await interruptColdRead();
  await act(async () => answer.reject(new ApiError(status, "refused")));
  expect(rows(opened())).toEqual([]);
  expect(client.getQueryState(cold)).toBeUndefined();
});

it("discards the first cold answer when the recheck is cancelled", async () => {
  const cold = await interruptColdRead();
  await act(async () => client.removeQueries({ queryKey: cold }));
  await act(async () => answer.reject(new TypeError("disconnected")));
  expect(rows(opened())).toEqual([]);
  expect(client.getQueryData(cold)).toBeUndefined();
});

it("prefers a newer local copy over a cold answer after a failed recheck", async () => {
  const cold = await interruptColdRead();
  const newer = client.setQueryData(cold, { tracks: [entry("Later")], etag: "v2" });
  await act(async () => answer.reject(new TypeError("disconnected")));
  expect(rows(opened())).toEqual(["track:Later"]);
  expect(client.getQueryData(cold)).toBe(newer);
});

it("discards the first cold answer when the session changes before a failed recheck", async () => {
  const cold = await interruptColdRead();
  h.session++;
  await act(async () => answer.reject(new TypeError("disconnected")));
  expect(rows(opened())).toEqual([]);
  expect(client.getQueryData(cold)).toBeUndefined();
});
