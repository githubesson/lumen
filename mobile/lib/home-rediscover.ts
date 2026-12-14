import { api, type Album, type Page } from "@music-library/core";
import type { InfiniteData, QueryClient } from "@tanstack/react-query";
import { qk } from "./query-keys";
import { QUERY_STALE_TIME } from "./query-policy";

const COUNT = 10;

function offsetFor(seed: string, total: number) {
  if (total <= COUNT) return 0;
  let hash = 0;
  for (let i = 0; i < seed.length; i++) hash = (hash * 31 + seed.charCodeAt(i)) | 0;
  return Math.abs(hash) % (total - COUNT + 1);
}

export async function rediscoverAlbums(client: QueryClient, seed: string, signal: AbortSignal) {
  const list = client.getQueryState<InfiniteData<Page<Album>>>(qk.albumsList(""));
  const known = list && !list.isInvalidated && Date.now() - list.dataUpdatedAt < QUERY_STALE_TIME.libraryList
    ? list.data?.pages[0]?.total
    : undefined;
  const load = (offset: number) => api.listAlbumsPage({ q: "", limit: COUNT, offset, signal });
  const offset = offsetFor(seed, known ?? 0);
  const first = await load(offset);
  // A small library, a zero offset, or a fresh total all take one trip.
  // If that total changed, correct the offset using the server's answer.
  const actual = offsetFor(seed, first.total);
  const page = offset === actual ? first : await load(actual);
  return { items: page.items, total: page.total };
}
