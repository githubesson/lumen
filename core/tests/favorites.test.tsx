// @vitest-environment jsdom
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, type TrackListItem } from "../src/api";
import { createToggleGuard } from "../src/favorites/favorite-toggle";
import { FavoritesProvider, useFavorites } from "../src/favorites/favorites-core";

const auth = vi.hoisted(() => ({ status: "authed" }));
vi.mock("../src/auth/auth-core", () => ({ useAuth: () => auth }));

function deferred<T = void>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((done, fail) => {
    resolve = done;
    reject = fail;
  });
  return { promise, resolve, reject };
}

const row = (id: string): TrackListItem => ({ id, title: id, duration_ms: 1 });
const many = (count: number) => Array.from({ length: count }, (_, i) => `f${i}`);
const wrapper = ({ children }: { children: ReactNode }) => (
  <FavoritesProvider>{children}</FavoritesProvider>
);

/**
 * The server's side: favorites newest first. A response is what the list was
 * when its request arrived, however long it then takes (see `hold`).
 */
const server = {
  list: [] as string[],
  add(id: string) {
    server.list = [id, ...server.list.filter((other) => other !== id)];
  },
  remove(id: string) {
    server.list = server.list.filter((other) => other !== id);
  },
};

/** Keeps the next response of a (mocked) call back until it's released. */
function hold(method: "favoriteSummary" | "listFavoritesPage" | "favorite" | "unfavorite") {
  const gate = deferred();
  const mocked = vi.mocked(api[method] as (...args: unknown[]) => Promise<unknown>);
  const answer = mocked.getMockImplementation()!;
  mocked.mockImplementationOnce(async (...args) => {
    const response = await answer(...args);
    await gate.promise;
    return response;
  });
  return {
    release: () => act(async () => gate.resolve()),
    fail: (error: unknown = new Error("offline")) => act(async () => gate.reject(error)),
  };
}

const pageRequests = () => vi.mocked(api.listFavoritesPage).mock.calls.map(([limit, offset]) => [offset, limit]);
const ids = (tracks: TrackListItem[]) => tracks.map((track) => track.id);
const requests = () =>
  [api.favoriteSummary, api.listFavoritesPage, api.listFavorites].reduce((sum, call) => sum + vi.mocked(call).mock.calls.length, 0);

async function renderFavorites(initial: string[]) {
  server.list = initial;
  const view = renderHook(() => useFavorites(), { wrapper });
  await waitFor(() => expect(view.result.current.loading).toBe(false));
  vi.mocked(api.favoriteSummary).mockClear();
  vi.mocked(api.listFavoritesPage).mockClear();
  return view;
}

beforeEach(() => {
  auth.status = "authed";
  vi.spyOn(api, "favoriteSummary").mockImplementation(async () => ({ ids: [...server.list], tracks: [] }));
  vi.spyOn(api, "listFavoritesPage").mockImplementation(async (limit, offset) =>
    server.list.slice(offset, offset + Math.min(limit, 500)).map(row),
  );
  vi.spyOn(api, "listFavorites").mockImplementation(async () => server.list.map(row));
  vi.spyOn(api, "favorite").mockImplementation(async (id) => server.add(id));
  vi.spyOn(api, "unfavorite").mockImplementation(async (id) => server.remove(id));
});
afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("createToggleGuard", () => {
  it("drops a second run for a key while the first is in flight", async () => {
    const guard = createToggleGuard();
    const first = deferred();
    const task = vi.fn(() => first.promise);
    const running = guard.run("t1", task);
    await expect(guard.run("t1", task)).resolves.toBe(false);
    // Other keys aren't held up.
    await expect(guard.run("t2", async () => {})).resolves.toBe(true);
    first.resolve();
    await expect(running).resolves.toBe(true);
    expect(task).toHaveBeenCalledTimes(1);
    await expect(guard.run("t1", task)).resolves.toBe(true);
  });

  it("releases the key when the task fails", async () => {
    const guard = createToggleGuard();
    await expect(guard.run("t1", () => Promise.reject(new Error("boom")))).rejects.toThrow("boom");
    await expect(guard.run("t1", async () => {})).resolves.toBe(true);
  });
});

describe("FavoritesProvider", () => {
  it("ignores a second toggle of a track while the first request is in flight", async () => {
    const { result } = await renderFavorites([]);
    const request = hold("favorite");
    let first!: Promise<void>;
    act(() => {
      first = result.current.toggle("t1");
    });
    expect(result.current.isFavorite("t1")).toBe(true);
    await act(() => result.current.toggle("t1"));
    // The second tap would have unfavorited concurrently; it's dropped.
    expect(api.unfavorite).not.toHaveBeenCalled();
    expect(result.current.isFavorite("t1")).toBe(true);
    await request.release();
    await act(() => first);
    expect(api.favorite).toHaveBeenCalledTimes(1);
  });

  it("drops an unfavorited row from tracks at once and restores it on failure", async () => {
    const { result } = await renderFavorites(["a", "b", "c"]);
    const request = hold("unfavorite");
    let pending!: Promise<void>;
    act(() => {
      pending = result.current.toggle("b");
    });
    expect(ids(result.current.tracks)).toEqual(["a", "c"]);
    expect(result.current.total).toBe(2);
    await request.fail();
    await act(() => pending);
    expect(result.current.isFavorite("b")).toBe(true);
    expect(ids(result.current.tracks)).toEqual(["a", "b", "c"]);
    expect(result.current.total).toBe(3);
  });

  it("adds a newly favorited track's row once the server has it", async () => {
    const { result } = await renderFavorites(["a"]);
    await act(() => result.current.toggle("new"));
    await waitFor(() => expect(ids(result.current.tracks)).toEqual(["new", "a"]));
    expect(result.current.loading).toBe(false);
  });

  it("doesn't refetch rows after a failed favorite", async () => {
    const { result } = await renderFavorites(["a"]);
    vi.mocked(api.favorite).mockRejectedValue(new Error("offline"));
    await act(() => result.current.toggle("new"));
    expect(result.current.isFavorite("new")).toBe(false);
    expect(requests()).toBe(0);
    expect(ids(result.current.tracks)).toEqual(["a"]);
  });

  it("says the list has loaded, and keeps saying so while a refresh runs", async () => {
    server.list = [];
    const view = renderHook(() => useFavorites(), { wrapper });
    expect(view.result.current.loaded).toBe(false);
    await waitFor(() => expect(view.result.current.loading).toBe(false));
    expect(view.result.current.loaded).toBe(true);
    const next = hold("listFavoritesPage");
    let refresh!: Promise<void>;
    act(() => {
      refresh = view.result.current.refresh();
    });
    expect(view.result.current.loading).toBe(true);
    expect(view.result.current.loaded).toBe(true);
    await next.release();
    await act(() => refresh);
    expect(view.result.current.loading).toBe(false);
  });

  it("isn't loaded until a list arrives", async () => {
    vi.spyOn(console, "warn").mockImplementation(() => {});
    vi.mocked(api.favoriteSummary).mockRejectedValue(new Error("offline"));
    vi.mocked(api.listFavoritesPage).mockRejectedValue(new Error("offline"));
    const view = renderHook(() => useFavorites(), { wrapper });
    await waitFor(() => expect(view.result.current.loading).toBe(false));
    expect(view.result.current.error).not.toBeNull();
    expect(view.result.current.loaded).toBe(false);
    expect(view.result.current.total).toBeNull();
  });

  it("keeps a track unfavorited during the row fetch hidden", async () => {
    const { result } = await renderFavorites(["a"]);
    const rows = hold("listFavoritesPage");
    await act(() => result.current.toggle("new"));
    await act(() => result.current.toggle("a"));
    await rows.release();
    await waitFor(() => expect(ids(result.current.tracks)).toEqual(["new"]));
    expect(result.current.isFavorite("a")).toBe(false);
  });

  it("matches a library track's bare id with its prefixed favorite", async () => {
    const id = "58c37e70-9240-4f73-807b-fad969aa7e31";
    const { result } = await renderFavorites([`local:${id}`, "tidal:1"]);
    expect(result.current.isFavorite(id)).toBe(true);
    expect(result.current.isFavorite(`local:${id}`)).toBe(true);
    await act(() => result.current.toggle(id));
    expect(api.unfavorite).toHaveBeenCalledExactlyOnceWith(id);
    expect(ids(result.current.tracks)).toEqual(["tidal:1"]);
    await act(() => result.current.toggle(id));
    expect(api.favorite).toHaveBeenCalledExactlyOnceWith(id);
    expect(ids(result.current.tracks)).toEqual([`local:${id}`, "tidal:1"]);
  });
});

describe("FavoritesProvider with a long list", () => {
  it("knows every favorite from one request and the first rows from another", async () => {
    server.list = many(20_000);
    const { result } = renderHook(() => useFavorites(), { wrapper });
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(requests()).toBe(2);
    expect(pageRequests()).toEqual([[0, 100]]);
    expect(result.current.total).toBe(20_000);
    expect(result.current.isFavorite("f19999")).toBe(true);
    expect(result.current.tracks).toHaveLength(100);
    expect(result.current.hasMore).toBe(true);
  });

  it("shows the first rows without waiting for the ids, and the ids without the rows", async () => {
    server.list = many(300);
    const summary = hold("favoriteSummary");
    const { result } = renderHook(() => useFavorites(), { wrapper });
    await waitFor(() => expect(result.current.loaded).toBe(true));
    expect(result.current.tracks).toHaveLength(100);
    expect(result.current.total).toBeNull();
    await summary.release();
    expect(result.current.total).toBe(300);

    server.add("new");
    const rows = hold("listFavoritesPage");
    act(() => void result.current.refresh());
    await waitFor(() => expect(result.current.isFavorite("new")).toBe(true));
    await rows.release();
    expect(ids(result.current.tracks)[0]).toBe("new");
  });

  it("fetches ten rows at most for a new favorite, and none for others", async () => {
    const { result } = await renderFavorites(many(20_000));
    await act(() => result.current.toggle("new"));
    await waitFor(() => expect(ids(result.current.tracks)[0]).toBe("new"));
    expect(requests()).toBe(1);
    expect(pageRequests()).toEqual([[0, 10]]);
    expect(result.current.total).toBe(20_001);
    // Removing it, and a row that's known coming back.
    await act(() => result.current.toggle("new"));
    await act(() => result.current.toggle("new"));
    expect(ids(result.current.tracks)[0]).toBe("new");
    expect(requests()).toBe(1);
  });

  it("fetches the rows of a whole selection's new favorites once", async () => {
    const { result } = await renderFavorites(many(1_000));
    await act(async () => {
      await Promise.all(["x", "y", "z"].map((id) => result.current.toggle(id)));
    });
    await waitFor(() => expect(ids(result.current.tracks).slice(0, 4)).toEqual(["z", "y", "x", "f0"]));
    expect(pageRequests()).toEqual([[0, 12]]);
  });

  it("asks for a selection's rows when the last one lands, and only for those", async () => {
    const { result } = await renderFavorites(many(1_000));
    // That leaves fewer rows than were loaded first, which is no reason to load more.
    for (const id of ["f3", "f4", "f5"]) await act(() => result.current.toggle(id));
    const last = hold("favorite");
    act(() => void result.current.toggle("x"));
    await act(() => result.current.toggle("y"));
    act(() => result.current.loadTo(50));
    await act(async () => {});
    expect(requests()).toBe(0);
    await last.release();
    expect(ids(result.current.tracks).slice(0, 3)).toEqual(["y", "x", "f0"]);
    expect(pageRequests()).toEqual([[0, 11]]);
  });

  it("makes a track a favorite, or not, without a request if it is so", async () => {
    const { result } = await renderFavorites(["a"]);
    await act(() => result.current.setFavorite("a", true));
    await act(() => result.current.setFavorite("b", false));
    expect(api.favorite).not.toHaveBeenCalled();
    expect(api.unfavorite).not.toHaveBeenCalled();
    await act(() => result.current.setFavorite("b", true));
    await act(() => result.current.setFavorite("a", false));
    expect(server.list).toEqual(["b"]);
    expect([...result.current.ids]).toEqual(["b"]);
  });

  it("revalidates with two requests, and joins a refresh that's running", async () => {
    const { result } = await renderFavorites(many(5_000));
    await act(async () => {
      await Promise.all([result.current.refresh(), result.current.refresh()]);
    });
    expect(requests()).toBe(2);
  });

  it("loads further rows as the list is scrolled", async () => {
    const { result } = await renderFavorites(many(5_000));
    act(() => result.current.loadTo(50));
    await act(async () => {});
    expect(requests()).toBe(0);
    act(() => result.current.loadTo(70));
    await waitFor(() => expect(result.current.tracks).toHaveLength(600));
    act(() => result.current.loadTo(500));
    await act(async () => {});
    expect(pageRequests()).toEqual([[100, 500]]);
  });

  it("loads the whole list in order, three pages at a time, and once", async () => {
    const { result } = await renderFavorites(many(5_000));
    let open = 0;
    let most = 0;
    const answer = vi.mocked(api.listFavoritesPage).getMockImplementation()!;
    vi.mocked(api.listFavoritesPage).mockImplementation(async (...args) => {
      open += 1;
      most = Math.max(most, open);
      const page = await answer(...args);
      open -= 1;
      return page;
    });
    let list!: TrackListItem[];
    await act(async () => {
      list = await result.current.loadAll();
    });
    expect(ids(list)).toEqual(server.list);
    expect(result.current.hasMore).toBe(false);
    expect(most).toBe(3);
    expect(requests()).toBe(10);
    await act(() => result.current.loadAll());
    expect(requests()).toBe(10);
  });

  it("shows rows it knows after a refresh and fetches them again as they're reached", async () => {
    const { result } = await renderFavorites(many(2_000));
    await act(() => result.current.loadAll());
    vi.mocked(api.listFavoritesPage).mockClear();
    await act(() => result.current.refresh());
    expect(result.current.tracks).toHaveLength(2_000);
    expect(pageRequests()).toEqual([[0, 100]]);
    vi.mocked(api.listFavoritesPage).mockImplementation(async (limit, offset) =>
      server.list.slice(offset, offset + limit).map((id) => ({ ...row(id), title: "Renamed" })),
    );
    act(() => result.current.loadTo(200));
    await waitFor(() => expect(result.current.tracks[200].title).toBe("Renamed"));
    expect(result.current.tracks[1_000].title).toBe("f1000");
  });
});

describe("FavoritesProvider while requests are out", () => {
  it("doesn't bring a like back that was undone while its row loaded", async () => {
    const { result } = await renderFavorites(many(1_000));
    const rows = hold("listFavoritesPage");
    await act(() => result.current.toggle("new"));
    await act(() => result.current.toggle("new"));
    // The response was put together before the unlike, so it has the track.
    await rows.release();
    expect(result.current.isFavorite("new")).toBe(false);
    expect(ids(result.current.tracks)[0]).toBe("f0");
    await act(() => result.current.toggle("new"));
    expect(ids(result.current.tracks)[0]).toBe("new");
    expect(server.list[0]).toBe("new");
    expect(result.current.total).toBe(1_001);
  });

  it("keeps toggles made during a refresh, sent before its response or still on their way", async () => {
    const { result } = await renderFavorites(many(1_000));
    const summary = hold("favoriteSummary");
    const rows = hold("listFavoritesPage");
    act(() => void result.current.refresh());
    await act(() => result.current.toggle("f0"));
    await act(() => result.current.toggle("f900"));
    await act(() => result.current.toggle("new"));
    const last = hold("unfavorite");
    act(() => void result.current.toggle("f1"));
    // This one won't get there.
    server.list.splice(1, 0, "f1");
    await summary.release();
    await rows.release();
    for (const id of ["f0", "f1", "f900"]) expect(result.current.isFavorite(id)).toBe(false);
    expect(ids(result.current.tracks).slice(0, 2)).toEqual(["new", "f2"]);
    expect(result.current.total).toBe(998);
    // The refresh had it, so a failure puts it back where it was.
    await last.fail();
    expect(ids(result.current.tracks).slice(0, 3)).toEqual(["new", "f1", "f2"]);
    await act(() => result.current.refresh());
    expect([...result.current.ids]).toEqual(server.list);
  });

  it("picks up what another device changed", async () => {
    const { result } = await renderFavorites(many(1_000));
    server.add("there");
    // Along with a favorite of its own...
    await act(() => result.current.toggle("here"));
    await waitFor(() => expect(ids(result.current.tracks).slice(0, 3)).toEqual(["here", "there", "f0"]));
    expect(result.current.total).toBe(1_002);
    // ...and with a refresh.
    server.remove("f700");
    await act(() => result.current.refresh());
    expect([...result.current.ids]).toEqual(server.list);
  });

  it("doesn't let an answer from before a refresh undo it", async () => {
    const { result } = await renderFavorites(["a", "b"]);
    const row = hold("listFavoritesPage");
    await act(() => result.current.toggle("new"));
    server.remove("a");
    server.add("there");
    act(() => void result.current.refresh());
    await row.release();
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(ids(result.current.tracks)).toEqual(["there", "new", "b"]);
    expect([...result.current.ids]).toEqual(server.list);
  });

  it("keeps the ids' order when the first rows are from before them", async () => {
    const { result } = await renderFavorites(many(300));
    const rows = hold("listFavoritesPage");
    vi.mocked(api.favoriteSummary).mockImplementationOnce(async () => {
      await Promise.resolve();
      server.add("there");
      return { ids: [...server.list], tracks: [] };
    });
    act(() => void result.current.refresh());
    await rows.release();
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(ids(result.current.tracks).slice(0, 2)).toEqual(["there", "f0"]);
    expect([...result.current.ids]).toEqual(server.list);
  });

  it("puts tracks favorited at the same time in the server's order", async () => {
    const { result } = await renderFavorites(["a", "b", "c"]);
    await act(() => result.current.toggle("a"));
    await act(() => result.current.toggle("b"));
    const first = hold("favorite");
    act(() => void result.current.toggle("a"));
    await act(() => result.current.toggle("b"));
    await first.release();
    expect(server.list).toEqual(["b", "a", "c"]);
    expect(ids(result.current.tracks)).toEqual(server.list);
  });

  it("leaves a like where the server has it when it's confirmed during a refresh", async () => {
    for (const later of [1, 35]) {
      const { result, unmount } = await renderFavorites(many(300));
      await act(() => result.current.toggle("f50"));
      const like = hold("favorite");
      act(() => void result.current.toggle("f50"));
      for (let i = 0; i < later; i++) server.add(`there${i}`);
      const summary = hold("favoriteSummary");
      const rows = hold("listFavoritesPage");
      act(() => void result.current.refresh());
      await like.release();
      await summary.release();
      await rows.release();
      await waitFor(() => expect(result.current.loading).toBe(false));
      expect([...result.current.ids]).toEqual(server.list);
      expect(ids(result.current.tracks)).toEqual(server.list.slice(0, result.current.tracks.length));
      unmount();
    }
  });

  it("ends the rows where some are missing, however many were added elsewhere", async () => {
    const { result } = await renderFavorites(many(300));
    for (let i = 0; i < 101; i++) server.add(`there${i}`);
    const rows = hold("listFavoritesPage");
    act(() => void result.current.refresh());
    await waitFor(() => expect(result.current.total).toBe(401));
    // What's known stays until the newest are here.
    expect(ids(result.current.tracks)).toEqual(many(100));
    await rows.release();
    expect(ids(result.current.tracks)).toEqual(server.list.slice(0, 100));
    await act(() => result.current.toggle("there50"));
    expect(ids(result.current.tracks)).toEqual(server.list.slice(0, 99));
    expect(result.current.hasMore).toBe(true);
    let list!: TrackListItem[];
    await act(async () => {
      list = await result.current.loadAll();
    });
    expect(ids(list)).toEqual(server.list);
  });

  it("finishes a full load around likes on their way", async () => {
    const { result } = await renderFavorites(["a", "b"]);
    await act(() => result.current.toggle("a"));
    const last = hold("favorite");
    act(() => void result.current.toggle("a"));
    await act(() => result.current.toggle("new"));
    const done = vi.fn();
    await act(async () => void result.current.loadAll().then((list) => done(ids(list))));
    expect(done).not.toHaveBeenCalled();
    await act(() => result.current.toggle("new"));
    await last.release();
    expect(done).toHaveBeenCalledExactlyOnceWith(["a", "b"]);
  });

  it("completes the list when it's changed elsewhere halfway", async () => {
    const { result } = await renderFavorites(many(3_000));
    const answer = vi.mocked(api.listFavoritesPage).getMockImplementation()!;
    let calls = 0;
    vi.mocked(api.listFavoritesPage).mockImplementation(async (...args) => {
      calls += 1;
      if (calls === 4) for (const id of many(700)) server.remove(id);
      if (calls === 5) server.add("there");
      return answer(...args);
    });
    let list!: TrackListItem[];
    await act(async () => {
      list = await result.current.loadAll();
    });
    expect(ids(list)).toEqual(server.list);
    expect(result.current.hasMore).toBe(false);
  });
});

describe("FavoritesProvider when requests fail", () => {
  beforeEach(() => {
    vi.spyOn(console, "warn").mockImplementation(() => {});
  });

  it("keeps the ids when only the rows fail, and asks again for just those", async () => {
    vi.useFakeTimers();
    server.list = many(300);
    vi.mocked(api.listFavoritesPage).mockRejectedValueOnce(new Error("offline"));
    const { result } = renderHook(() => useFavorites(), { wrapper });
    await act(async () => {});
    expect(result.current.error).not.toBeNull();
    expect(result.current.isFavorite("f299")).toBe(true);
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    expect(result.current.error).toBeNull();
    expect(result.current.tracks).toHaveLength(100);
    expect(api.favoriteSummary).toHaveBeenCalledTimes(1);
  });

  it("resumes a load that broke off, keeping the rows it had", async () => {
    const { result } = await renderFavorites(many(5_000));
    vi.useFakeTimers();
    const answer = vi.mocked(api.listFavoritesPage).getMockImplementation()!;
    let online = 5;
    vi.mocked(api.listFavoritesPage).mockImplementation(async (...args) => {
      online -= 1;
      if (online < 0) throw new TypeError("Failed to fetch");
      return answer(...args);
    });
    const done = vi.fn();
    act(() => void result.current.loadAll().then(done));
    await act(async () => {});
    expect(result.current.error).not.toBeNull();
    expect(result.current.tracks).toHaveLength(100 + 5 * 500);
    expect(done).not.toHaveBeenCalled();
    online = Infinity;
    vi.mocked(api.listFavoritesPage).mockClear();
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    expect(pageRequests()[0]).toEqual([2_600, 500]);
    expect(requests()).toBe(5);
    expect(ids(done.mock.calls[0][0])).toEqual(server.list);
    expect(result.current.error).toBeNull();
  });

  it("stops retrying after a while, or at once when it's refused, and starts again when asked", async () => {
    vi.useFakeTimers();
    server.list = many(300);
    vi.mocked(api.listFavoritesPage).mockRejectedValue(new Error("offline"));
    const { result } = renderHook(() => useFavorites(), { wrapper });
    await act(() => vi.advanceTimersByTimeAsync(3_600_000));
    expect(api.listFavoritesPage).toHaveBeenCalledTimes(6);

    vi.mocked(api.listFavoritesPage).mockClear().mockRejectedValue(new ApiError(403, "no"));
    await act(() => result.current.refresh());
    await act(() => vi.advanceTimersByTimeAsync(3_600_000));
    expect(api.listFavoritesPage).toHaveBeenCalledTimes(1);

    vi.mocked(api.listFavoritesPage).mockImplementation(async (limit, offset) => server.list.slice(offset, offset + limit).map(row));
    await act(() => result.current.refresh());
    expect(result.current).toMatchObject({ error: null, loaded: true, total: 300 });
  });

  it("pages through the list on a server without the summary", async () => {
    for (const error of [new ApiError(404, "not found"), new ApiError(200, "Unexpected non-JSON response from the server.")]) {
      vi.mocked(api.favoriteSummary).mockRejectedValue(error);
      const { result, unmount } = await renderFavorites(many(1_200));
      expect(result.current).toMatchObject({ error: null, total: 1_200, hasMore: false });
      expect(ids(result.current.tracks)).toEqual(server.list);
      vi.mocked(api.listFavorites).mockClear();
      await act(() => result.current.toggle("new"));
      await waitFor(() => expect(ids(result.current.tracks)[0]).toBe("new"));
      expect(api.listFavorites).not.toHaveBeenCalled();
      unmount();
    }
  });

  it("stops everything at sign-out", async () => {
    const { result, rerender } = await renderFavorites(many(5_000));
    vi.useFakeTimers();
    vi.mocked(api.listFavoritesPage).mockRejectedValue(new Error("offline"));
    const failed = vi.fn();
    act(() => void result.current.loadAll().catch(failed));
    await act(async () => {});
    vi.mocked(api.listFavoritesPage).mockClear();
    auth.status = "guest";
    rerender();
    await act(() => vi.advanceTimersByTimeAsync(3_600_000));
    expect(failed).toHaveBeenCalledOnce();
    expect(requests()).toBe(0);
  });
});
