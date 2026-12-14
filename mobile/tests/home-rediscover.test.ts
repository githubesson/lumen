import { api, type Album } from "@music-library/core";
import { QueryClient } from "@tanstack/react-query";
import { afterEach, expect, it, vi } from "vitest";
import { rediscoverAlbums } from "../lib/home-rediscover";
import { qk } from "../lib/query-keys";

afterEach(() => vi.restoreAllMocks());

it("uses the first ten rows as the shelf for small libraries", async () => {
  const page = { items: [{ id: "album" } as Album], total: 1 };
  const load = vi.spyOn(api, "listAlbumsPage").mockResolvedValue(page);
  const signal = new AbortController().signal;
  await expect(rediscoverAlbums(new QueryClient(), "a", signal)).resolves.toEqual(page);
  expect(load).toHaveBeenCalledExactlyOnceWith({ q: "", limit: 10, offset: 0, signal });
});

it("uses the browse total to request the daily offset once, correcting a stale count", async () => {
  const client = new QueryClient();
  client.setQueryData(qk.albumsList(""), { pages: [{ items: [], total: 100 }] });
  const load = vi.spyOn(api, "listAlbumsPage").mockResolvedValue({ items: [], total: 100 });
  const signal = new AbortController().signal;
  await rediscoverAlbums(client, "a", signal);
  expect(load).toHaveBeenCalledExactlyOnceWith({ q: "", limit: 10, offset: 6, signal });
  load.mockClear().mockResolvedValue({ items: [], total: 0 });
  await rediscoverAlbums(client, "a", signal);
  expect(load.mock.calls.map(([params]) => params?.offset)).toEqual([6, 0]);
});
