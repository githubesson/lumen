import { dehydrate, focusManager, hydrate, QueryClient, QueryObserver } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { PlaylistTracks, TrackListItem } from "@music-library/core";
import { favoriteSummaryOptions, favoritesQueryOptions, useFavoriteActions } from "../context/favorites";
import type { FavoriteSummary } from "../lib/favorite-data";
import {
  playlistTracksOptions, removeFromPlaylist, reorderPlaylist, type PlaylistSnapshot,
} from "../lib/playlist-tracks-query";
import { invalidateLibrary, qk } from "../lib/query-keys";
import { retryQuery } from "../lib/query-policy";
import { cachedSiriCatalog, loadSiriMediaQueue } from "../lib/siri-media";

// How often the app downloads its long lists: against a server that sends
// ETags, changes behind the app's back and loses answers.

const state = vi.hoisted(() => ({ client: null as unknown as QueryClient }));
vi.mock("react-native", () => ({
  AppState: { addEventListener: () => ({ remove: () => undefined }) },
}));
// The actions hook only needs stable callbacks; call it outside a renderer.
vi.mock("react", async (importOriginal) => ({
  ...(await importOriginal<typeof import("react")>()),
  useCallback: <T,>(fn: T) => fn,
}));
vi.mock("@tanstack/react-query", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@tanstack/react-query")>()),
  useQueryClient: () => state.client,
}));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  useAuth: () => ({ me: { id: "user" } }),
}));

const song = (id: string): TrackListItem => ({ id, title: `Song ${id}`, duration_ms: 1, favorited: true });
const [a, b, c, d] = ["a", "b", "c", "d"].map(song);

const server = {
  favorites: [] as TrackListItem[],
  playlist: { tracks: [] } as PlaylistTracks,
  /** Before ETags, `limit=all` and receipts. */
  old: false,
  /** Edits happen, and their answers never arrive. */
  loseAnswers: false,
  /** Edits happen and are accepted, and their receipts never arrive. */
  loseReceipts: false,
  held: new Map<string, Promise<void>>(),
  log: [] as string[],
};

const shelf = () => server.favorites.slice(0, 12);
const tag = (value: unknown) => encodeURIComponent(JSON.stringify(value));
const summaryTag = (ids = server.favorites.map((row) => row.id)) => `"${tag(ids)}-${tag(shelf())}"`;
const listTag = (value: unknown) => `"${tag(value)}"`;

function without(list: PlaylistTracks, position: number): PlaylistTracks {
  return {
    ...list,
    tracks: list.tracks.filter((row) => row.position !== position)
      .map((row) => (row.position > position ? { ...row, position: row.position - 1 } : row)),
  };
}

async function answer(path: string, init: RequestInit): Promise<Response> {
  const url = new URL(path, "https://test.invalid");
  const query = url.searchParams;
  const route = url.pathname.replace("/api/", "");
  const sent = (init.headers as Record<string, string>)["If-None-Match"];
  const read = (value: unknown, etag: string) => {
    if (server.old) return Response.json(value);
    if (sent === etag) return new Response(null, { status: 304, headers: { ETag: etag } });
    return Response.json(value, { headers: { ETag: etag } });
  };
  const edited = (receipt: object | null) => {
    if (server.loseAnswers) throw new TypeError("Network request failed");
    if (server.loseReceipts) {
      return new Response(new ReadableStream(), { headers: { "Content-Type": "application/json" } });
    }
    return receipt && !server.old ? Response.json(receipt) : new Response(null, { status: 204 });
  };
  if (route === "favorites/summary") {
    return read({ ids: server.favorites.map((row) => row.id), tracks: shelf() }, summaryTag());
  }
  if (route === "favorites") {
    const rows = server.favorites;
    if (query.get("limit") === "all" && !server.old) return read(rows, listTag(rows));
    const [limit, offset] = [Number(query.get("limit")) || 200, Number(query.get("offset"))];
    return read(rows.slice(offset, offset + limit), "");
  }
  if (route === "playlists/p/tracks") return read(server.playlist, listTag(server.playlist));
  if (route.startsWith("playlists/p/tracks/")) {
    const known = query.get("base") === listTag(server.playlist);
    const position = Number(route.split("/").at(-1));
    const entry = server.playlist.tracks.find((row) => row.position === position);
    const track = server.old ? null : query.get("track");
    if (track && entry?.db_track_id !== track) return new Response("changed", { status: 409 });
    if (!entry) return new Response("not found", { status: 404 });
    server.playlist = without(server.playlist, position);
    return edited(known ? { etag: listTag(server.playlist) } : null);
  }
  if (route === "playlists/p/order") {
    const { track_ids: order } = JSON.parse(String(init.body)) as { track_ids: string[] };
    const rows = order.flatMap((id) => server.playlist.tracks.filter((row) => row.track_id === id));
    if (rows.length !== order.length || rows.length !== server.playlist.tracks.length) {
      return new Response("not a permutation", { status: 400 });
    }
    server.playlist = { tracks: rows.map((row, position) => ({ ...row, position })) };
    return edited(null);
  }
  const id = route.split("/")[1];
  const ids = server.favorites.map((row) => row.id);
  const base = query.get("base")?.split("-")[0];
  server.favorites = server.favorites.filter((row) => row.id !== id);
  if (init.method === "POST") server.favorites = [song(id), ...server.favorites];
  const known = base === summaryTag(ids).split("-")[0] &&
    (init.method === "POST" || Number(query.get("at")) === ids.indexOf(id));
  // An empty shelf is left out.
  return edited(known ? { etag: summaryTag(), ...(shelf().length && { tracks: shelf() }) } : null);
}

/** Keeps the next answer to `what` under way until the returned function is called. */
function hold(what: string) {
  let arrive!: () => void;
  server.held.set(what, new Promise<void>((resolve) => (arrive = resolve)));
  return arrive;
}

const favorites = () => state.client.getQueryData<TrackListItem[]>(qk.favorites("user"));
const summary = () => state.client.getQueryData<FavoriteSummary>(qk.favoriteSummary("user"));

const openHome = () => new QueryObserver(state.client, {
  ...favoriteSummaryOptions(state.client, "user"), staleTime: 60_000,
}).subscribe(() => {});
const openFavorites = () => new QueryObserver(state.client, {
  ...favoritesQueryOptions("user"), staleTime: 60_000,
}).subscribe(() => {});

/** Comes back to the app after a while. Returns what that asked the server. */
async function resume() {
  server.log = [];
  await vi.advanceTimersByTimeAsync(120_000);
  focusManager.setFocused(false);
  focusManager.setFocused(true);
  await vi.advanceTimersByTimeAsync(1000);
  return server.log;
}

function expectCurrent() {
  expect(summary()?.ids).toEqual(server.favorites.map((row) => row.id));
  expect(summary()?.tracks).toEqual(shelf());
  expect(favorites()?.map((row) => row.id)).toEqual(server.favorites.map((row) => row.id));
}

beforeEach(() => {
  vi.useFakeTimers();
  state.client = new QueryClient({ defaultOptions: { queries: { gcTime: Infinity, retry: false } } });
  state.client.mount();
  Object.assign(server, {
    favorites: [a, b, c], old: false, loseAnswers: false, loseReceipts: false, held: new Map(), log: [],
    playlist: {
      tracks: [a, b, c].map((row, position) => ({ ...row, track_id: row.id, db_track_id: `db-${row.id}`, position })),
    },
  });
  vi.stubGlobal("fetch", vi.fn(async (path: string, init: RequestInit) => {
    const response = answer(path, init);
    const what = `${init.method ?? "GET"} ${path.split("?")[0].replace("/api/", "")}`;
    server.log.push(`${what} ${await response.then((r) => r.status, () => "lost")}`);
    const held = server.held.get(what);
    server.held.delete(what);
    await held;
    return response;
  }));
});
afterEach(() => {
  state.client.unmount();
  state.client.clear();
  focusManager.setFocused(undefined);
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe("favorites", () => {
  let close: (() => void)[];
  beforeEach(async () => {
    close = [openHome(), openFavorites()];
    await vi.advanceTimersByTimeAsync(1000);
    expectCurrent();
  });
  afterEach(() => close.forEach((stop) => stop()));

  it("downloads nothing again on return when nothing changed", async () => {
    const [before, row] = [favorites(), summary()?.tracks[0]];
    expect(await resume()).toEqual(["GET favorites/summary 304", "GET favorites 304"]);
    expect(favorites()).toBe(before);
    expect(summary()?.tracks[0]).toBe(row);
    // The copies are as good as new: the next return finds them unchanged too.
    expect(await resume()).toEqual(["GET favorites/summary 304", "GET favorites 304"]);
  });

  it("shows what changed elsewhere, and only then downloads", async () => {
    server.favorites = [d, a, { ...b, title: "Renamed" }];
    const log = await resume();
    expect(log.slice(0, 2)).toEqual(["GET favorites/summary 200", "GET favorites 200"]);
    expectCurrent();
    expect(favorites()?.[2].title).toBe("Renamed");
    expect(await resume()).toEqual(["GET favorites/summary 304", "GET favorites 304"]);
  });

  it("reads nothing after a toggle the server confirms", async () => {
    const { toggle } = useFavoriteActions();
    server.log = [];
    await toggle(d);
    await vi.advanceTimersByTimeAsync(1000);
    expectCurrent();
    await toggle(b);
    await vi.advanceTimersByTimeAsync(1000);
    expectCurrent();
    expect(server.log).toEqual(["POST tracks/d/favorite 200", "DELETE tracks/b/favorite 200"]);
    // The confirmed summary is the server's own; the edited rows are sent once.
    expect(await resume()).toEqual(["GET favorites/summary 304", "GET favorites 200"]);
    expectCurrent();
  });

  it("empties the shelf with the last favorite", async () => {
    const { toggle } = useFavoriteActions();
    for (const row of [a, b, c]) await toggle(row);
    await vi.advanceTimersByTimeAsync(1000);
    expect(summary()).toMatchObject({ ids: [], tracks: [] });
    expect(await resume()).toEqual(["GET favorites/summary 304", "GET favorites 200"]);
  });

  it("reads the list after a toggle that wasn't the only change", async () => {
    const { toggle } = useFavoriteActions();
    server.favorites = [d, a, b, c];
    server.log = [];
    await toggle(b);
    await vi.advanceTimersByTimeAsync(1000);
    expect(server.log).toEqual(["DELETE tracks/b/favorite 204", "GET favorites/summary 200"]);
    expectCurrent();
  });

  it("reads the summary once after overlapping toggles", async () => {
    const { toggle } = useFavoriteActions();
    server.log = [];
    await Promise.all([toggle(d), toggle(a), toggle(c)]);
    await vi.advanceTimersByTimeAsync(1000);
    expect(server.log.filter((line) => line.startsWith("GET"))).toEqual(["GET favorites/summary 200"]);
    expectCurrent();
  });

  it("doesn't take one toggle's receipt for a later one's", async () => {
    const { toggle } = useFavoriteActions();
    // Without the full list, which would give a mix-up away.
    close[1]();
    state.client.removeQueries({ queryKey: qk.favorites("user") });
    const arrive = hold("POST tracks/d/favorite");
    const first = toggle(d);
    await vi.advanceTimersByTimeAsync(10);
    server.loseAnswers = true;
    await toggle(a);
    expect(summary()?.ids).toEqual(["d", "a", "b", "c"]);
    arrive();
    await first;
    await vi.advanceTimersByTimeAsync(1000);
    expect(summary()?.ids).toEqual(["d", "b", "c"]);
  });

  it("keeps a toggle that was accepted when its receipt stalls", async () => {
    const { toggle } = useFavoriteActions();
    server.loseReceipts = true;
    const toggled = toggle(d);
    await vi.advanceTimersByTimeAsync(30_000);
    await toggled;
    expect(summary()?.ids).toEqual(["d", "a", "b", "c"]);
    await vi.advanceTimersByTimeAsync(1000);
    expect(server.log.at(-1)).toBe("GET favorites/summary 200");
    expectCurrent();
  });

  it("ends up with the server's list when a toggle's answer is lost", async () => {
    const { toggle } = useFavoriteActions();
    server.loseAnswers = true;
    await toggle(d);
    expect(summary()?.ids).toEqual(["a", "b", "c"]);
    await vi.advanceTimersByTimeAsync(1000);
    expect(server.favorites[0].id).toBe("d");
    expectCurrent();
  });

  it("still catches up on the rows a toggle interrupted", async () => {
    const { toggle } = useFavoriteActions();
    // Past what the summary's shelf shows, so only the full list has it.
    server.favorites = [d, a, b, c];
    const arrive = hold("GET favorites");
    await resume();
    expect(favorites()).toHaveLength(3);
    await toggle(a);
    arrive();
    await vi.advanceTimersByTimeAsync(1000);
    expectCurrent();
  });

  it("works as before with a server without ETags", async () => {
    const { toggle } = useFavoriteActions();
    server.old = true;
    server.favorites = Array.from({ length: 503 }, (_, i) => song(`s${i}`));
    // The first page answers a request it doesn't know, then come the rest.
    expect((await resume()).filter((line) => line === "GET favorites 200")).toHaveLength(3);
    expectCurrent();
    server.log = [];
    await toggle(d);
    await vi.advanceTimersByTimeAsync(1000);
    expect(server.log).toEqual(["POST tracks/d/favorite 204", "GET favorites/summary 200"]);
    expectCurrent();
  });
});

describe("playlist reads during library changes", () => {
  it.each(["older", "matching"])("only applies a recheck 304 to its own rows (%s write)", async (write) => {
    const options = playlistTracksOptions("user", "p");
    const key = options.queryKey;
    const old = without(server.playlist, 1);
    const before = state.client.setQueryData(key, { ...old, etag: listTag(old) })!;
    const arrive = hold("GET playlists/p/tracks");
    const pending = state.client.fetchQuery(options);
    await vi.advanceTimersByTimeAsync(1);
    invalidateLibrary(state.client);
    const finish = hold("GET playlists/p/tracks");
    arrive();
    await vi.advanceTimersByTimeAsync(1);
    expect(server.log).toEqual(["GET playlists/p/tracks 200", "GET playlists/p/tracks 304"]);

    const fresh = { ...server.playlist, etag: listTag(server.playlist) };
    const replacement = state.client.setQueryData(key, write === "older" ? { ...before } : fresh);
    finish();
    if (write === "older") {
      expect(replacement).toBe(before);
      await expect(pending).rejects.toThrow("superseded");
    } else await expect(pending).resolves.toEqual(fresh);
    expect(state.client.getQueryData(key)).toBe(replacement);
    expect(state.client.getQueryState(key)?.isInvalidated).toBe(write === "older");
  });

  it.each(["cold", "invalidated"])("doesn't let a late %s Siri read hide a library edit", async (start) => {
    const key = qk.playlistTracks("user", "p");
    if (start === "invalidated") {
      state.client.setQueryData(key, server.playlist);
      invalidateLibrary(state.client);
    }
    const initial = state.client.getQueryState(key);
    const arrive = hold("GET playlists/p/tracks");
    const pending = cachedSiriCatalog(state.client, "user", () => false).listPlaylistTracks("p");
    await vi.advanceTimersByTimeAsync(1);
    server.playlist = without(server.playlist, 1);
    invalidateLibrary(state.client, { kind: "album", id: "album" });
    arrive();
    await pending;
    expect(state.client.getQueryState(key)).toBe(initial);
  });

  it.each(["unchanged", "restore", "newer edit", "legacy"])(
    "validates the first cold answer without publishing it early (%s)",
    async (scenario) => {
      server.old = scenario === "legacy";
      const options = playlistTracksOptions("user", "p");
      const arrive = hold("GET playlists/p/tracks");
      const pending = state.client.fetchQuery(options);
      await vi.advanceTimersByTimeAsync(1);
      invalidateLibrary(state.client);
      const finish = hold("GET playlists/p/tracks");
      arrive();
      await vi.advanceTimersByTimeAsync(1);
      expect(state.client.getQueryData(options.queryKey)).toBeUndefined();
      expect(server.log).toEqual(["GET playlists/p/tracks 200", `GET playlists/p/tracks ${server.old ? 200 : 304}`]);

      const other = without(server.playlist, 1);
      const replacement = { ...other, etag: listTag(other) };
      if (scenario === "restore") {
        const disk = new QueryClient();
        disk.setQueryData(options.queryKey, replacement, { updatedAt: Date.now() - 86_400_000 });
        hydrate(state.client, dehydrate(disk));
        disk.clear();
      } else if (scenario === "newer edit") {
        state.client.setQueryData(options.queryKey, replacement);
      }
      finish();
      if (scenario === "newer edit") {
        await expect(pending).rejects.toThrow("superseded");
        expect(state.client.getQueryData(options.queryKey)).toEqual(replacement);
        expect(state.client.getQueryState(options.queryKey)?.isInvalidated).toBe(true);
        return;
      }
      const expected = server.old ? server.playlist : { ...server.playlist, etag: listTag(server.playlist) };
      await expect(pending).resolves.toEqual(expected);
      expect(state.client.getQueryData(options.queryKey)).toEqual(expected);
    },
  );

  it.each(["cold", "warm"])("refreshes a %s playlist screen without waiting for a retry", async (start) => {
    const options = playlistTracksOptions("user", "p");
    if (start === "warm") {
      state.client.setQueryData(options.queryKey, { ...server.playlist, etag: listTag(server.playlist) });
    }
    const arrive = hold("GET playlists/p/tracks");
    const observer = new QueryObserver(state.client, { ...options, retry: retryQuery });
    const close = observer.subscribe(() => {});
    await vi.advanceTimersByTimeAsync(1);
    server.playlist = without(server.playlist, 1);
    invalidateLibrary(state.client);
    arrive();
    await vi.advanceTimersByTimeAsync(1);

    expect(observer.getCurrentResult().data?.tracks).toEqual(server.playlist.tracks);
    expect(server.log).toEqual([
      `GET playlists/p/tracks ${start === "warm" ? 304 : 200}`, "GET playlists/p/tracks 200",
    ]);
    close();
  });

  it.each(["query", "Siri"])("uses a full %s response when older rows hydrate mid-request", async (reader) => {
    const options = playlistTracksOptions("user", "p");
    const disk = new QueryClient();
    const old = without(server.playlist, 1);
    const updatedAt = Date.now() - 86_400_000;
    disk.setQueryData(options.queryKey, { ...old, etag: listTag(old) }, { updatedAt });
    // The persister marks a last good copy stale after a failed refresh.
    await disk.invalidateQueries({ queryKey: options.queryKey });

    const arrive = hold("GET playlists/p/tracks");
    const pending = reader === "Siri"
      ? cachedSiriCatalog(state.client, "user", () => false).listPlaylistTracks("p")
      : state.client.fetchQuery(options);
    await vi.advanceTimersByTimeAsync(1);
    hydrate(state.client, dehydrate(disk));
    disk.clear();
    expect(state.client.getQueryData(options.queryKey)?.tracks).toEqual(old.tracks);
    arrive();

    const fresh = { ...server.playlist, etag: listTag(server.playlist) };
    await expect(pending).resolves.toEqual(fresh);
    // Siri leaves a concurrent cache write alone, including its original age.
    if (reader === "Siri") expect(state.client.getQueryState(options.queryKey)?.dataUpdatedAt).toBe(updatedAt);
    else expect(state.client.getQueryData(options.queryKey)).toEqual(fresh);
    expect(server.log).toEqual(["GET playlists/p/tracks 200"]);
  });
});

describe("Siri playback after an interrupted playlist read", () => {
  const options = playlistTracksOptions("user", "p");
  const key = options.queryKey;
  const play = (offline = false) => loadSiriMediaQueue(
    { type: "playlist", identifier: "p", lumenId: "p", title: "Playlist" },
    undefined, cachedSiriCatalog(state.client, "user", () => offline),
  );

  async function interrupt(warm = false) {
    if (warm) {
      const old = without(server.playlist, 1);
      state.client.setQueryData(key, { ...old, etag: listTag(old) });
    }
    const arrive = hold("GET playlists/p/tracks");
    const shared = state.client.fetchQuery(options);
    await vi.advanceTimersByTimeAsync(1);
    await state.client.invalidateQueries({ queryKey: key });
    vi.mocked(fetch).mockResolvedValueOnce(new Response("unavailable", { status: 503 }));
    arrive();
    await expect(shared).rejects.toMatchObject({ status: 503 });
    return state.client.getQueryState<PlaylistSnapshot>(key);
  }

  it.each(["disconnect", "deadline"])("can use a preview created after Siri started on %s", async (event) => {
    let fail!: (error: Error) => void;
    vi.mocked(fetch).mockImplementationOnce(() => new Promise((_, reject) => { fail = reject; }));
    const settled = vi.fn();
    const playing = play().then((rows) => settled(rows.map((row) => row.id)), () => settled([]));
    await vi.advanceTimersByTimeAsync(1);
    expect(state.client.getQueryState(key)).toBeUndefined();
    const failed = await interrupt();
    if (event === "deadline") await vi.advanceTimersByTimeAsync(1_000);
    else fail(new TypeError("disconnected"));
    await vi.advanceTimersByTimeAsync(1);
    expect(settled).toHaveBeenCalledWith(["a", "b", "c"]);
    if (event === "deadline") fail(new TypeError("disconnected"));
    await playing;
    expect(state.client.getQueryState(key)).toBe(failed);
  });

  describe.each(["cold", "warm"])("%s cache", (start) => {
    it("plays the preview offline and after a dropped request without publishing it", async () => {
      const failed = await interrupt(start === "warm");
      const expected = [{ id: "a" }, { id: "b" }, { id: "c" }];
      await expect(play(true)).resolves.toMatchObject(expected);
      expect(fetch).toHaveBeenCalledTimes(2);
      vi.mocked(fetch).mockRejectedValueOnce(new TypeError("disconnected"));
      await expect(play()).resolves.toMatchObject(expected);
      expect(state.client.getQueryState(key)).toBe(failed);
    });

    it("uses only the confirmed validator and plays the preview at one second", async () => {
      const failed = await interrupt(start === "warm");
      server.playlist = without(server.playlist, 0);
      const finish = hold("GET playlists/p/tracks");
      const played = vi.fn();
      const queue = play().then((rows) => played(rows.map((row) => row.id)));
      await vi.advanceTimersByTimeAsync(999);
      expect(played).not.toHaveBeenCalled();
      const headers = vi.mocked(fetch).mock.lastCall![1]?.headers as Record<string, string>;
      expect(headers["If-None-Match"]).toBe(failed?.data?.etag);
      await vi.advanceTimersByTimeAsync(1);
      expect(played).toHaveBeenCalledWith(["a", "b", "c"]);
      expect(state.client.getQueryState(key)).toBe(failed);
      finish();
      await queue;
      await vi.advanceTimersByTimeAsync(1);
      expect(state.client.getQueryData(key)?.tracks).toEqual(server.playlist.tracks);
    });
  });

  it("plays the confirmed rows and retires the preview when Siri gets a 304", async () => {
    await interrupt(true);
    server.playlist = without(server.playlist, 1);
    const confirmed = [{ id: "a" }, { id: "c" }];
    await expect(play()).resolves.toMatchObject(confirmed);
    await expect(play(true)).resolves.toMatchObject(confirmed);
    expect(server.log.at(-1)).toContain("304");
  });

  it("drops the preview on refusal even when no confirmed rows existed", async () => {
    await interrupt();
    vi.mocked(fetch).mockResolvedValueOnce(new Response("gone", { status: 410 }));
    await expect(play()).rejects.toMatchObject({ status: 410 });
    await expect(play(true)).rejects.toThrow("Not available offline");
    expect(state.client.getQueryState(key)).toBeUndefined();
  });

  it("does not revive a removed preview at the deadline or on failure", async () => {
    await interrupt();
    let fail!: (error: Error) => void;
    vi.mocked(fetch).mockImplementationOnce(() => new Promise((_, reject) => { fail = reject; }));
    const settled = vi.fn();
    const pending = expect(play().finally(settled)).rejects.toThrow("disconnected");
    await vi.advanceTimersByTimeAsync(1);
    state.client.removeQueries({ queryKey: key });
    await vi.advanceTimersByTimeAsync(1_000);
    expect(settled).not.toHaveBeenCalled();
    fail(new TypeError("disconnected"));
    await pending;
    expect(state.client.getQueryData(key)).toBeUndefined();
  });

  it("follows a replacement without clearing its later invalidation", async () => {
    await interrupt();
    const finish = hold("GET playlists/p/tracks");
    const playing = play();
    await vi.advanceTimersByTimeAsync(1);
    const next = without(server.playlist, 2);
    state.client.setQueryData(key, { ...next, etag: listTag(next) });
    await state.client.invalidateQueries({ queryKey: key });
    const edited = state.client.getQueryState(key);
    await vi.advanceTimersByTimeAsync(1_000);
    finish();
    await expect(playing).resolves.toMatchObject([{ id: "a" }, { id: "b" }]);
    await vi.advanceTimersByTimeAsync(1);
    expect(state.client.getQueryState(key)).toBe(edited);
  });
});

describe("playlist tracks", () => {
  const key = qk.playlistTracks("user", "p");
  const shown = () => state.client.getQueryData<PlaylistSnapshot>(key)!;
  const remove = (position: number, from = shown()) => removeFromPlaylist(state.client, "user", "p", from, position);
  let close: () => void;
  beforeEach(async () => {
    close = new QueryObserver(state.client, playlistTracksOptions("user", "p")).subscribe(() => {});
    await vi.advanceTimersByTimeAsync(100);
    server.log = [];
  });
  afterEach(() => close());

  it("keeps the added track when an earlier Siri response lands during the edit's refetch", async () => {
    const edited = server.playlist;
    server.playlist = without(edited, 2);
    const initial = without(server.playlist, 1);
    state.client.setQueryData(key, { ...initial, etag: listTag(initial) });
    const finishSiri = hold("GET playlists/p/tracks");
    const siri = cachedSiriCatalog(state.client, "user", () => false).listPlaylistTracks("p");
    await vi.advanceTimersByTimeAsync(1);

    server.playlist = edited;
    const finishRefresh = hold("GET playlists/p/tracks");
    const refreshing = state.client.invalidateQueries({ queryKey: key });
    await vi.advanceTimersByTimeAsync(1);
    finishSiri();
    expect((await siri).tracks.map((row) => row.track_id)).toEqual(["a", "b"]);
    finishRefresh();
    await refreshing;

    expect(shown()).toEqual({ ...edited, etag: listTag(edited) });
    expect(server.log).toEqual(["GET playlists/p/tracks 200", "GET playlists/p/tracks 200"]);
  });

  it.each([200, 304])("rechecks an inactive query when an edit overtakes its %i", async (status) => {
    close();
    const options = { ...playlistTracksOptions("user", "p"), staleTime: 120_000 };
    const before = shown();
    if (status === 200) server.playlist = without(server.playlist, 2);
    const arrive = hold("GET playlists/p/tracks");
    const pending = state.client.fetchQuery({ ...options, staleTime: 0 });
    await vi.advanceTimersByTimeAsync(1);
    server.playlist = without(server.playlist, 0);
    await state.client.invalidateQueries({ queryKey: key });
    const finishRefresh = hold("GET playlists/p/tracks");
    arrive();
    await vi.advanceTimersByTimeAsync(1);

    // A background download must not reconcile files against pre-edit rows.
    expect(shown()).toBe(before);
    expect(state.client.getQueryState(key)?.isInvalidated).toBe(true);
    finishRefresh();
    expect((await pending).tracks).toEqual(server.playlist.tracks);
    expect((await state.client.fetchQuery(options)).tracks).toEqual(server.playlist.tracks);
    expect(server.log).toEqual([`GET playlists/p/tracks ${status}`, "GET playlists/p/tracks 200"]);
  });

  it("rechecks an already invalidated read overtaken by a removal", async () => {
    close();
    invalidateLibrary(state.client);
    const options = { ...playlistTracksOptions("user", "p"), staleTime: 120_000 };
    const arrive = hold("GET playlists/p/tracks");
    const pending = state.client.fetchQuery(options);
    await vi.advanceTimersByTimeAsync(1);
    await remove(1);
    arrive();

    expect((await pending).tracks).toEqual(server.playlist.tracks);
    expect((await state.client.fetchQuery(options)).tracks).toEqual(server.playlist.tracks);
    expect(server.log).toEqual([
      "GET playlists/p/tracks 304", "DELETE playlists/p/tracks/1 200", "GET playlists/p/tracks 200",
    ]);
  });

  it("leaves a warm playlist stale when a reorder overtakes the recheck", async () => {
    close();
    const before = shown();
    const options = playlistTracksOptions("user", "p");
    const arrive = hold("GET playlists/p/tracks");
    const pending = state.client.fetchQuery(options);
    await vi.advanceTimersByTimeAsync(1);
    server.playlist = without(server.playlist, 1);
    invalidateLibrary(state.client);
    const finish = hold("GET playlists/p/tracks");
    arrive();
    await vi.advanceTimersByTimeAsync(1);
    await reorderPlaylist(state.client, "user", "p", ["c", "a"]);
    finish();

    await expect(pending).rejects.toThrow("changed during recheck");
    expect(shown()).toBe(before);
    expect(state.client.getQueryState(key)?.isInvalidated).toBe(true);
    expect(server.log).toEqual(["GET playlists/p/tracks 304", "GET playlists/p/tracks 200", "PUT playlists/p/order 204"]);
    const fresh = await state.client.fetchQuery({ ...options, staleTime: 120_000 });
    expect(fresh.tracks).toEqual(server.playlist.tracks);
  });

  it("keeps the playlist validator across Siri playback, changes and the next screen read", async () => {
    const catalog = cachedSiriCatalog(state.client, "user", () => false);
    const play = () => loadSiriMediaQueue(
      { type: "playlist", identifier: "p", lumenId: "p", title: "Playlist" }, undefined, catalog,
    );
    const cached = shown();
    expect((await play()).map((track) => track.id)).toEqual(["a", "b", "c"]);
    expect(shown()).toBe(cached);
    await state.client.refetchQueries({ queryKey: key });
    server.playlist = without(server.playlist, 1);
    expect((await play()).map((track) => track.id)).toEqual(["a", "c"]);
    expect(shown().etag).toBe(listTag(server.playlist));
    await state.client.refetchQueries({ queryKey: key });
    expect(server.log).toEqual([
      "GET playlists/p/tracks 304", "GET playlists/p/tracks 304",
      "GET playlists/p/tracks 200", "GET playlists/p/tracks 304",
    ]);
  });

  it("reads nothing after a removal the server confirms", async () => {
    await remove(1);
    expect(server.log).toEqual(["DELETE playlists/p/tracks/1 200"]);
    expect(shown().tracks).toEqual(server.playlist.tracks);
    expect(shown().tracks.map((row) => row.position)).toEqual([0, 1]);
    await remove(0);
    expect(shown().tracks).toEqual(server.playlist.tracks);
    await state.client.refetchQueries({ queryKey: key });
    expect(server.log.slice(1)).toEqual(["DELETE playlists/p/tracks/0 200", "GET playlists/p/tracks 304"]);
  });

  it("has the server's list by the time a removal resolves when someone else edited it", async () => {
    server.playlist = without(server.playlist, 2);
    await remove(1);
    expect(server.log).toEqual(["DELETE playlists/p/tracks/1 204", "GET playlists/p/tracks 200"]);
    expect(server.playlist.tracks.map((row) => row.track_id)).toEqual(["a"]);
    expect(shown().tracks).toEqual(server.playlist.tracks);
  });

  it("keeps a newer list that arrived before the removal's answer", async () => {
    const arrive = hold("DELETE playlists/p/tracks/1");
    const removal = remove(1);
    await vi.advanceTimersByTimeAsync(10);
    server.playlist = without(server.playlist, 0);
    await state.client.refetchQueries({ queryKey: key });
    arrive();
    await removal;
    expect(shown().tracks).toEqual(server.playlist.tracks);
  });

  it("drops an older list still on its way", async () => {
    const arrive = hold("GET playlists/p/tracks");
    // Changed, so that its answer is a whole list, with the entry in it.
    const etag = shown().etag;
    state.client.setQueryData(key, { ...shown(), etag: undefined });
    void state.client.refetchQueries({ queryKey: key });
    await vi.advanceTimersByTimeAsync(10);
    await remove(1, state.client.setQueryData<PlaylistSnapshot>(key, { ...shown(), etag })!);
    arrive();
    await vi.advanceTimersByTimeAsync(10);
    expect(shown().tracks).toEqual(server.playlist.tracks);
  });

  it("shows the server's list when a removal is accepted and its receipt stalls", async () => {
    server.loseReceipts = true;
    const removal = remove(0);
    await vi.advanceTimersByTimeAsync(30_000);
    await removal;
    // Trying again from here removes the row that is shown, not its neighbor.
    expect(shown().tracks.map((row) => row.track_id)).toEqual(["b", "c"]);
    expect(shown().tracks).toEqual(server.playlist.tracks);
  });

  /** The first entry is gone, and by the time that's confirmed someone else removed the next. */
  const removeBehind = async () => {
    const arrive = hold("DELETE playlists/p/tracks/0");
    const removal = remove(0);
    await vi.advanceTimersByTimeAsync(10);
    server.playlist = without(server.playlist, 0);
    arrive();
    await removal;
    expect(shown().tracks.map((row) => row.track_id)).toEqual(["b", "c"]);
    expect(server.playlist.tracks.map((row) => row.track_id)).toEqual(["c"]);
    server.log = [];
  };

  it("doesn't remove the entry that moved to where the shown one was", async () => {
    await removeBehind();
    await expect(remove(0)).rejects.toMatchObject({ status: 409 });
    expect(server.playlist.tracks.map((row) => row.track_id)).toEqual(["c"]);
    // What's there now is on screen before the failure is.
    expect(server.log).toEqual(["DELETE playlists/p/tracks/0 409", "GET playlists/p/tracks 200"]);
    expect(shown().tracks).toEqual(server.playlist.tracks);
    await remove(0);
    expect(server.playlist.tracks).toEqual([]);
  });

  it("shows the server's list after a removal or an order it refuses", async () => {
    await removeBehind();
    await expect(remove(1)).rejects.toMatchObject({ status: 409 });
    expect(shown().tracks).toEqual(server.playlist.tracks);
    server.playlist = { tracks: [] };
    await expect(reorderPlaylist(state.client, "user", "p", ["c"])).rejects.toMatchObject({ status: 400 });
    expect(shown().tracks).toEqual([]);
    expect(server.log.slice(2)).toEqual(["PUT playlists/p/order 400", "GET playlists/p/tracks 200"]);
  });

  it("removes the shown entry again after an answer was lost, and no other", async () => {
    server.loseAnswers = true;
    await expect(remove(0)).rejects.toThrow();
    server.loseAnswers = false;
    await expect(remove(0)).rejects.toMatchObject({ status: 409 });
    expect(shown().tracks.map((row) => row.track_id)).toEqual(["b", "c"]);
    expect(shown().tracks).toEqual(server.playlist.tracks);
  });

  it("keeps the list when a removal's answer is lost, and the next read has it right", async () => {
    const before = shown();
    server.loseAnswers = true;
    await expect(remove(0)).rejects.toThrow();
    expect(shown()).toBe(before);
    await state.client.invalidateQueries({ queryKey: key });
    expect(shown().tracks).toEqual(server.playlist.tracks);
  });

  it("works as before with a server without ETags", async () => {
    server.old = true;
    await remove(2);
    expect(server.log).toEqual(["DELETE playlists/p/tracks/2 204", "GET playlists/p/tracks 200"]);
    expect(shown().tracks).toEqual(server.playlist.tracks);
    await state.client.refetchQueries({ queryKey: key });
    expect(server.log.at(-1)).toBe("GET playlists/p/tracks 200");
  });
});
