import { Directory, File, Paths } from "expo-file-system";
import * as FileSystem from "expo-file-system/legacy";
import {
  defaultShouldDehydrateQuery,
  dehydrate,
  hydrate,
  type Query,
  type QueryClient,
} from "@tanstack/react-query";
import { listTag, tagList } from "./list-tags";
import { isRefusal } from "./query-policy";
import type { PersistedClient } from "@tanstack/react-query-persist-client";

const CACHE_DIR = "query-cache";
const CACHE_FILE = "react-query.json";
const TEMP_CACHE_FILE = `${CACHE_FILE}.tmp`;
const WRITE_DEBOUNCE_MS = 1000;
const MAX_PERSISTED_QUERIES = 200;
const MAX_PERSISTED_INFINITE_PAGES = 5;

const PERSISTED_USER_QUERY_TYPES = new Set([
  "playlists",
  "playlist",
  "playlist-tracks",
  "favorites",
  "favorite-summary",
  "recent",
  "album",
  "album-tracks",
  // The car can connect on a cold launch with no network; its browse lists
  // have to come from disk in that case.
  "carplay-albums",
  "tidal-album",
  "artist",
  "artist-tracks",
  "artist-release-preview",
  "track",
]);

function cacheDirectory(): Directory {
  return new Directory(Paths.document, CACHE_DIR);
}

function cacheFile(): File {
  return new File(cacheDirectory(), CACHE_FILE);
}

function tempCacheFile(): File {
  return new File(cacheDirectory(), TEMP_CACHE_FILE);
}

/** Only retain useful offline data, including the last good result of a failed refresh. */
export function shouldPersistQuery(query: Query): boolean {
  if (!defaultShouldDehydrateQuery(query) &&
      !(query.state.status === "error" && query.state.data !== undefined && !isRefusal(query.state.error))) {
    return false;
  }

  const [root, scope, kind] = query.queryKey;
  if (root === "user") {
    // Which playlists hold one track only matters while the picker is open;
    // kept, there would be one copy of the list per track ever picked for.
    if (kind === "playlists" && query.queryKey.length > 3) return false;
    return (
      typeof scope === "string" &&
      typeof kind === "string" &&
      PERSISTED_USER_QUERY_TYPES.has(kind)
    );
  }

  // The unsearched browse lists are useful offline. Search terms are transient
  // and otherwise grow the persisted cache with every distinct query.
  if (root === "tracks" || root === "albums" || root === "artists") {
    return scope === "";
  }

  if (root === "replay") return true;
  // Lyrics are tiny and make downloaded tracks fully usable offline.
  if (root === "lyrics") return true;
  return root === "home" && scope === "rediscover";
}

function limitInfiniteData(data: unknown): unknown {
  if (!data || typeof data !== "object") return data;
  const candidate = data as { pages?: unknown; pageParams?: unknown };
  if (!Array.isArray(candidate.pages) || !Array.isArray(candidate.pageParams)) {
    return data;
  }
  if (candidate.pages.length <= MAX_PERSISTED_INFINITE_PAGES) return data;
  return {
    ...candidate,
    pages: candidate.pages.slice(0, MAX_PERSISTED_INFINITE_PAGES),
    pageParams: candidate.pageParams.slice(0, MAX_PERSISTED_INFINITE_PAGES),
  };
}

const MAX_WAIT_MS = 5_000;
const LARGE_DATA = 64 * 1024;
const CACHE_BUDGET = 32 * 1024 * 1024;
const COLLECTION_BUDGET = 12 * 1024 * 1024;
const DETAIL_BUDGET = 2 * 1024 * 1024;
const CHUNK = /^data-[a-z0-9-]+\.json$/;

type Entry = PersistedClient["clientState"]["queries"][number];
type Chunk = { file: string; bytes: number };
type Manifest = PersistedClient & {
  accountId?: string;
  chunks?: Record<string, Chunk>;
  /** ETags of the lists that have one (see list-tags), by query. */
  tags?: Record<string, string>;
};

function isCollection({ queryKey: [root, , kind] }: Entry) {
  return root === "user" &&
    (kind === "playlist-tracks" || kind === "favorites" || kind === "favorite-summary");
}

function chunkFile(name: string) {
  return new File(cacheDirectory(), name);
}

async function readManifest(file: File): Promise<Manifest | undefined> {
  try {
    const value = JSON.parse(await FileSystem.readAsStringAsync(file.uri)) as Manifest;
    if (Array.isArray(value?.clientState?.queries)) return value;
  } catch {
    // A missing file, or an interrupted write, is a normal cache miss.
  }
}

/** Serialize changed collections independently. Keep the previous files
 * until the replacement manifest is durable, including during app suspension. */
function createDiskCache() {
  let chunks = new Map<string, Chunk>();
  // For rejected query data, remember only a lower bound on its UTF-8 size.
  let known = new WeakMap<object, Chunk | { bytes: number }>();
  let serial = 0;
  let sweep = true;
  let accountId: string | null | undefined;

  function selectAccount(id: string | null) {
    const changed = accountId !== undefined && accountId !== id;
    accountId = id;
    return changed;
  }

  async function restore(client: QueryClient, buster: string, maxAge: number, current: () => boolean) {
    const saved = await readManifest(cacheFile()) ?? await readManifest(tempCacheFile());
    if (!saved || !current()) return;
    if (!saved.timestamp || Date.now() - saved.timestamp > maxAge || saved.buster !== buster) {
      await remove();
      return;
    }
    const entries = saved.clientState.queries;
    // v3 snapshots predate the explicit owner. Derive it from a user key.
    // Browse and lyrics keys are shared across users, so a mismatch must
    // discard the entire snapshot before any screen can read it.
    const owner = saved.accountId ?? entries.find((entry) => entry.queryKey[0] === "user")?.queryKey[1];
    if (accountId === null || (accountId !== undefined && owner !== accountId)) {
      await remove();
      return;
    }
    if (typeof owner === "string") accountId = owner;
    else if (entries.length) accountId = null;
    // Unmodified v3 caches contain every query inline. New caches can
    // hydrate Home's small queries immediately, ahead of the long lists.
    const inline = entries.filter((entry) => !saved.chunks?.[entry.queryHash]);
    for (const entry of inline) tagList(entry.state.data, saved.tags?.[entry.queryHash]);
    hydrate(client, { queries: inline, mutations: [] });
    const large = entries.filter((entry) => saved.chunks?.[entry.queryHash]);
    large.sort((a, b) => Number(a.queryKey[2] === "playlist-tracks") -
      Number(b.queryKey[2] === "playlist-tracks"));
    for (const entry of large) {
      if (!current()) return;
      const chunk = saved.chunks![entry.queryHash];
      if (!CHUNK.test(chunk.file)) continue;
      try {
        const raw = await FileSystem.readAsStringAsync(chunkFile(chunk.file).uri);
        if (!current()) return;
        const data = JSON.parse(raw);
        if (!data || typeof data !== "object") continue;
        entry.state.data = tagList(data, saved.tags?.[entry.queryHash]);
        hydrate(client, { queries: [entry], mutations: [] });
        known.set(data, chunk);
        chunks.set(entry.queryHash, chunk);
      } catch {
        // Losing a single collection should not hide the rest of the library.
      }
    }
  }

  async function save(snapshot: PersistedClient) {
    // Account selection can change while a large collection is written.
    // Keep the original owner even if the app exits before the queued purge.
    const owner = accountId;
    const dir = cacheDirectory();
    if (!(await FileSystem.getInfoAsync(dir.uri)).exists) {
      await FileSystem.makeDirectoryAsync(dir.uri, { intermediates: true });
    }
    const keep = new Map<string, Chunk>();
    const queries: Entry[] = [];
    const tags: Record<string, string> = {};
    let left = CACHE_BUDGET;
    const entries = snapshot.clientState.queries.sort((a, b) => b.state.dataUpdatedAt - a.state.dataUpdatedAt);
    for (const entry of entries) {
      if (queries.length === MAX_PERSISTED_QUERIES) break;
      const key = entry.queryHash;
      const original = entry.state.data;
      const object = original && typeof original === "object" ? original : undefined;
      const cached = object ? known.get(object) : undefined;
      const limit = Math.min(left, isCollection(entry) ? COLLECTION_BUDGET : DETAIL_BUDGET);
      if (cached && cached.bytes > limit) continue;

      const data = limitInfiniteData(original);
      let chunk = cached && chunks.get(key);
      if (chunk !== cached) chunk = undefined;
      if (chunk) {
        left -= chunk.bytes;
      } else {
        const raw = JSON.stringify(data);
        if (raw === undefined) continue;
        // UTF-8 takes at least one byte per UTF-16 code unit. Only encode
        // when the string might fit, including after the budget grows.
        const bytes = raw.length > limit ? raw.length : new TextEncoder().encode(raw).byteLength;
        if (bytes > limit) {
          if (object) known.set(object, { bytes });
          continue;
        }
        left -= bytes;
        if (object && bytes >= LARGE_DATA) {
          const file = `data-${Date.now().toString(36)}-${++serial}.json`;
          await FileSystem.writeAsStringAsync(chunkFile(file).uri, raw);
          chunk = { file, bytes };
          known.set(object, chunk);
        }
      }
      if (chunk) keep.set(key, chunk);
      const tag = listTag(original);
      if (tag) tags[key] = tag;
      const state = { ...entry.state, data: chunk ? undefined : data };
      // A transport failure may leave usable data behind. Never restore the
      // failure as a successful response or retain a serialized Error.
      if (state.status === "error") {
        state.status = "success";
        state.isInvalidated = true;
        state.error = state.fetchFailureReason = null;
        state.fetchFailureCount = 0;
      }
      queries.push({ ...entry, state });
    }

    const manifest: Manifest = {
      ...snapshot,
      accountId: owner ?? undefined,
      clientState: { mutations: [], queries },
      chunks: Object.fromEntries(keep),
      tags,
    };
    const temp = tempCacheFile();
    const file = cacheFile();
    await FileSystem.writeAsStringAsync(temp.uri, JSON.stringify(manifest));
    await FileSystem.deleteAsync(file.uri, { idempotent: true });
    await FileSystem.moveAsync({ from: temp.uri, to: file.uri });
    const previous = chunks;
    chunks = keep;
    // Once per process collect files orphaned by a previous interrupted save.
    const stale = sweep
      ? await FileSystem.readDirectoryAsync(dir.uri)
      : Array.from(previous.values(), (chunk) => chunk.file);
    sweep = false;
    const live = new Set(Array.from(keep.values(), (chunk) => chunk.file));
    for (const name of stale) {
      if (CHUNK.test(name) && !live.has(name)) {
        await FileSystem.deleteAsync(chunkFile(name).uri, { idempotent: true });
      }
    }
  }

  async function remove() {
    known = new WeakMap();
    chunks.clear();
    await FileSystem.deleteAsync(cacheDirectory().uri, { idempotent: true });
  }
  return { restore, save, remove, selectAccount, getAccount: () => accountId };
}

/** One subscriber per client. TanStack's stock subscription dehydrates on
 * every cache notification, so debouncing only the filesystem is too late. */
export function createQueryPersistence(client: QueryClient, buster: string, maxAge: number) {
  const disk = createDiskCache();
  const accountListeners = new Set<() => void>();
  function subscribeAccount(listener: () => void) {
    accountListeners.add(listener);
    return () => { accountListeners.delete(listener); };
  }
  function notifyAccount() {
    for (const listener of accountListeners) listener();
  }
  let chain = Promise.resolve();
  let epoch = 0;
  let unsubscribe: (() => void) | undefined;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let firstChange: number | undefined;
  let restoring: Promise<void> | undefined;
  let running = false;

  function cancel() {
    if (timer !== undefined) clearTimeout(timer);
    timer = firstChange = undefined;
  }

  function flush() {
    if (firstChange === undefined) return chain;
    cancel();
    const version = epoch;
    chain = chain.then(async () => {
      if (version !== epoch) return;
      const clientState = dehydrate(client, {
        shouldDehydrateMutation: () => false,
        shouldDehydrateQuery: shouldPersistQuery,
      });
      await disk.save({ timestamp: Date.now(), buster, clientState });
    }).catch(() => {
      // The next durable update can retry. A cache failure cannot block playback.
    });
    return chain;
  }

  function subscribe() {
    const cache = client.getQueryCache();
    const durable = new Map<string, Query["state"]>();
    for (const query of cache.getAll()) {
      if (shouldPersistQuery(query)) durable.set(query.queryHash, query.state);
    }
    unsubscribe = cache.subscribe(({ type, query }) => {
      if (type !== "added" && type !== "updated" && type !== "removed") return;
      const { state, queryHash } = query;
      const old = durable.get(queryHash);
      if (type !== "removed" && shouldPersistQuery(query)) {
        if (old && old.data === state.data && old.dataUpdatedAt === state.dataUpdatedAt &&
            old.status === state.status && old.isInvalidated === state.isInvalidated) return;
        durable.set(queryHash, state);
      } else if (!durable.delete(queryHash)) return;
      firstChange ??= Date.now();
      if (timer !== undefined) clearTimeout(timer);
      timer = setTimeout(flush, Math.min(WRITE_DEBOUNCE_MS, firstChange + MAX_WAIT_MS - Date.now()));
    });
  }

  function start() {
    running = true;
    const version = epoch;
    restoring ??= disk.restore(client, buster, maxAge, () => epoch === version)
      .catch(() => undefined).finally(notifyAccount);
    return restoring.then(() => {
      if (running && version === epoch && !unsubscribe) subscribe();
    });
  }

  function clear() {
    ++epoch;
    cancel();
    unsubscribe?.();
    unsubscribe = undefined;
    client.clear();
    if (running) subscribe();
    // In-flight writes must finish before the purge. Later saves queue after it.
    chain = chain.then(disk.remove).catch(() => undefined);
    return chain;
  }

  function stop() {
    running = false;
    unsubscribe?.();
    unsubscribe = undefined;
    void flush();
  }
  function selectAccount(id: string | null) {
    if (disk.getAccount() === id) return false;
    const changed = disk.selectAccount(id);
    if (changed) void clear();
    notifyAccount();
    return changed;
  }

  return { start, clear, flush, stop, selectAccount, subscribeAccount, getAccount: disk.getAccount };
}
