import { QueryClient } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { listTag } from "../lib/list-tags";
import { invalidateLibrary } from "../lib/query-keys";
import { cachedSiriCatalog } from "../lib/siri-media";
import { playlistTracksOptions, removeFromPlaylist, type PlaylistSnapshot } from "../lib/playlist-tracks-query";

let ended = false;
vi.mock("@music-library/core", async (original) => ({
  ...await original<typeof import("@music-library/core")>(),
  watchSession: () => () => ended,
}));

const send = vi.fn<typeof fetch>();
const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
const options = playlistTracksOptions("user", "p");
const read = () => client.fetchQuery(options);
const cached = () => client.getQueryData(options.queryKey)!;
const header = "X-Lumen-Playlist-Base";
const base = "a".repeat(64);
const next = "b".repeat(64);
const tag = `"${"c".repeat(64)}"`;
const changed = `"${"d".repeat(64)}"`;
const data = {
  tracks: [0, 2, 3].map((position, i) => ({
    track_id: i === 1 ? "b" : "a", db_track_id: i === 1 ? "db-b" : "db-a",
    position, title: "Song", duration_ms: 10, added_at: "today", play_count: 1,
  })),
  tidal_queued: 2, tidal_quality_check: { total: 3, pending: 2, upgraded: 1, failed: 0 },
};
const update = { base, etag: changed, counts: [2, 1, 2] };
const headers = () => new Headers(send.mock.lastCall![1]?.headers);

beforeEach(async () => {
  ended = false;
  vi.stubGlobal("fetch", send);
  send.mockResolvedValueOnce(Response.json(data, { headers: { ETag: "W/" + tag, [header]: base } }));
  await read();
  send.mockClear();
});
afterEach(() => {
  client.clear();
  send.mockReset();
  vi.unstubAllGlobals();
});

it("reuses unchanged rows, carries the full validator through a 304 and removes by that validator", async () => {
  const before = cached();
  send.mockResolvedValueOnce(Response.json(update, { headers: { [header]: next } }));
  await read();
  expect(headers().get(header)).toBe(base);
  expect(headers().get("If-None-Match")).toBe("W/" + tag);
  expect(headers().get("X-Lumen-Playlist-User")).toBe("user");
  const after = cached();
  expect(after.tracks.map((row) => row.play_count)).toEqual(update.counts);
  expect(after.tracks[1]).toBe(before.tracks[1]);
  expect(after.tidal_quality_check).toBe(before.tidal_quality_check);
  expect(before.tracks[0].play_count).toBe(1);
  send.mockResolvedValueOnce(new Response(null, { status: 304, headers: { ETag: "W/" + changed } }));
  await read();
  expect(headers().get(header)).toBe(next);
  expect(headers().get("If-None-Match")).toBe(changed);
  expect(cached()).toBe(after);

  send.mockResolvedValueOnce(Response.json({ etag: '"left"' }));
  await removeFromPlaylist(client, "user", "p", after, 2);
  expect(new URL(String(send.mock.lastCall![0]), "https://test.invalid").searchParams.get("base")).toBe(changed);
  expect(cached().etag).toBe('"left"');
  expect(listTag(cached())).toBeUndefined();
  send.mockResolvedValueOnce(new Response(null, { status: 304 }));
  await read();
  expect(headers().has(header)).toBe(false);
  expect(headers().get("If-None-Match")).toBe('"left"');
});

it.each([
  { base: next }, { etag: tag }, { etag: "invalid" }, { counts: [1, 2] }, { counts: null },
  { counts: [0, -1, 1] }, { counts: [0, 1.5, 1] }, { counts: [0, "2", 1] }, { counts: [0, 2 ** 31, 1] },
])("makes one plain read on an unusable update %j", async (bad) => {
  send.mockResolvedValueOnce(Response.json({ ...update, ...bad })).mockResolvedValueOnce(Response.json(data));
  await read();
  expect(send).toHaveBeenCalledTimes(2);
  expect(send.mock.lastCall![0]).toBe("/api/playlists/p/tracks");
  expect(headers().has("If-None-Match")).toBe(false);
  expect(headers().has(header)).toBe(false);
  expect(cached()).toEqual(data);
  expect(listTag(cached())).toBeUndefined();
});

it("doesn't reuse a marker from a locally edited copy or another account", async () => {
  client.setQueryData<PlaylistSnapshot>(options.queryKey, { ...cached(), tidal_queued: 0, etag: undefined });
  for (const user of ["user", "other"]) {
    send.mockResolvedValueOnce(Response.json(data));
    await client.fetchQuery(playlistTracksOptions(user, "p"));
    expect(headers().has(header)).toBe(false);
    expect(headers().has("If-None-Match")).toBe(false);
  }
});

it("keeps the previous complete data on a failed fallback or a dropped body", async () => {
  const before = cached();
  send.mockResolvedValueOnce(new Response("{", { headers: { "Content-Type": "application/json" } }))
    .mockRejectedValueOnce(new TypeError("disconnected"));
  await expect(read()).rejects.toThrow("disconnected");
  send.mockResolvedValueOnce(new Response(new ReadableStream({ start(c) { c.error(new TypeError("lost")); } }), {
    headers: { "Content-Type": "application/json" },
  }));
  await expect(read()).rejects.toThrow("lost");
  expect(send).toHaveBeenCalledTimes(3);
  expect(cached()).toBe(before);
});

it("propagates a refusal without a fallback read", async () => {
  send.mockResolvedValueOnce(new Response(null, { status: 404 }));
  await expect(read()).rejects.toMatchObject({ status: 404 });
  expect(send).toHaveBeenCalledOnce();
});

it.each(["edit", "sign out"])("ignores a late response after %s, including its fallback", async (reason) => {
  let finish!: (response: Response) => void;
  send.mockImplementationOnce(() => new Promise((resolve) => { finish = resolve; }));
  const pending = read();
  if (reason === "edit") client.setQueryData(options.queryKey, { tracks: [] });
  else ended = true;
  const before = cached();
  finish(Response.json(reason === "edit" ? update : {}));
  await expect(pending).rejects.toThrow(reason === "edit" ? "superseded" : "session has ended");
  expect(send).toHaveBeenCalledOnce();
  expect(cached()).toBe(before);
});

it("retains a newer complete write during a slow full response", async () => {
  let finish!: (response: Response) => void;
  send.mockImplementationOnce(() => new Promise((resolve) => { finish = resolve; }));
  const pending = read();
  const newer = client.setQueryData(options.queryKey, { ...data, tracks: [], etag: '"newer"' });
  finish(Response.json(data, { headers: { ETag: changed, [header]: next } }));
  await expect(pending).rejects.toThrow("superseded");
  expect(cached()).toBe(newer);
  expect(listTag(cached())).toBeUndefined();
});

it.each(["unchanged", "counts", "full", "dropped", "edited", "replaced"])(
  "validates an interrupted count update before sharing it (%s)",
  async (response) => {
    const before = cached();
    const finalTag = `"${"f".repeat(64)}"`;
    const finalBase = "e".repeat(64);
    send.mockResolvedValueOnce(Response.json(update, { headers: { [header]: next } }));
    send.mockImplementationOnce(async () => {
      expect(cached()).toBe(before);
      expect(listTag(before)).toBe(base);
      expect(client.getQueryState(options.queryKey)?.isInvalidated).toBe(true);
      if (response === "dropped") throw new TypeError("fetch failed");
      if (response === "replaced") client.setQueryData(options.queryKey, { ...before });
      if (response === "unchanged" || response === "replaced") {
        return new Response(null, { status: 304, headers: { ETag: changed } });
      }
      if (response === "edited") invalidateLibrary(client);
      if (response === "counts" || response === "edited") {
        return Response.json({ base: next, etag: finalTag, counts: [3, 1, 3] }, { headers: { [header]: finalBase } });
      }
      return Response.json({ ...data, tracks: [] }, { headers: { ETag: finalTag, [header]: finalBase } });
    });
    const pending = read();
    await client.invalidateQueries({ queryKey: options.queryKey });
    if (response === "dropped" || response === "edited" || response === "replaced") {
      await expect(pending).rejects.toThrow();
      expect(cached()).toBe(before);
      expect(listTag(cached())).toBe(base);
      expect(client.getQueryState(options.queryKey)?.isInvalidated).toBe(true);
    } else {
      await pending;
      const expected = response === "unchanged" ? update.counts : response === "counts" ? [3, 1, 3] : [];
      expect(cached().tracks.map((row) => row.play_count)).toEqual(expected);
      expect(cached().etag).toBe(response === "unchanged" ? changed : finalTag);
      expect(listTag(cached())).toBe(response === "unchanged" ? next : finalBase);
      expect(client.getQueryState(options.queryKey)?.isInvalidated).toBe(false);
    }
    expect(send).toHaveBeenCalledTimes(2);
    expect(headers().get(header)).toBe(next);
    expect(headers().get("If-None-Match")).toBe(changed);
  },
);

it("retains a newer local write during the post-invalidation read", async () => {
  send.mockResolvedValueOnce(Response.json(update, { headers: { [header]: next } }));
  send.mockImplementationOnce(async () => {
    client.setQueryData(options.queryKey, { ...data, tracks: [], etag: '"newer"' });
    return Response.json(data, { headers: { ETag: changed, [header]: next } });
  });
  const pending = read();
  await client.invalidateQueries({ queryKey: options.queryKey });
  await expect(pending).rejects.toThrow("superseded");
  expect(send).toHaveBeenCalledTimes(2);
  expect(cached()).toMatchObject({ tracks: [], etag: '"newer"' });
  expect(listTag(cached())).toBeUndefined();
});

it("carries a Siri-only refresh's marker to the phone and ignores a vector for replaced rows", async () => {
  client.clear();
  const siri = cachedSiriCatalog(client, "user", () => false);
  send.mockResolvedValueOnce(Response.json(data, { headers: { ETag: tag, [header]: base } }));
  await siri.listPlaylistTracks("p");
  send.mockResolvedValueOnce(Response.json(update, { headers: { [header]: next } }));
  await siri.listPlaylistTracks("p");
  expect(headers().get(header)).toBe(base);
  expect(cached().tracks.map((row) => row.play_count)).toEqual(update.counts);
  send.mockResolvedValueOnce(new Response(null, { status: 304 }));
  await read();
  expect(headers().get(header)).toBe(next);
  expect(headers().get("If-None-Match")).toBe(changed);

  let finish!: (response: Response) => void;
  send.mockImplementationOnce(() => new Promise((resolve) => { finish = resolve; }));
  const pending = siri.listPlaylistTracks("p");
  const newer = client.setQueryData(options.queryKey, {
    ...data, tracks: [...data.tracks].reverse(), etag: '"reordered"',
  });
  finish(Response.json({ base: next, counts: [9, 8, 7], etag: tag }, { headers: { [header]: base } }));
  await expect(pending).resolves.toBe(newer);
  expect(cached()).toBe(newer);
  expect(listTag(cached())).toBeUndefined();
  expect(send).toHaveBeenCalledTimes(4);
});
