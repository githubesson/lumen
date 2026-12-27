import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { onlineManager, QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, type TrackListItem } from "@music-library/core";
import {
  favoriteSummaryOptions,
  favoritesQueryOptions,
  FAVORITE_REMOVAL_CLOSE_MS,
  FAVORITE_UNDO_MS,
  flushPendingFavoriteRemovals,
  useFavorite,
  useFavoriteActions,
  usePendingFavoriteRemoval,
  type PendingRemovalPhase,
} from "../context/favorites";
import { qk } from "../lib/query-keys";

const state = vi.hoisted(() => ({
  client: null as unknown as QueryClient,
  favorite: vi.fn(),
  unfavorite: vi.fn(),
  list: vi.fn(),
  summary: vi.fn(),
  appState: null as ((status: string) => void) | null,
}));
vi.mock("react-native", () => ({
  AppState: {
    addEventListener: (_: string, listener: (status: string) => void) => {
      state.appState = listener;
      return { remove: () => (state.appState = null) };
    },
  },
}));
// The hook only needs stable callbacks; call it outside a renderer.
vi.mock("react", async (importOriginal) => {
  const react = await importOriginal<typeof import("react")>();
  return {
    ...react,
    useCallback: <T,>(fn: T) => fn,
    // A probe is rendered to a string, which wants the third argument.
    useSyncExternalStore: <T,>(subscribe: (listener: () => void) => () => void, snapshot: () => T) =>
      react.useSyncExternalStore(subscribe, snapshot, snapshot),
  };
});
vi.mock("@tanstack/react-query", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@tanstack/react-query")>()),
  useQueryClient: () => state.client,
}));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  api: { favorite: state.favorite, unfavorite: state.unfavorite, listFavorites: state.list, favoriteSummary: state.summary },
  useAuth: () => ({ status: "authed", me: { id: "user" } }),
}));

// As from a server without ETags; list-revalidation.test.ts has one with them.
Object.assign(api, {
  favoriteSummaryIfChanged: async (seed: string, _etag?: string, options?: object) =>
    ({ data: await state.summary(seed, options) }),
  listFavoritesIfChanged: async (_etag?: string, options?: object) => ({ data: await state.list(options) }),
});

const track: TrackListItem = { id: "t1", title: "Song", duration_ms: 1 };
const rows = () => state.client.getQueryData<TrackListItem[]>(qk.favorites("user"));

/** Where t1's removal is, as a row sees it. */
function phase(): PendingRemovalPhase | null {
  let seen: PendingRemovalPhase | null = null;
  function Probe() {
    seen = usePendingFavoriteRemoval(track.id);
    return null;
  }
  renderToStaticMarkup(createElement(Probe));
  return seen;
}

beforeEach(() => {
  state.client = new QueryClient();
  state.client.setQueryData(qk.favorites("user"), []);
  state.favorite.mockReset();
  state.unfavorite.mockReset();
  state.list.mockReset();
  state.summary.mockReset();
});

it("drops a second toggle of a track while the first is in flight", async () => {
  let finish!: () => void;
  state.favorite.mockReturnValue(new Promise<void>((resolve) => (finish = resolve)));
  const { toggle } = useFavoriteActions();
  const first = toggle(track);
  await vi.waitFor(() => expect(rows()).toEqual([track]));
  await toggle(track);
  expect(state.unfavorite).not.toHaveBeenCalled();
  expect(rows()).toEqual([track]);
  finish();
  await first;
  expect(state.favorite).toHaveBeenCalledTimes(1);
});

it("says whether a toggle will run, and whether it did", async () => {
  let finish!: () => void;
  state.favorite.mockReturnValue(new Promise<void>((resolve) => (finish = resolve)));
  const { toggle, canToggle } = useFavoriteActions();
  expect(canToggle(track)).toBe(true);
  const first = toggle(track);
  // Out now: a second one would be dropped, so a swipe mustn't confirm it.
  expect(canToggle(track)).toBe(false);
  await expect(toggle(track)).resolves.toBe(false);
  finish();
  await expect(first).resolves.toBe(true);
  expect(canToggle(track)).toBe(true);
});

it("rolls back a failed toggle and accepts the next one", async () => {
  state.favorite.mockRejectedValueOnce(new Error("offline")).mockResolvedValueOnce(undefined);
  const { toggle } = useFavoriteActions();
  await toggle(track);
  expect(rows()).toEqual([]);
  await toggle(track);
  expect(state.favorite).toHaveBeenCalledTimes(2);
});

it("knows a library track, whose id comes without its source, as the same favorite", async () => {
  const id = "0d9c7a3e-5b1f-4c62-9f0a-2f6f1f0c9b11";
  const fromLibrary: TrackListItem = { id, title: "Song", duration_ms: 1 };
  const listed: TrackListItem = { ...fromLibrary, id: `local:${id}` };
  state.client.setQueryData(qk.favorites("user"), [listed]);
  state.unfavorite.mockResolvedValue(undefined);
  state.favorite.mockResolvedValue(undefined);
  const favorite = () => {
    let seen = false;
    function Probe() {
      seen = useFavorite(id);
      return null;
    }
    renderToStaticMarkup(createElement(QueryClientProvider, { client: state.client }, createElement(Probe)));
    return seen;
  };
  expect(favorite()).toBe(true);

  const { toggle, canToggle } = useFavoriteActions();
  const first = toggle(fromLibrary);
  // One request at a time, whichever screen it's pressed on.
  expect(canToggle(listed)).toBe(false);
  await first;
  expect(state.unfavorite).toHaveBeenCalledTimes(1);
  expect(rows()).toEqual([]);
  expect(favorite()).toBe(false);

  await toggle(fromLibrary);
  expect(state.favorite).toHaveBeenCalledTimes(1);
  expect(rows()).toEqual([listed]);
  expect(favorite()).toBe(true);
});

describe("removing with Undo", () => {
  const others: TrackListItem[] = [
    { id: "a", title: "A", duration_ms: 1 },
    { id: "b", title: "B", duration_ms: 1 },
  ];
  const ids = () => rows()?.map((row) => row.id);
  // Lets the commit's awaits (cancelQueries, the DELETE) run under fake timers.
  const settle = () => vi.advanceTimersByTimeAsync(0);

  beforeEach(() => {
    vi.useFakeTimers();
    state.client.setQueryData(qk.favorites("user"), [others[0], track, others[1]]);
    state.unfavorite.mockResolvedValue(undefined);
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("keeps the row until the window closes, then sends it", async () => {
    const { removeWithUndo } = useFavoriteActions();
    removeWithUndo(track);
    await vi.advanceTimersByTimeAsync(FAVORITE_UNDO_MS);
    expect(ids()).toEqual(["a", "t1", "b"]);
    expect(state.unfavorite).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(FAVORITE_REMOVAL_CLOSE_MS);
    await settle();
    expect(state.unfavorite).toHaveBeenCalledExactlyOnceWith("t1");
    expect(ids()).toEqual(["a", "b"]);
  });

  it("only lets a swipe confirm a removal reversal while undo is available", async () => {
    let finish!: () => void;
    state.unfavorite.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
    const { removeWithUndo, toggle, canToggle } = useFavoriteActions();
    removeWithUndo(track);
    expect(canToggle(track)).toBe(true);
    await vi.advanceTimersByTimeAsync(FAVORITE_UNDO_MS + FAVORITE_REMOVAL_CLOSE_MS);
    expect(state.unfavorite).toHaveBeenCalledOnce();
    const canReverse = canToggle(track);
    const reversed = await toggle(track);
    finish();
    await settle();
    expect(canReverse).toBe(false);
    expect(reversed).toBe(false);
    expect(canToggle(track)).toBe(true);
  });

  it("sends nothing after Undo, or after a toggle that keeps it", async () => {
    const { removeWithUndo, undoRemoval, toggle } = useFavoriteActions();
    removeWithUndo(track);
    expect(undoRemoval(track)).toBe(true);
    removeWithUndo(track);
    await toggle(track);
    await vi.advanceTimersByTimeAsync(FAVORITE_UNDO_MS + FAVORITE_REMOVAL_CLOSE_MS);
    expect(state.unfavorite).not.toHaveBeenCalled();
    expect(state.favorite).not.toHaveBeenCalled();
    expect(ids()).toEqual(["a", "t1", "b"]);
    expect(undoRemoval(track)).toBe(false);
  });

  it("sends a removal whose window closes while the track's favorite is still going out", async () => {
    state.client.setQueryData(qk.favorites("user"), others);
    let finish!: () => void;
    state.favorite.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
    const { removeWithUndo, toggle } = useFavoriteActions();
    const favoriting = toggle(track);
    await settle();
    expect(ids()).toEqual(["t1", "a", "b"]);
    removeWithUndo(track);
    await vi.advanceTimersByTimeAsync(FAVORITE_UNDO_MS + FAVORITE_REMOVAL_CLOSE_MS);
    expect(state.unfavorite).not.toHaveBeenCalled();
    finish();
    await favoriting;
    await settle();
    expect(state.unfavorite).toHaveBeenCalledExactlyOnceWith("t1");
    expect(ids()).toEqual(["a", "b"]);
  });

  it("puts a failed removal back where it was", async () => {
    state.unfavorite.mockRejectedValueOnce(new Error("offline"));
    const { removeWithUndo } = useFavoriteActions();
    removeWithUndo(track);
    await vi.advanceTimersByTimeAsync(FAVORITE_UNDO_MS + FAVORITE_REMOVAL_CLOSE_MS);
    await settle();
    expect(state.unfavorite).toHaveBeenCalledOnce();
    expect(ids()).toEqual(["a", "t1", "b"]);
  });

  it("sends what's waiting before signing out, and waits for it", async () => {
    let finish!: () => void;
    state.unfavorite.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
    const { removeWithUndo, undoRemoval } = useFavoriteActions();
    removeWithUndo(track);
    let flushed = false;
    const flush = flushPendingFavoriteRemovals().then(() => (flushed = true));
    await settle();
    // Sent at once, inside the Undo window; the cache is cleared after this.
    expect(state.unfavorite).toHaveBeenCalledExactlyOnceWith("t1");
    expect(ids()).toEqual(["a", "b"]);
    expect(undoRemoval(track)).toBe(false);
    expect(flushed).toBe(false);
    finish();
    await flush;
    await vi.advanceTimersByTimeAsync(FAVORITE_UNDO_MS + FAVORITE_REMOVAL_CLOSE_MS);
    expect(state.unfavorite).toHaveBeenCalledOnce();
    await expect(flushPendingFavoriteRemovals()).resolves.toBeUndefined();
  });

  it("doesn't hold sign-out for long on a slow DELETE", async () => {
    let finish!: () => void;
    state.unfavorite.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
    const { removeWithUndo } = useFavoriteActions();
    removeWithUndo(track);
    let flushed = false;
    void flushPendingFavoriteRemovals().then(() => (flushed = true));
    await vi.advanceTimersByTimeAsync(2900);
    expect(flushed).toBe(false);
    await vi.advanceTimersByTimeAsync(200);
    expect(flushed).toBe(true);
    finish();
    await settle();
  });

  it("folds the strip away when it's sent early, with Undo no longer offered", async () => {
    // The track's favorite is still out, so the early send has to wait.
    state.client.setQueryData(qk.favorites("user"), others);
    let finish!: () => void;
    state.favorite.mockReturnValueOnce(new Promise<void>((resolve) => (finish = resolve)));
    const { removeWithUndo, toggle, undoRemoval } = useFavoriteActions();
    const favoriting = toggle(track);
    await settle();
    expect(removeWithUndo(track)).toBe(true);
    expect(removeWithUndo(track)).toBe(false);
    expect(phase()).toBe("holding");
    state.appState?.("background");
    expect(phase()).toBe("closing");
    expect(undoRemoval(track)).toBe(false);
    finish();
    await favoriting;
    await settle();
    expect(state.unfavorite).toHaveBeenCalledExactlyOnceWith("t1");
    expect(phase()).toBeNull();
  });

  it("sends at once when the app goes to the background", async () => {
    const { removeWithUndo, undoRemoval } = useFavoriteActions();
    removeWithUndo(track);
    state.appState?.("inactive");
    expect(state.unfavorite).not.toHaveBeenCalled();
    state.appState?.("background");
    expect(undoRemoval(track)).toBe(false);
    await settle();
    expect(state.unfavorite).toHaveBeenCalledExactlyOnceWith("t1");
    expect(ids()).toEqual(["a", "b"]);
    // Nothing left waiting, so nothing watches the app any more.
    expect(state.appState).toBeNull();
  });
});

describe("compact favorites", () => {
  const other = { ...track, id: "t2" };
  const key = qk.favoriteSummary("user");
  const snapshot = () => state.client.getQueryData<{ ids: string[]; tracks: TrackListItem[] }>(key);
  const options = () => favoriteSummaryOptions(state.client, "user");

  beforeEach(() => {
    vi.useFakeTimers();
    state.client.clear();
  });
  afterEach(() => {
    state.client.clear();
    vi.useRealTimers();
  });

  it("uses only the summary on Home, including optimistic edits before opening Favorites", async () => {
    state.summary.mockResolvedValue({ ids: [track.id, other.id], tracks: [track] });
    await state.client.fetchQuery(options());
    await useFavoriteActions().toggle(other);
    expect(state.unfavorite).toHaveBeenCalledWith(other.id);
    expect(snapshot()?.ids).toEqual([track.id]);
    expect(rows()).toBeUndefined();
    expect(state.list).not.toHaveBeenCalled();
  });

  it("supports older servers without treating auth or transport errors as missing endpoints", async () => {
    state.summary.mockRejectedValueOnce(new ApiError(404, "missing"));
    state.list.mockResolvedValue([track, other]);
    const data = await state.client.fetchQuery(options());
    expect(data.ids).toEqual([track.id, other.id]);
    expect(rows()).toEqual([track, other]);
    state.summary.mockRejectedValueOnce(new ApiError(401, "unauthorized"));
    await expect(state.client.fetchQuery(options())).rejects.toMatchObject({ status: 401 });
    expect(snapshot()).toBe(data);
    expect(state.list).toHaveBeenCalledOnce();
  });

  it("rolls back only the failed track in both caches", async () => {
    state.client.setQueryData(qk.favorites("user"), [track]);
    state.client.setQueryData(key, { ids: [track.id], tracks: [track], seed: "today" });
    state.unfavorite.mockRejectedValueOnce(new Error("offline"));
    const { toggle } = useFavoriteActions();
    await Promise.all([toggle(track), toggle(other)]);
    expect(snapshot()?.ids.slice().sort()).toEqual(["t1", "t2"]);
    expect(snapshot()?.tracks.map((row) => row.id).sort()).toEqual(["t1", "t2"]);
    expect(rows()?.map((row) => row.id).sort()).toEqual(["t1", "t2"]);
  });

  it("reconciles once after a burst without reloading pages for matching IDs", async () => {
    state.client.setQueryData(qk.favorites("user"), []);
    state.client.setQueryData(key, { ids: [], tracks: [], seed: "today" });
    const full = new QueryObserver(state.client, { ...favoritesQueryOptions("user"), staleTime: Infinity });
    const summary = new QueryObserver(state.client, { ...options(), staleTime: Infinity });
    const stopFull = full.subscribe(() => {});
    const stopSummary = summary.subscribe(() => {});
    state.summary.mockResolvedValue({ ids: [other.id, track.id], tracks: [other, track] });
    const { toggle } = useFavoriteActions();
    await toggle(track);
    await vi.advanceTimersByTimeAsync(300);
    await toggle(other);
    await vi.advanceTimersByTimeAsync(300);
    expect(state.summary).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(500);
    expect(state.summary).toHaveBeenCalledOnce();
    expect(state.list).not.toHaveBeenCalled();
    expect(rows()).toEqual([other, track]);
    stopFull();
    stopSummary();
  });

  it("refreshes the open full list when a different device added an unknown favorite", async () => {
    state.client.setQueryData(qk.favorites("user"), [track]);
    state.list.mockResolvedValue([other, track]);
    state.summary.mockResolvedValue({ ids: [other.id, track.id], tracks: [track] });
    const full = new QueryObserver(state.client, { ...favoritesQueryOptions("user"), staleTime: Infinity });
    const stop = full.subscribe(() => {});
    await state.client.fetchQuery(options());
    await vi.advanceTimersByTimeAsync(50);
    expect(rows()).toEqual([other, track]);
    expect(state.list).toHaveBeenCalledOnce();
    expect(state.summary).toHaveBeenCalledOnce();
    stop();
  });
});

it("reorders and removes known rows on a server edit without reloading pages", async () => {
  const other = { ...track, id: "other" };
  const removed = { ...track, id: "removed" };
  state.client.setQueryData(qk.favorites("user"), [track, removed, other]);
  state.summary.mockResolvedValue({ ids: [other.id, track.id], tracks: [other, track] });
  await state.client.fetchQuery(favoriteSummaryOptions(state.client, "user"));
  expect(rows()).toEqual([other, track]);
  expect(state.list).not.toHaveBeenCalled();
});

it("retains row references when editing a hydrated, unopened full list", async () => {
  const restored = Array.from({ length: 100 }, (_, i) => ({ ...track, id: "old-" + i }));
  state.client.setQueryData(qk.favorites("user"), restored);
  const before = rows()!;
  await useFavoriteActions().toggle(track);
  const after = rows()!;
  expect(before.every((row, i) => row === after[i + 1])).toBe(true);
});

it("does not issue favorite mutations when the app is explicitly offline", async () => {
  onlineManager.setOnline(false);
  try {
    const { toggle, canToggle, removeWithUndo } = useFavoriteActions();
    expect(canToggle(track)).toBe(false);
    expect(removeWithUndo(track)).toBe(false);
    await expect(toggle(track)).resolves.toBe(false);
    expect(state.favorite).not.toHaveBeenCalled();
    expect(state.unfavorite).not.toHaveBeenCalled();
  } finally {
    onlineManager.setOnline(true);
  }
});
