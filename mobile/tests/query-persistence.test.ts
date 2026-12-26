import { ApiError } from "@music-library/core";
import { QueryClient, dehydrate } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { listTag, tagList } from "../lib/list-tags";
import { createQueryPersistence } from "../lib/query-persister";
import { invalidateLibrary, qk } from "../lib/query-keys";
import { makePollInterval } from "../lib/use-screen-poll";

const disk = vi.hoisted(() => {
  class Path {
    uri: string;
    constructor(parent: Path, name: string) { this.uri = parent.uri + "/" + name; }
  }
  return {
    Path,
    files: new Map<string, string>(),
    read: vi.fn(async (uri: string): Promise<string | undefined> => disk.files.get(uri)),
    write: vi.fn(async (uri: string, value: string) => { disk.files.set(uri, value); }),
  };
});
vi.mock("expo-router", () => ({}));
vi.mock("../lib/offline-mode", () => ({}));
vi.mock("expo-file-system", () => ({
  Directory: disk.Path, File: disk.Path, Paths: { document: { uri: "doc" } },
}));
vi.mock("expo-file-system/legacy", () => ({
  getInfoAsync: async () => ({ exists: true }),
  readAsStringAsync: disk.read,
  writeAsStringAsync: disk.write,
  readDirectoryAsync: async () => Array.from(disk.files.keys(), (key) => key.split("/").at(-1)),
  deleteAsync: async (uri: string) => {
    for (const key of disk.files.keys()) {
      if (key === uri || key.startsWith(uri + "/")) disk.files.delete(key);
    }
  },
  moveAsync: async ({ from, to }: { from: string; to: string }) => {
    disk.files.set(to, disk.files.get(from)!);
    disk.files.delete(from);
  },
}));

const manifest = "doc/query-cache/react-query.json";
const favorites = qk.favorites("u");
const recent = qk.recent("u");
async function launch() {
  const client = new QueryClient({ defaultOptions: { queries: { gcTime: Infinity, retry: false } } });
  const cache = createQueryPersistence(client, "test", 60_000);
  await cache.start();
  return { client, cache };
}

beforeEach(() => {
  vi.useFakeTimers();
  disk.files.clear();
  disk.read.mockClear();
  disk.write.mockClear();
});
afterEach(() => vi.useRealTimers());

describe("offline query persistence", () => {
  it("restores a More by preview without creating an artist track list", async () => {
    const { client, cache } = await launch();
    const preview = qk.artistReleasePreview("u", "artist");
    const releases = [{ id: "album", title: "Record", track_count: 7 }];
    client.setQueryData(preview, releases);
    await cache.flush();
    const next = await launch();
    expect(next.client.getQueryData(preview)).toEqual(releases);
    expect(next.client.getQueryData(qk.artistTracks("u", "artist"))).toBeUndefined();
    expect(next.client.getQueryData(qk.artistReleasePreview("other", "artist"))).toBeUndefined();
  });

  it("coalesces a bulk invalidation once and ignores all transient searches", async () => {
    const { client, cache } = await launch();
    for (let i = 0; i < 200; i++) client.setQueryData(qk.playlist("u", String(i)), { id: i });
    await cache.flush();
    disk.write.mockClear();
    for (let i = 0; i < 501; i++) client.setQueryData(qk.tracksList(String(i)), [i]);
    await vi.advanceTimersByTimeAsync(5000);
    expect(disk.write).not.toHaveBeenCalled();
    invalidateLibrary(client);
    expect(disk.write).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1000);
    expect(disk.write).toHaveBeenCalledOnce();
    expect(JSON.parse(disk.files.get(manifest)!).clientState.queries).toHaveLength(200);
    await cache.clear();
    await vi.advanceTimersByTimeAsync(5000);
    expect(disk.files.size).toBe(0);
    expect(disk.write).toHaveBeenCalledOnce();
  });

  it("reuses unchanged collections across saves and launches, and removes only obsolete files", async () => {
    const { client, cache } = await launch();
    const tracks = [{ title: "a".repeat(90_000) }];
    client.setQueryData(favorites, tracks);
    client.setQueryData(recent, ["a"]);
    await cache.flush();
    expect(disk.files.size).toBe(2);
    expect(disk.files.get(manifest)!.length).toBeLessThan(4000);
    const next = await launch();
    expect(next.client.getQueryData(favorites)).toEqual(tracks);
    disk.write.mockClear();
    next.client.setQueryData(recent, ["b"]);
    await next.cache.flush();
    expect(disk.write).toHaveBeenCalledOnce();
    next.client.removeQueries({ queryKey: favorites });
    await next.cache.flush();
    expect([...disk.files.keys()]).toEqual([manifest]);
  });

  it("skips an unchanged oversized page in UTF-8 and rechecks replacement data", async () => {
    const { client, cache } = await launch();
    const key = qk.tracksList("");
    const title = { toJSON: vi.fn(() => "水".repeat(800_000)) };
    const pageParams = [0, 1, 2, 3, 4, 5];
    client.setQueryData(key, { pages: [title, 1, 2, 3, 4, 5], pageParams });
    await cache.flush();
    client.setQueryData(recent, ["new"]);
    await cache.flush();
    expect(title.toJSON).toHaveBeenCalledOnce();
    expect((await launch()).client.getQueryData(key)).toBeUndefined();

    client.setQueryData(key, { pages: [0, 1, 2, 3, 4, title], pageParams });
    await cache.flush();
    expect((await launch()).client.getQueryData(key)).toEqual({
      pages: [0, 1, 2, 3, 4], pageParams: [0, 1, 2, 3, 4],
    });
    expect(title.toJSON).toHaveBeenCalledOnce();
  });

  it("retries an unchanged collection when it fits the remaining budget exactly", async () => {
    const { client, cache } = await launch();
    const mib = 1024 * 1024;
    // Two 12 MiB chunks leave 8 MiB, minus whatever Recent occupies.
    // Each one-string JSON array adds four bytes of punctuation.
    const filler = "x".repeat(12 * mib - 4);
    for (const id of ["a", "b"]) client.setQueryData(qk.playlistTracks("u", id), [filler]);
    const title = { toJSON: vi.fn(() => "y".repeat(8 * mib - 4)) };
    client.setQueryData(favorites, [title], { updatedAt: 1 });
    client.setQueryData(recent, ["a"]);
    await cache.flush();
    client.setQueryData(recent, ["b"]);
    await cache.flush();
    expect(title.toJSON).toHaveBeenCalledOnce();
    expect(Object.keys(JSON.parse(disk.files.get(manifest)!).chunks)).toHaveLength(2);

    client.removeQueries({ queryKey: recent });
    await cache.flush();
    expect(title.toJSON).toHaveBeenCalledTimes(2);
    const { chunks } = JSON.parse(disk.files.get(manifest)!);
    expect(chunks[JSON.stringify(favorites)].bytes).toBe(8 * mib);
  });

  it("keeps the previous chunk until the manifest excluding its replacement is durable", async () => {
    const { client, cache } = await launch();
    const initial = ["x".repeat(90_000)];
    tagList(client.setQueryData(recent, initial), "old");
    await cache.flush();

    const title = { toJSON: vi.fn(() => "y".repeat(2 * 1024 * 1024)) };
    tagList(client.setQueryData(recent, [title]), "oversized");
    disk.write.mockRejectedValueOnce(new Error("interrupted manifest write"));
    await cache.flush();
    const previous = (await launch()).client.getQueryData(recent);
    expect(previous).toEqual(initial);
    expect(listTag(previous)).toBe("old");

    client.setQueryData(favorites, ["song"]);
    await cache.flush();
    expect(title.toJSON).toHaveBeenCalledOnce();
    expect([...disk.files.keys()]).toEqual([manifest]);
    expect(JSON.parse(disk.files.get(manifest)!).tags).toEqual({});
    expect((await launch()).client.getQueryData(recent)).toBeUndefined();
  });

  it("keeps each list's ETag with exactly the copy it came with", async () => {
    const { client, cache } = await launch();
    const long = [{ title: "a".repeat(90_000) }];
    const tags = (from: QueryClient) => [favorites, recent].map((key) => listTag(from.getQueryData(key)));
    tagList(client.setQueryData(favorites, long), "long");
    tagList(client.setQueryData(recent, ["a"]), "short");
    await cache.flush();
    const next = await launch();
    expect(tags(next.client)).toEqual(["long", "short"]);
    // A local edit is a copy the server never sent.
    next.client.setQueryData(favorites, [{ title: "edited" }, ...long]);
    await next.cache.flush();
    const edited = await launch();
    expect(tags(edited.client)).toEqual([undefined, "short"]);
    // The app is killed before it saves what it just downloaded.
    tagList(edited.client.setQueryData(recent, ["b"]), "newer");
    const restarted = await launch();
    expect(restarted.client.getQueryData(recent)).toEqual(["a"]);
    expect(tags(restarted.client)).toEqual([undefined, "short"]);
    // The copy is lost, and its ETag with it.
    restarted.client.removeQueries({ queryKey: recent });
    await restarted.cache.flush();
    expect(JSON.parse(disk.files.get(manifest)!).tags).toEqual({});
  });

  it("keeps a good refresh fallback on network loss and drops refused data", async () => {
    const { client, cache } = await launch();
    client.setQueryData(favorites, ["song"]);
    await client.prefetchQuery({ queryKey: favorites, queryFn: () => Promise.reject(new Error("network")) });
    await cache.flush();
    const next = await launch();
    expect(next.client.getQueryState(favorites)).toMatchObject({
      data: ["song"], status: "success", isInvalidated: true, error: null,
    });
    await next.client.prefetchQuery({ queryKey: favorites, queryFn: () => Promise.reject(new ApiError(403, "denied")) });
    await next.cache.flush();
    expect((await launch()).client.getQueryData(favorites)).toBeUndefined();
  });

  it("reads legacy and interrupted snapshots, bounds pages and bytes, and expires stale data", async () => {
    const seed = new QueryClient();
    seed.setQueryData(favorites, ["legacy"]);
    disk.files.set(manifest + ".tmp", JSON.stringify({
      buster: "test", timestamp: Date.now(), clientState: dehydrate(seed),
    }));
    const { client, cache } = await launch();
    expect(client.getQueryData(favorites)).toEqual(["legacy"]);
    const pages = [0, 1, 2, 3, 4, 5, 6];
    client.setQueryData(qk.tracksList(""), { pages, pageParams: pages });
    client.setQueryData(recent, ["水".repeat(800_000)]);
    await cache.flush();
    const next = await launch();
    expect(next.client.getQueryData(qk.tracksList(""))).toEqual({ pages: pages.slice(0, 5), pageParams: pages.slice(0, 5) });
    expect(next.client.getQueryData(recent)).toBeUndefined();
    await vi.advanceTimersByTimeAsync(60_001);
    expect((await launch()).client.getQueryData(favorites)).toBeUndefined();
    expect(disk.files.size).toBe(0);
  });

  it("purges an in-flight save before accepting writes for another account", async () => {
    const { client, cache } = await launch();
    let release!: () => void;
    const blocked = new Promise<void>((resolve) => { release = resolve; });
    disk.write.mockImplementationOnce(async (uri, value) => {
      await blocked;
      disk.files.set(uri, value);
    });
    client.setQueryData(favorites, ["private"]);
    void cache.flush();
    await vi.advanceTimersByTimeAsync(1);
    expect(disk.write).toHaveBeenCalledOnce();
    void cache.clear();
    client.setQueryData(qk.recent("other"), ["new"]);
    release();
    await cache.flush();
    const next = await launch();
    expect(next.client.getQueryData(favorites)).toBeUndefined();
    expect(next.client.getQueryData(qk.recent("other"))).toEqual(["new"]);
  });

  it("never relabels a pending collection write with the next account", async () => {
    const { client, cache } = await launch();
    cache.selectAccount("a");
    let release!: () => void;
    const blocked = new Promise<void>((resolve) => { release = resolve; });
    disk.write.mockImplementationOnce(async (uri, value) => {
      await blocked;
      disk.files.set(uri, value);
    });
    client.setQueryData(qk.albumsList(""), ["a".repeat(90_000)]);
    void cache.flush();
    await vi.advanceTimersByTimeAsync(1);
    expect(disk.write).toHaveBeenCalledOnce();
    cache.selectAccount("b");
    release();
    await cache.flush();
    // A kill between the rename and purge must not expose A's library to B.
    for (const [uri, value] of disk.write.mock.calls) {
      if (uri === manifest + ".tmp") expect(JSON.parse(value).accountId).toBe("a");
    }
    expect(disk.files.size).toBe(0);
  });

  it("isolates unscoped browse data whichever of auth and restore finishes first", async () => {
    const { client, cache } = await launch();
    cache.selectAccount("a");
    client.setQueryData(qk.albumsList(""), ["private"]);
    await cache.flush();
    const saved = new Map(disk.files);
    const next = await launch();
    expect(next.cache.getAccount()).toBe("a");
    const onSwitch = vi.fn(() => next.client.getQueryData(qk.albumsList("")));
    const unsubscribe = next.cache.subscribeAccount(onSwitch);
    expect(next.cache.selectAccount("a")).toBe(false);
    expect(next.client.getQueryData(qk.albumsList(""))).toEqual(["private"]);
    expect(next.cache.selectAccount("b")).toBe(true);
    expect(next.cache.getAccount()).toBe("b");
    expect(onSwitch).toHaveBeenCalledOnce();
    expect(onSwitch).toHaveReturnedWith(undefined);
    unsubscribe();
    expect(next.client.getQueryData(qk.albumsList(""))).toBeUndefined();
    await next.cache.flush();
    expect(disk.files.size).toBe(0);
    for (const [uri, value] of saved) disk.files.set(uri, value);
    const guest = new QueryClient();
    const boot = createQueryPersistence(guest, "test", 60_000);
    const restoring = boot.start();
    boot.selectAccount(null);
    await restoring;
    expect(guest.getQueryData(qk.albumsList(""))).toBeUndefined();
    expect(disk.files.size).toBe(0);
  });

  it("keeps unrelated lists fresh on a cover edit", async () => {
    const { client } = await launch();
    const affected = [qk.albumsList(""), qk.albumTracks("u", "a")];
    const other = [favorites, recent, qk.albumTracks("u", "b"), qk.playlistTracks("u", "p")];
    for (const key of [...affected, ...other]) client.setQueryData(key, []);
    client.setQueryData(qk.track("u", "1"), { album_id: "a", has_cover: false });
    client.setQueryData(qk.track("u", "2"), { album_id: "b", has_cover: false });
    invalidateLibrary(client, { kind: "album-cover", id: "a" });
    expect(client.getQueryState(qk.track("u", "1"))?.isInvalidated).toBe(true);
    expect(client.getQueryState(qk.track("u", "2"))?.isInvalidated).toBe(false);
    for (const key of affected) expect(client.getQueryState(key)?.isInvalidated).toBe(true);
    for (const key of other) expect(client.getQueryState(key)?.isInvalidated).toBe(false);
  });

  it("holds an early Home edit through a background flush without sweeping unread tracks", async () => {
    const mix = qk.playlistTracks("u", "mix");
    const tracks = { tracks: [{ track_id: "song", title: "a".repeat(90_000) }] };
    const seed = await launch();
    seed.client.setQueryData(recent, [{ id: "one" }]);
    seed.client.setQueryData(favorites, [{ id: "song" }]);
    seed.client.setQueryData(mix, tracks);
    await seed.cache.flush();
    seed.cache.stop();
    disk.write.mockClear();

    let release!: () => void;
    const blocked = new Promise<void>((resolve) => { release = resolve; });
    disk.read.mockResolvedValueOnce(disk.files.get(manifest))
      .mockImplementationOnce(async (uri) => { await blocked; return disk.files.get(uri); });
    const client = new QueryClient();
    const cache = createQueryPersistence(client, "test", 60_000);
    const reading = cache.start();
    await vi.advanceTimersByTimeAsync(1);
    expect(cache.getRestorePhase()).toBe("playlists");
    expect(client.getQueryData(mix)).toBeUndefined();
    client.setQueryData(recent, [{ id: "two" }]);
    const flushed = cache.flush();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(disk.write).not.toHaveBeenCalled();
    release();
    await Promise.all([reading, flushed]);
    expect(disk.write).toHaveBeenCalledOnce();
    expect(client.getQueryData(mix)).toEqual(tracks);
    const next = await launch();
    expect(next.client.getQueryData(recent)).toEqual([{ id: "two" }]);
    expect(next.client.getQueryData(mix)).toEqual(tracks);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(disk.write).toHaveBeenCalledOnce();
  });

  it("rejects a mixed-owner manifest before publishing any account's lists", async () => {
    const seed = new QueryClient();
    seed.setQueryData(qk.albumsList(""), ["shared"]);
    seed.setQueryData(recent, ["mine"]);
    seed.setQueryData(qk.playlistTracks("other", "p"), { tracks: [] });
    disk.files.set(manifest, JSON.stringify({
      buster: "test", timestamp: Date.now(), accountId: "u", clientState: dehydrate(seed),
    }));
    const { client, cache } = await launch();
    expect(cache.getRestorePhase()).toBe("ready");
    expect(client.getQueryCache().getAll()).toEqual([]);
    expect(disk.files.size).toBe(0);
  });

  it.each(["refresh", "refusal"])("keeps a live %s ahead of late files and continues past a failed read", async (result) => {
    const seed = await launch();
    const keys = ["missing", "live", "last"].map((id) => qk.playlistTracks("u", id));
    const saved = { tracks: [{ track_id: "old", title: "a".repeat(90_000) }] };
    seed.client.setQueryData(recent, [{ id: "one" }]);
    seed.client.setQueryData(favorites, []);
    for (const key of keys) seed.client.setQueryData(key, saved);
    await seed.cache.flush();
    seed.cache.stop();
    const client = new QueryClient();
    const cache = createQueryPersistence(client, "test", 60_000);
    const latest = result === "refresh" ? { tracks: [{ track_id: "fresh" }] } : undefined;
    disk.read.mockResolvedValueOnce(disk.files.get(manifest)).mockImplementationOnce(async () => {
      await client.prefetchQuery({
        queryKey: keys[1],
        queryFn: async () => {
          if (!latest) throw new ApiError(403, "denied");
          return latest;
        },
      });
      throw new Error("missing chunk");
    });
    await cache.start();
    expect(cache.getRestorePhase()).toBe("ready");
    expect(keys.map((key) => client.getQueryData(key))).toEqual([undefined, latest, saved]);
    await cache.flush();
    const next = await launch();
    expect(keys.map((key) => next.client.getQueryData(key))).toEqual([undefined, latest, saved]);
  });
});

it("backs off repeated poll responses, not renders, and resets on progress", () => {
  const poll = makePollInterval();
  for (let i = 0; i < 10; i++) expect(poll(15000, "queued", 1)).toBe(15000);
  for (let i = 2; i < 4; i++) expect(poll(15000, "queued", i)).toBe(15000);
  expect(poll(15000, "queued", 4)).toBe(30000);
  expect(poll(15000, "saving", 5)).toBe(15000);
  expect(poll(false, "done", 6)).toBe(false);
});
