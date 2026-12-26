import { afterEach, expect, it, vi } from "vitest";
import { api, SEARCH_DEBOUNCE_MS, searchEntityID, searchTyped, setOfflineCheck, TIDAL_SEARCH_DEBOUNCE_MS, type SearchPage, type SearchResponse } from "../src/api";

afterEach(() => {
  vi.unstubAllGlobals();
  vi.useRealTimers();
  setOfflineCheck(null);
});

it("preserves artist partial failure warnings and rejects a total upstream failure", async () => {
  const partial = {
    albums: [{ id: "tidal:42" }],
    tracks: [],
    warnings: ["Couldn't load singles and EPs."],
  };
  const fetch = vi
    .fn()
    .mockResolvedValueOnce(Response.json(partial))
    .mockResolvedValueOnce(Response.json(partial))
    .mockResolvedValueOnce(
      new Response("tidal artist unavailable", { status: 502 }),
    );
  vi.stubGlobal("fetch", fetch);
  const controller = new AbortController();
  const cancelled = api.getTidalArtist("123", { signal: controller.signal });
  controller.abort();
  expect(fetch.mock.calls[0][1].signal.aborted).toBe(true);
  await expect(cancelled).rejects.toMatchObject({ name: "AbortError" });
  expect(await api.getTidalArtist("123")).toEqual(partial);
  expect(new URL(fetch.mock.calls[0][0], "https://example.test").pathname).toBe(
    "/api/tidal/artists/123",
  );
  await expect(api.getTidalArtist("123")).rejects.toMatchObject({
    status: 502,
  });
});

it("uses local IDs for local routes and strips remote prefixes for legacy payloads", () => {
  expect(
    searchEntityID({
      id: "local-id",
      source: "local",
      source_id: "upstream-id",
    }),
  ).toBe("local-id");
  expect(searchEntityID({ id: "tidal:42", source: "tidal" })).toBe("42");
  expect(
    searchEntityID({ id: "tidal:42", source: "tidal", source_id: "43" }),
  ).toBe("43");
});

it("keeps mixed cursors out of song-only continuation requests", async () => {
  const fetch = vi
    .fn()
    .mockResolvedValue(Response.json({ tracks: [], next_offsets: {} }));
  vi.stubGlobal("fetch", fetch);
  await api.searchTracks({
    q: "hello",
    searchOffsets: { tidal: 25, local_album: 50, tidal_artist: 75 },
  });
  const url = new URL(fetch.mock.calls[0][0], "https://example.test");
  expect(url.searchParams.get("sources")).toBe("tidal");
  expect(url.searchParams.get("streams")).toBe("tidal");
  expect(url.searchParams.get("tidal_offset")).toBe("25");
  expect(url.searchParams.has("local_album_offset")).toBe(false);
});

it("preserves entity types and independent stream offsets across mixed pages", async () => {
  const fetch = vi
    .fn()
    .mockResolvedValueOnce(
      Response.json({
        tracks: [{ id: "tidal:1" }],
        albums: [{ id: "tidal:1", source: "tidal" }],
        artists: [{ id: "local-artist", source: "local" }],
        next_offsets: { tidal: 25, tidal_album: 50 },
        warnings: ["Artists unavailable"],
      }),
    )
    .mockResolvedValueOnce(
      Response.json({
        tracks: [],
        albums: [{ id: "tidal:2", source: "tidal" }],
        artists: [],
        next_offsets: {},
      }),
    );
  vi.stubGlobal("fetch", fetch);
  const first = await api.searchPage({ q: "hello", type: "all" });
  expect(first.items.map((result) => result.type)).toEqual([
    "artist",
    "album",
    "track",
  ]);
  expect(first.warnings).toEqual(["Artists unavailable"]);
  const second = await api.searchPage({
    q: "hello",
    type: "all",
    offset: first.items.length,
    searchOffsets: first.nextOffsets,
  });
  const url = new URL(fetch.mock.calls[1][0], "https://example.test");
  expect(url.searchParams.get("type")).toBe("all");
  expect(url.searchParams.get("streams")).toBe("tidal,tidal_album");
  expect(url.searchParams.get("tidal_offset")).toBe("25");
  expect(url.searchParams.get("tidal_album_offset")).toBe("50");
  expect(url.searchParams.has("local_offset")).toBe(false);
  expect(second.nextOffsets).toEqual({});
  expect(second.total).toBe(4);
});

it("sends explicit empty continuation without restarting exhausted sources", async () => {
  const fetch = vi
    .fn()
    .mockResolvedValue(
      Response.json({ tracks: [], albums: [], artists: [], next_offsets: {} }),
    );
  vi.stubGlobal("fetch", fetch);
  await api.searchPage({ q: "hello", type: "album", searchOffsets: {} });
  const url = new URL(fetch.mock.calls[0][0], "https://example.test");
  expect(url.searchParams.has("streams")).toBe(true);
  expect(url.searchParams.get("streams")).toBe("");
});

it("keeps legacy song-only consumers on track search and forwards cancellation", async () => {
  const fetch = vi
    .fn()
    .mockResolvedValue(
      Response.json({ tracks: [], albums: [], artists: [], next_offsets: {} }),
    );
  vi.stubGlobal("fetch", fetch);
  const controller = new AbortController();
  const pending = api.searchTracks({ q: "hello", signal: controller.signal });
  expect(
    new URL(fetch.mock.calls[0][0], "https://example.test").searchParams.get(
      "type",
    ),
  ).toBe("track");
  controller.abort();
  expect(fetch.mock.calls[0][1].signal.aborted).toBe(true);
  await expect(pending).rejects.toMatchObject({ name: "AbortError" });
});

/** A server whose library and TIDAL answers each wait to be sent. */
function fakeServer(local: Partial<SearchResponse> = {}, tidal: Partial<SearchResponse> = {}) {
  const urls: URL[] = [];
  const signals: (AbortSignal | null | undefined)[] = [];
  const waiting = new Map<string, { resolve: (response: Response) => void; reject: (error: Error) => void }>();
  const fetch = vi.fn((input: string, init: RequestInit) => {
    const url = new URL(input, "https://example.test");
    urls.push(url);
    signals.push(init.signal);
    return new Promise<Response>((resolve, reject) => {
      waiting.set(url.searchParams.get("sources") ?? "both", { resolve, reject });
      init.signal?.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")));
    });
  });
  vi.stubGlobal("fetch", fetch);
  return {
    urls,
    sources: () => urls.map((url) => url.searchParams.get("sources")),
    aborted: (request: number) => signals[request]?.aborted,
    answer: async (source: "local" | "tidal", body = source === "local" ? local : tidal) => {
      await vi.waitFor(() => expect(waiting.has(source)).toBe(true));
      waiting.get(source)!.resolve(Response.json(body));
    },
    fail: async (source: "local" | "tidal", response?: Response) => {
      await vi.waitFor(() => expect(waiting.has(source)).toBe(true));
      if (response) waiting.get(source)!.resolve(response);
      else waiting.get(source)!.reject(new TypeError("Network request failed"));
    },
  };
}

const row = (id: string) => ({ id, source: id.startsWith("tidal:") ? "tidal" : "local" }) as never;
const LOCAL: Partial<SearchResponse> = {
  tracks: [row("t1"), row("t2")], albums: [row("al1")], artists: [row("ar1")],
  sources: ["local"], next_offsets: { local: 2 }, tidal: true,
};
const TIDAL: Partial<SearchResponse> = {
  tracks: [row("tidal:1")], albums: [row("tidal:2")], artists: [row("tidal:3")],
  sources: ["tidal"], next_offsets: { tidal: 1, tidal_album: 1 }, tidal: true,
};
const ids = (page: SearchPage) => page.items.map((result) => `${result.type} ${result.item.id}`);

it("shows library results while TIDAL is out, then the list one combined search returns", async () => {
  const server = fakeServer(LOCAL, TIDAL);
  const onLocal = vi.fn();
  const search = api.searchPage({ q: "hello", type: "all", limit: 25, onLocal });
  await server.answer("local");
  await vi.waitFor(() => expect(onLocal).toHaveBeenCalledOnce());
  const first = onLocal.mock.calls[0][0] as SearchPage;
  expect(ids(first)).toEqual(["artist ar1", "album al1", "track t1", "track t2"]);
  // Nothing may page on from half a first page.
  expect(first).toMatchObject({ partial: true, nextOffsets: {} });
  await server.answer("tidal");
  const both = await search;

  // What the server puts in one response: per type, the library's, then TIDAL's.
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({
    tracks: [...LOCAL.tracks!, ...TIDAL.tracks!], albums: [...LOCAL.albums!, ...TIDAL.albums!],
    artists: [...LOCAL.artists!, ...TIDAL.artists!], next_offsets: { ...LOCAL.next_offsets, ...TIDAL.next_offsets },
  })));
  const combined = await api.searchPage({ q: "hello", type: "all", limit: 25 });
  expect(ids(both)).toEqual(ids(combined));
  expect(both.nextOffsets).toEqual(combined.nextOffsets);
  expect(both.total).toBe(combined.total);
  expect(both.partial).toBeUndefined();
  expect(both.warnings).toEqual([]);
  expect(server.sources()).toEqual(["local", "tidal"]);
  expect(server.urls.map((url) => [url.searchParams.get("type"), url.searchParams.get("limit")])).toEqual([["all", "25"], ["all", "25"]]);
});

it("asks a server without TIDAL once, and answers as soon as it does", async () => {
  vi.useFakeTimers();
  const server = fakeServer({ tracks: [], albums: [], artists: [], tidal: false });
  for (let i = 1; i <= 2; i++) {
    const onLocal = vi.fn();
    // Would never settle if it waited the typing pause out: nothing runs the timers.
    searchTyped();
    const search = api.searchLocalFirst({ q: "hello" }, onLocal);
    await server.answer("local");
    expect((await search).tracks).toEqual([]);
    await vi.advanceTimersByTimeAsync(60_000);
    expect(onLocal).not.toHaveBeenCalled();
    expect(server.sources()).toEqual(Array(i).fill("local"));
  }
});

it("keeps quiet about TIDAL on an older server that has none", async () => {
  const { tidal: _, ...older } = LOCAL;
  const server = fakeServer(older, { tracks: [], albums: [], artists: [], warnings: ["TIDAL is not configured."] });
  const search = api.searchPage({ q: "hello", onLocal: vi.fn() });
  await server.answer("local");
  await server.answer("tidal");
  expect(await search).toMatchObject({ warnings: [], items: { length: 4 } });
});

it("doesn't report an empty library while TIDAL is out", async () => {
  const server = fakeServer({ ...LOCAL, tracks: [], albums: [], artists: [], next_offsets: {} }, TIDAL);
  const onLocal = vi.fn();
  const search = api.searchPage({ q: "hello", onLocal });
  await server.answer("local");
  await server.answer("tidal");
  expect(ids(await search)).toEqual(["artist tidal:3", "album tidal:2", "track tidal:1"]);
  expect(onLocal).not.toHaveBeenCalled();
});

it("keeps library results when TIDAL fails, and fails when the library does", async () => {
  const refused = fakeServer(LOCAL, { tracks: [], albums: [], artists: [], warnings: ["TIDAL track search is unavailable. Try again later."] });
  let search = api.searchPage({ q: "hello", onLocal: vi.fn() });
  await refused.answer("local");
  await refused.answer("tidal");
  expect(await search).toMatchObject({ items: { length: 4 }, nextOffsets: { local: 2 }, warnings: ["TIDAL track search is unavailable. Try again later."] });

  const dropped = fakeServer(LOCAL);
  search = api.searchPage({ q: "hello", onLocal: vi.fn() });
  await dropped.fail("tidal");
  await dropped.answer("local");
  // Still marked as lacking TIDAL's, so whoever keeps it knows to ask again.
  expect(await search).toMatchObject({ items: { length: 4 }, warnings: ["TIDAL search is unavailable. Try again later."], partial: true });

  const broken = fakeServer(LOCAL, TIDAL);
  search = api.searchPage({ q: "hello", onLocal: vi.fn() });
  await broken.answer("tidal");
  await broken.fail("local", new Response("server error", { status: 500 }));
  await expect(search).rejects.toMatchObject({ status: 500 });
});

it("stops asking TIDAL once the library has failed", async () => {
  vi.useFakeTimers();
  const server = fakeServer(LOCAL, TIDAL);
  const before = api.searchLocalFirst({ q: "gold" }, vi.fn());
  await server.answer("local");
  await server.answer("tidal");
  await before;
  // Not asked yet: it never is.
  searchTyped();
  let search = api.searchLocalFirst({ q: "river" }, vi.fn());
  await server.fail("local", new Response("server error", { status: 500 }));
  await expect(search).rejects.toMatchObject({ status: 500 });
  await vi.advanceTimersByTimeAsync(5000);
  expect(server.sources()).toEqual(["local", "tidal", "local"]);
  // Already asked: the request is dropped.
  search = api.searchLocalFirst({ q: "river" }, vi.fn());
  await vi.waitFor(() => expect(server.sources()).toEqual(["local", "tidal", "local", "local", "tidal"]));
  await server.fail("local", new Response("server error", { status: 500 }));
  await expect(search).rejects.toMatchObject({ status: 500 });
  expect(server.aborted(4)).toBe(true);
});

it("asks for just the sources a search names", async () => {
  const server = fakeServer(LOCAL, TIDAL);
  const onLocal = vi.fn();
  const search = api.searchPage({ q: "hello", sources: ["local"], onLocal });
  await server.answer("local");
  expect(ids(await search)).toEqual(["artist ar1", "album al1", "track t1", "track t2"]);
  expect(server.sources()).toEqual(["local"]);
  expect(onLocal).not.toHaveBeenCalled();
});

it("asks TIDAL once typing has paused, however the search box is debounced", async () => {
  vi.useFakeTimers();
  const server = fakeServer(LOCAL, TIDAL);
  const found = api.searchLocalFirst({ q: "river" }, vi.fn());
  await server.answer("local");
  await server.answer("tidal");
  await found;
  server.urls.length = 0;
  // Slow enough for a search per letter, not for TIDAL to be asked for each.
  let controller = new AbortController();
  const searches: Promise<SearchResponse | void>[] = [];
  const search = (q: string) => {
    controller.abort();
    controller = new AbortController();
    const result = api.searchLocalFirst({ q, signal: controller.signal }, vi.fn());
    searches.push(result.catch(() => {}));
  };
  for (const q of ["go", "gol", "gold"]) {
    searchTyped();
    await vi.advanceTimersByTimeAsync(SEARCH_DEBOUNCE_MS);
    search(q);
    await vi.advanceTimersByTimeAsync(TIDAL_SEARCH_DEBOUNCE_MS - SEARCH_DEBOUNCE_MS - 1);
  }
  // A letter typed and taken back starts no new search; this one still finishes.
  searchTyped();
  await vi.advanceTimersByTimeAsync(TIDAL_SEARCH_DEBOUNCE_MS - 1);
  expect(server.sources()).toEqual(["local", "local", "local"]);
  await vi.advanceTimersByTimeAsync(1);
  expect(server.urls.filter((url) => url.searchParams.get("sources") === "tidal").map((url) => url.searchParams.get("q"))).toEqual(["gold"]);
  await server.answer("local");
  await server.answer("tidal");
  expect((await searches[2])!.tracks).toHaveLength(3);
});

it("never asks TIDAL for a search dropped while typing goes on, or while offline", async () => {
  vi.useFakeTimers();
  const server = fakeServer(LOCAL, TIDAL);
  for (const q of ["go", "gol", "gold"]) {
    const controller = new AbortController();
    searchTyped();
    const search = api.searchLocalFirst({ q, signal: controller.signal }, vi.fn());
    await server.answer("local");
    await vi.advanceTimersByTimeAsync(SEARCH_DEBOUNCE_MS);
    controller.abort();
    await expect(search).rejects.toMatchObject({ name: "AbortError" });
  }
  await vi.advanceTimersByTimeAsync(5000);
  expect(server.sources()).toEqual(["local", "local", "local"]);

  setOfflineCheck(() => true);
  const offline = api.searchLocalFirst({ q: "gold" }, vi.fn());
  await expect(offline).rejects.toMatchObject({ message: "Offline mode is on." });
  await vi.advanceTimersByTimeAsync(1000);
  expect(server.urls).toHaveLength(3);
});

it("loads later pages from both sources in one request", async () => {
  const fetch = vi.fn().mockResolvedValue(Response.json({ tracks: [], albums: [], artists: [], next_offsets: {} }));
  vi.stubGlobal("fetch", fetch);
  const onLocal = vi.fn();
  await api.searchPage({ q: "hello", offset: 50, searchOffsets: { local: 25, tidal: 25 }, onLocal });
  expect(fetch).toHaveBeenCalledOnce();
  expect(new URL(fetch.mock.calls[0][0], "https://example.test").searchParams.get("streams")).toBe("local,tidal");
  expect(onLocal).not.toHaveBeenCalled();
});
