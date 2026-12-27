/** Opening a list in the car: cached rows at once, the server's when they land. */
import { ApiError, type TrackListItem } from "@music-library/core";
import { QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query";
import { act } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { CarPlayBridge } from "../components/carplay-bridge";
import { playlistTracksOptions } from "../lib/playlist-tracks-query";
import { invalidateLibrary, qk } from "../lib/query-keys";
import { retryQuery } from "../lib/query-policy";
import type { CarPlayListItem, CarPlayListTemplate, CarPlaySelectEvent } from "../modules/carplay";
import { mountHeadless } from "./fixtures/headless-root";

const h = vi.hoisted(() => ({
  select: (_: CarPlaySelectEvent) => {},
  openQueue: () => {},
  queueChanged: () => {},
  queue: { queue: [] as TrackListItem[], index: 0, progress: { upcoming: 0 } },
  jumpTo: vi.fn(),
  push: vi.fn(async (_: CarPlayListTemplate) => {}),
  update: vi.fn(async (_: CarPlayListTemplate) => {}),
  finish: vi.fn(async (_: string) => {}),
  play: vi.fn((..._: unknown[]) => true),
  playlistTracksUpdate: vi.fn(),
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
    addCarPlayUpNextListener: (listener: typeof h.openQueue) => {
      h.openQueue = listener;
      return listen();
    },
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
      playlistTracksUpdate: h.playlistTracksUpdate,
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
vi.mock("../context/player", async () => {
  const { useSyncExternalStore } = await import("react");
  const controls = { play: h.play, jumpTo: h.jumpTo };
  const subscribe = (listener: () => void) => {
    h.queueChanged = listener;
    return () => {};
  };
  const playback = { shuffle: false, repeat: "off" };
  return {
    isPlayingRemotely: () => false,
    useCurrentTrack: () => null,
    usePlayerControls: () => controls,
    usePlayerPlayback: () => playback,
    usePlayerQueue: () => useSyncExternalStore(subscribe, () => h.queue),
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
  for (const mock of [h.push, h.update, h.finish, h.play, h.jumpTo]) mock.mockClear();
  h.queue = { queue: [], index: 0, progress: { upcoming: 0 } };
  h.offline = false;
  h.playlistTracksUpdate.mockReset().mockImplementation(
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
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const tap = (itemId: string, templateId = "tab:playlists") =>
  act(async () => h.select({ selectionId: "tap", templateId, itemId }));

it("updates Up Next after an insertion and a jump, keeping duplicate positions distinct", async () => {
  const changeQueue = (queue: TrackListItem[], index: number) => act(async () => {
    h.queue = { queue, index, progress: { upcoming: queue.length - index - 1 } };
    h.queueChanged();
  });
  const [a, b, c] = ["A", "B", "C"].map((id) => ({ id, title: id, duration_ms: 10 }));
  await changeQueue([a, b, b], 0);
  expect(h.update.mock.calls.some(([list]) => list.id === "push:queue")).toBe(false);
  await act(async () => h.openQueue());
  expect(opened().sections[0].items.map((row) => row.text)).toEqual(["B", "B"]);
  const changed = [a, c, b, b];
  await changeQueue(changed, 0);
  const items = updated()?.sections[0].items;
  expect(items?.map((row) => row.text)).toEqual(["C", "B", "B"]);
  expect(h.push).toHaveBeenCalledOnce();
  const selectRow = (row: CarPlayListItem) =>
    act(async () => h.select({
      selectionId: "queue-tap", templateId: opened().id, itemId: row.id, queueTrackId: row.queueTrackId,
    }));
  await selectRow(opened().sections[0].items[0]);
  expect(h.jumpTo).not.toHaveBeenCalled();
  expect(h.finish).toHaveBeenCalledWith("queue-tap");
  await selectRow(items![2]);
  expect(h.jumpTo).toHaveBeenCalledWith(3);
  await changeQueue(changed, 2);
  expect(updated()?.sections[0].items.map((row) => row.id)).toEqual(["queued:3"]);
});

it("opens a cached playlist while the server is silent, and frees the row", async () => {
  await tap("playlist:p");
  expect(rows(opened())).toEqual(["track:Old A", "track:Old B"]);
  expect(h.finish).toHaveBeenCalledWith("tap");
  expect(h.playlistTracksUpdate).toHaveBeenCalledOnce();
  expect(updated()).toBeUndefined();
});

it("validates a stale copy once without rebuilding the list, then opens it fresh", async () => {
  const cached = client.getQueryData(key);
  await tap("playlist:p");
  expect(h.playlistTracksUpdate).toHaveBeenCalledWith("p", "u", "v1", undefined, { signal: expect.any(AbortSignal) });
  await act(async () => answer.resolve({ data: null }));
  expect(client.getQueryData(key)).toBe(cached);
  expect(updated()).toBeUndefined();
  await tap("playlist:p");
  expect(h.playlistTracksUpdate).toHaveBeenCalledOnce();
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
  const { signal } = h.playlistTracksUpdate.mock.calls[0][4];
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
  expect(h.playlistTracksUpdate).toHaveBeenCalledTimes(2);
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
  expect(h.playlistTracksUpdate).toHaveBeenCalledTimes(2);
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
  expect(h.playlistTracksUpdate).not.toHaveBeenCalled();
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

it("shares the first answer when the car joins a phone or download read", async () => {
  const shared = client.fetchQuery({ ...playlistTracksOptions("u", "q"), retry: false });
  const rejected = expect(shared).rejects.toBeInstanceOf(ApiError);
  await interruptColdRead();
  await act(async () => answer.reject(new ApiError(503, "unavailable")));
  await rejected;
  expect(rows(opened())).toEqual(["track:First"]);
  expect(h.finish).toHaveBeenCalledOnce();
});

it("uses a newer first answer only in the car if a warm recheck fails", async () => {
  const cached = client.getQueryData(key);
  await tap("playlist:p");
  await act(async () => invalidateLibrary(client));
  await act(async () => answer.resolve({ data: { tracks: [entry("Newer")] }, etag: "v2" }));
  expect(h.playlistTracksUpdate).toHaveBeenLastCalledWith("p", "u", "v2", undefined, { signal: expect.any(AbortSignal) });
  await act(async () => answer.reject(new ApiError(503, "unavailable")));
  expect(rows(updated()!)).toEqual(["track:Newer"]);
  expect(client.getQueryData(key)).toBe(cached);
  expect(client.getQueryState(key)?.isInvalidated).toBe(true);
  expect(h.push).toHaveBeenCalledOnce();
});

it("shows the first answer on both taps if the same recheck stalls and fails", async () => {
  vi.useFakeTimers();
  const cold = await interruptColdRead();
  await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
  expect(rows(opened())).toEqual(["track:First"]);
  expect(h.finish).toHaveBeenCalledOnce();
  await act(async () => { await vi.advanceTimersByTimeAsync(9_000); });
  await tap("playlist:q");
  await act(async () => answer.reject(new TypeError("timeout")));
  expect(h.push.mock.calls.map(([template]) => rows(template))).toEqual([["track:First"], ["track:First"]]);
  expect(h.finish).toHaveBeenCalledTimes(2);
  expect(updated()).toBeUndefined();
  expect(client.getQueryData(cold)).toBeUndefined();
  expect(h.playlistTracksUpdate).toHaveBeenCalledTimes(2);
});

it.each(["changed", "unchanged", "refused", "evicted", "signed out"])(
  "finishes the selection during a stalled recheck and handles a late result in place (%s)",
  async (outcome) => {
    vi.useFakeTimers();
    const cold = await interruptColdRead();
    expect(h.playlistTracksUpdate).toHaveBeenLastCalledWith("q", "u", "v1", undefined, { signal: expect.any(AbortSignal) });
    await act(async () => { await vi.advanceTimersByTimeAsync(999); });
    expect(h.push).not.toHaveBeenCalled();
    await act(async () => { await vi.advanceTimersByTimeAsync(1); });
    expect(rows(opened())).toEqual(["track:First"]);
    expect(h.finish).toHaveBeenCalledOnce();
    expect(client.getQueryData(cold)).toBeUndefined();
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000); });
    if (outcome === "changed") {
      await act(async () => answer.resolve({ data: { tracks: [entry("Final")] }, etag: "v2" }));
      expect(rows(updated()!)).toEqual(["track:Final"]);
      await tap("track:Final", opened().id);
      expect(h.play).toHaveBeenCalledOnce();
    } else if (outcome === "unchanged") {
      await act(async () => answer.resolve({ data: null }));
      expect(client.getQueryData(cold)).toMatchObject({ etag: "v1" });
      expect(updated()).toBeUndefined();
    } else {
      if (outcome === "evicted") await act(async () => client.removeQueries({ queryKey: cold }));
      if (outcome === "signed out") h.session++;
      await act(async () => answer.reject(outcome === "refused" ? new ApiError(404, "gone") : new Error("lost")));
      expect(rows(updated()!)).toEqual([]);
      expect(client.getQueryData(cold)).toBeUndefined();
    }
    expect(h.push).toHaveBeenCalledOnce();
  },
);

it("counts the wait for the first answer toward the preview deadline", async () => {
  vi.useFakeTimers();
  await tap("playlist:q");
  await act(async () => invalidateLibrary(client));
  await act(async () => { await vi.advanceTimersByTimeAsync(9_500); });
  expect(h.push).not.toHaveBeenCalled();
  await act(async () => answer.resolve({ data: { tracks: [entry("First")] }, etag: "v1" }));
  expect(rows(opened())).toEqual(["track:First"]);
  expect(h.finish).toHaveBeenCalledOnce();
  await act(async () => answer.resolve({ data: null }));
  expect(h.push).toHaveBeenCalledOnce();
});

it("does not push an interrupted cold selection after disconnect", async () => {
  vi.useFakeTimers();
  await interruptColdRead();
  await unmount();
  unmount = async () => {};
  await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
  await act(async () => answer.resolve({ data: { tracks: [entry("Late")] }, etag: "v2" }));
  expect(h.push).not.toHaveBeenCalled();
  expect(h.finish).toHaveBeenCalledOnce();
});

it("forgets the playable preview if a later cold selection is refused", async () => {
  await interruptColdRead();
  await act(async () => answer.reject(new ApiError(503, "unavailable")));
  expect(rows(opened())).toEqual(["track:First"]);
  await tap("playlist:q");
  await act(async () => answer.reject(new ApiError(404, "gone")));
  expect(rows(h.push.mock.calls[1][0])).toEqual([]);
  await tap("track:First", opened().id);
  expect(h.play).not.toHaveBeenCalled();
});

it("refreshes a warm list in place as the first and final answers arrive", async () => {
  vi.useFakeTimers();
  await tap("playlist:p");
  await act(async () => invalidateLibrary(client));
  await act(async () => answer.resolve({ data: { tracks: [entry("First")] }, etag: "v2" }));
  await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
  expect(rows(updated()!)).toEqual(["track:First"]);
  await act(async () => answer.resolve({ data: { tracks: [entry("Final")] }, etag: "v3" }));
  expect(rows(updated()!)).toEqual(["track:Final"]);
  expect(h.push).toHaveBeenCalledOnce();
  expect(h.finish).toHaveBeenCalledOnce();
});

const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });
const failRead = () => act(async () => answer.reject(new ApiError(503, "unavailable")));
const observeCold = () => new QueryObserver(client, {
  ...playlistTracksOptions("u", "q"), retry: retryQuery,
}).subscribe(() => {});

it("keeps a failed recheck's answer for later online and offline opens", async () => {
  const cold = await interruptColdRead();
  await failRead();
  await tap("playlist:q");
  await failRead();
  h.offline = true;
  await tap("playlist:q");
  expect(h.push.mock.calls.map(([template]) => rows(template))).toEqual([
    ["track:First"], ["track:First"], ["track:First"],
  ]);
  expect(h.playlistTracksUpdate).toHaveBeenCalledTimes(3);
  expect(client.getQueryData(cold)).toBeUndefined();
});

it.each([500, 1_500])("joins the phone's stalled retry %i ms after the recheck fails", async (delay) => {
  vi.useFakeTimers();
  const close = observeCold();
  invalidateLibrary(client);
  await act(async () => answer.resolve({ data: { tracks: [entry("First")] }, etag: "v1" }));
  await failRead();
  await advance(delay);
  await tap("playlist:q");
  await advance(1_000);
  expect(h.playlistTracksUpdate).toHaveBeenCalledTimes(3);
  expect(rows(opened())).toEqual(["track:First"]);
  expect(h.finish).toHaveBeenCalledOnce();
  await act(async () => close());
});

it.each([300, 1_100])("keeps playable rows when the phone leaves after %i ms", async (delay) => {
  vi.useFakeTimers();
  const close = observeCold();
  const cold = await interruptColdRead();
  const { signal } = h.playlistTracksUpdate.mock.lastCall![4];
  await advance(delay);
  await act(async () => close());
  expect(signal.aborted).toBe(true);
  await advance(1_000);
  expect(rows(opened())).toEqual(["track:First"]);
  expect(updated()).toBeUndefined();
  expect(client.getQueryData(cold)).toBeUndefined();
  await tap("track:First", opened().id);
  expect(h.play).toHaveBeenCalledOnce();
});

it.each(["replacement", "eviction", "session"])("retires a retained preview on %s", async (event) => {
  const cold = await interruptColdRead();
  await failRead();
  h.offline = true;
  await act(async () => {
    if (event === "replacement") client.setQueryData(cold, { tracks: [entry("Edited")], etag: "v2" });
    if (event === "eviction") client.removeQueries({ queryKey: cold });
    if (event === "session") h.session++;
  });
  const expected = event === "replacement" ? ["track:Edited"] : [];
  if (event !== "session") expect(rows(updated()!)).toEqual(expected);
  await tap("playlist:q");
  expect(rows(h.push.mock.calls.at(-1)![0])).toEqual(expected);
});

it.each(["disconnected", "changed", "refused"])("follows a cold preview through a local edit and %s recheck", async (outcome) => {
  vi.useFakeTimers();
  const cold = await interruptColdRead();
  await advance(1_000);
  await act(async () => {
    client.setQueryData(cold, { tracks: [entry("Edited")], etag: "v2" });
  });
  expect(rows(updated()!)).toEqual(["track:Edited"]);
  if (outcome === "disconnected") await failRead();
  if (outcome === "refused") await act(async () => answer.reject(new ApiError(403, "denied")));
  if (outcome === "changed") await act(async () => answer.resolve({ data: { tracks: [entry("Final")] }, etag: "v3" }));
  // A newer local snapshot supersedes an earlier full response. A refusal
  // still clears the displayed rows without deleting that newer snapshot.
  expect(rows(updated()!)).toEqual(outcome === "refused" ? [] : ["track:Edited"]);
  expect(client.getQueryData(cold)).toMatchObject({ etag: "v2" });
  await tap("track:Edited", opened().id);
  expect(h.play).toHaveBeenCalledTimes(outcome === "refused" ? 0 : 1);
  expect(h.push).toHaveBeenCalledOnce();
});

it.each(["changed", "304", "refused", "reopened"])(
  "follows the final result after a manual write retires the visible preview (%s)",
  async (outcome) => {
    vi.useFakeTimers();
    await tap("playlist:p");
    await act(async () => invalidateLibrary(client));
    await act(async () => answer.resolve({ data: { tracks: [entry("First")] }, etag: "v2" }));
    await advance(1_000);
    expect(rows(updated()!)).toEqual(["track:First"]);
    // A manual write can share the original cached object while retiring
    // the preview. The in-flight full answer can still change those rows.
    await act(async () => { client.setQueryData(key, { tracks: [entry("Old A"), entry("Old B")], etag: "v1" }); });
    expect(rows(updated()!)).toEqual(["track:Old A", "track:Old B"]);
    if (outcome === "reopened") await tap("playlist:p");
    if (outcome === "changed") {
      await act(async () => answer.resolve({ data: { tracks: [entry("Final")] }, etag: "v3" }));
    } else if (outcome === "304") {
      await act(async () => answer.resolve({ data: null, etag: "v2" }));
      expect(client.getQueryState(key)).toMatchObject({ isInvalidated: true, data: { etag: "v1" } });
    } else await act(async () => answer.reject(new ApiError(403, "denied")));

    const expected = outcome === "changed" ? ["track:Final"]
      : outcome === "refused" ? [] : ["track:Old A", "track:Old B"];
    expect(rows(updated()!)).toEqual(expected);
    await tap("track:Old A", opened().id);
    expect(h.play).toHaveBeenCalledTimes(expected.length === 2 ? 1 : 0);
    if (outcome === "changed") {
      await tap("track:Final", opened().id);
      expect(h.play).toHaveBeenCalledOnce();
    }
  },
);
