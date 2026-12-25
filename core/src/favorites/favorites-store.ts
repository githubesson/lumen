import { api, ApiError, type TrackListItem } from "../api";
import { canonicalTrackId } from "../track";
import { createToggleGuard, withFavoriteId } from "./favorite-toggle";

/** Rows fetched along with the ids: enough for Home and the first screens of Favorites. */
const FIRST_ROWS = 100;
/** The server's largest page, for the rest. */
const PAGE_ROWS = 500;
/** Few enough that covers and audio still get a connection where there are only six. */
const PARALLEL_PAGES = 3;
/** Rows kept ready past the last one shown. */
const ROWS_AHEAD = 40;
/** How often the list may change under a load before it gives up. */
const MAX_MOVES = 3;
const RETRY_DELAYS_MS = [2_000, 5_000, 15_000, 30_000, 60_000];

export interface FavoritesSnapshot {
  /** Every known favorite's id, canonical, most recent first. */
  ids: ReadonlySet<string>;
  /** How many favorites there are; null until all their ids are known. */
  total: number | null;
  /**
   * The rows loaded so far, in the same order and from the first one on. Always
   * agrees with `ids`: a row leaves when its track is unfavorited, and a newly
   * favorited track's row follows its id.
   */
  tracks: TrackListItem[];
  /** Some favorites have no row in `tracks` yet. */
  hasMore: boolean;
  /**
   * A list has arrived at least once, so an empty `tracks` means no
   * favorites rather than "not fetched yet". Stays true through later
   * refreshes, so a revalidation doesn't make a settled empty list look
   * unknown again.
   */
  loaded: boolean;
  /** A refresh is running. Loading further rows, or retrying by itself, isn't one. */
  loading: boolean;
  /** Further rows are on their way. */
  loadingMore: boolean;
  error: string | null;
}

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (reason: unknown) => void;
}

function deferred<T>(): Deferred<T> {
  let resolve!: Deferred<T>["resolve"];
  let reject!: Deferred<T>["reject"];
  const promise = new Promise<T>((yes, no) => {
    resolve = yes;
    reject = no;
  });
  return { promise, resolve, reject };
}

/** Older servers have no summary route, and may answer it with the web app's page. */
function lacksSummary(error: unknown): boolean {
  return error instanceof ApiError && [200, 404, 405, 501].includes(error.status);
}

function worthRetrying(error: unknown): boolean {
  return !(error instanceof ApiError) || error.status >= 500 || error.status === 429;
}

/**
 * The signed-in user's favorites: every id, from one small request, and rows
 * as they're needed. Nothing here is React's; see `FavoritesProvider`.
 *
 * What's fetched survives a failed request, so a load that breaks off carries
 * on where it stopped, by itself a few times and then when asked again.
 *
 * The order is the server's as of the last answer, with the toggles confirmed
 * since its request on top. Requests go out one after the other (a refresh is
 * two at once), so an answer is never older than the one before.
 */
export function createFavoritesStore() {
  // The ids as the server last gave them, with the toggles it has confirmed.
  let saved: ReadonlySet<string> = new Set();
  // Toggles on their way there, shown on top of `saved`: a failed one is
  // undone by forgetting it, whatever else has arrived meanwhile.
  const sending = new Map<string, boolean>();
  // Every confirmed toggle, in order. A response may have been put together
  // before the ones confirmed since its request, so those are applied to it.
  const confirmed: [id: string, favorited: boolean][] = [];
  const guard = createToggleGuard();
  // New favorites whose row, or place among other new ones, only the server knows.
  const unsettled = new Set<string>();

  const rows = new Map<string, TrackListItem>();
  let rowsChanged = false;
  // The rows sent since the last refresh. Others may be out of date, and are
  // shown as they are until the list is scrolled to them.
  const fresh = new Set<string>();

  // What to fetch: the ids, the first rows, fresh rows up to `target`, and
  // with `all` a row for every id.
  let idsWanted = true;
  let firstWanted = true;
  let target = FIRST_ROWS;
  let all: Deferred<TrackListItem[]> | null = null;

  let session: AbortController | null = null;
  let work: { session: AbortController; done: Promise<void> } | null = null;
  let retries = 0;
  let retryTimer: ReturnType<typeof setTimeout> | null = null;

  let complete = false;
  let loaded = false;
  let loading = true;
  let loadingMore = false;
  let error: string | null = null;
  const listeners = new Set<() => void>();
  let snapshot: FavoritesSnapshot = {
    ids: saved, total: null, tracks: [], hasMore: true, loaded, loading, loadingMore, error,
  };

  function publish() {
    let ids = saved;
    for (const [id, favorited] of sending) ids = withFavoriteId(ids, id, favorited);
    let { tracks } = snapshot;
    if (ids !== snapshot.ids || rowsChanged) {
      tracks = [];
      let index = 0;
      for (const id of ids) {
        const row = rows.get(id);
        if (row) tracks.push(row);
        // A new favorite's row, and during a refresh the newest, are on their
        // way and go in where they belong. Any other gap ends the list.
        else if (
          !sending.has(id) && !unsettled.has(id)
          && !(firstWanted && (index < FIRST_ROWS || tracks.length === 0))
        ) break;
        index += 1;
      }
      rowsChanged = false;
    }
    const next: FavoritesSnapshot = {
      ids,
      total: complete ? ids.size : null,
      tracks,
      hasMore: !complete || tracks.length < ids.size,
      loaded,
      loading,
      loadingMore,
      error,
    };
    const keys = Object.keys(next) as (keyof FavoritesSnapshot)[];
    if (keys.every((key) => next[key] === snapshot[key])) return;
    snapshot = next;
    for (const listener of listeners) listener();
  }

  function keepRows(page: TrackListItem[]) {
    for (const row of page) {
      rows.set(row.id, row);
      fresh.add(row.id);
    }
    rowsChanged = true;
  }

  /** Takes over ids from a response, `since` the number of toggles confirmed before its request. */
  function setSaved(ids: Iterable<string>, since: number) {
    const older = new Set(ids);
    const newest = new Set<string>();
    for (const [id, favorited] of confirmed.slice(since)) {
      older.delete(id);
      newest.delete(id);
      if (!favorited) continue;
      newest.add(id);
      unsettled.add(id);
    }
    saved = new Set([...[...newest].reverse(), ...older]);
  }

  /** The same for the newest rows. Any this didn't know were favorited elsewhere, so their ids join too. */
  function setNewest(page: TrackListItem[], limit: number, since: number) {
    const ids = page.map((row) => row.id);
    const everything = page.length < limit;
    setSaved(everything ? ids : [...ids, ...saved], since);
    complete ||= everything;
  }

  async function fetchIds(signal: AbortSignal) {
    const since = confirmed.length;
    const asked = [...unsettled];
    let ids: string[];
    try {
      ({ ids } = await api.favoriteSummary("", { signal }));
    } catch (err) {
      if (!lacksSummary(err)) throw err;
      const list = await api.listFavorites({ signal });
      keepRows(list);
      ids = list.map((row) => row.id);
    }
    for (const id of asked) unsettled.delete(id);
    setSaved(ids, since);
    complete = true;
    idsWanted = false;
    publish();
  }

  async function fetchFirst(signal: AbortSignal) {
    const since = confirmed.length;
    const page = await api.listFavoritesPage(FIRST_ROWS, 0, { signal });
    keepRows(page);
    // The ids asked for along with it say more.
    if (idsWanted) setNewest(page, FIRST_ROWS, since);
    firstWanted = false;
    loaded = true;
    publish();
  }

  /** Whether to ask about new favorites: once for a whole selection, when the last has landed. */
  function settleWanted(): boolean {
    return unsettled.size > 0 && !favoriting();
  }

  function favoriting(): boolean {
    return [...sending.values()].includes(true);
  }

  async function settleNew(signal: AbortSignal) {
    const since = confirmed.length;
    const asked = [...unsettled];
    // Down to the last of them, and a few extra, for ones favorited elsewhere since.
    const last = [...saved].findLastIndex((id) => unsettled.has(id));
    const limit = Math.min(PAGE_ROWS, last + 10);
    const page = await api.listFavoritesPage(limit, 0, { signal });
    keepRows(page);
    for (const id of asked) {
      // Not where it was expected: the list was changed elsewhere.
      if (unsettled.delete(id) && !page.some((row) => row.id === id)) idsWanted = firstWanted = true;
    }
    setNewest(page, limit, since);
    publish();
  }

  /** Where the next pages of missing rows start. */
  function missingPages(): number[] {
    const offsets: number[] = [];
    let index = 0;
    let covered = 0;
    for (const id of saved) {
      if (index >= target && !all) break;
      const missing = !unsettled.has(id) && (index < target ? !fresh.has(id) : !rows.has(id));
      if (missing && index >= covered) {
        if (offsets.length === PARALLEL_PAGES) break;
        offsets.push(index);
        covered = index + PAGE_ROWS;
      }
      index += 1;
    }
    return offsets;
  }

  /** Loads what's wanted, or what's left of it, until nothing is. */
  async function run(signal: AbortSignal) {
    let moves = 0;
    for (;;) {
      if (idsWanted || firstWanted) {
        await settled([idsWanted && fetchIds(signal), firstWanted && fetchFirst(signal)]);
        continue;
      }
      if (settleWanted()) {
        await settleNew(signal);
        continue;
      }
      const offsets = missingPages();
      if (offsets.length === 0) return;
      if (!loadingMore) {
        loadingMore = true;
        publish();
      }
      const expected = [...saved][offsets[0]];
      const pages = await Promise.allSettled(
        offsets.map((offset) => api.listFavoritesPage(PAGE_ROWS, offset, { signal })),
      );
      // In order, so rows never appear above ones already shown.
      for (const page of pages) {
        if (page.status === "rejected") {
          publish();
          throw page.reason;
        }
        keepRows(page.value);
      }
      publish();
      // Not where the ids said: the list was changed elsewhere.
      if (saved.has(expected) && !fresh.has(expected)) {
        moves += 1;
        if (moves > MAX_MOVES) throw new Error("Favorites kept changing while they loaded.");
        idsWanted = firstWanted = true;
      }
    }
  }

  function load(): Promise<void> {
    if (!session) return Promise.resolve();
    if (work?.session === session) return work.done;
    if (retryTimer !== null) clearTimeout(retryTimer);
    retryTimer = null;
    const current = { session, done: Promise.resolve() };
    work = current;
    current.done = run(session.signal).then(
      () => finish(current, null),
      (err: unknown) => finish(current, { reason: err }),
    );
    return current.done;
  }

  function finish(current: NonNullable<typeof work>, failure: { reason: unknown } | null) {
    if (work === current) work = null;
    if (session !== current.session) return;
    if (!failure && (idsWanted || firstWanted || settleWanted() || missingPages().length > 0)) {
      // Asked for between the last look and here.
      void load();
      return;
    }
    loading = false;
    loadingMore = false;
    if (!failure) {
      retries = 0;
      error = null;
      publish();
      // A new favorite's row is asked for once the last of them has landed.
      if (unsettled.size > 0) return;
      all?.resolve(snapshot.tracks);
      all = null;
      return;
    }
    // Every toggle reconciles against the server, so this is not fatal, but
    // swallowing it silently would make a persistently failing endpoint
    // indistinguishable from "no favorites".
    console.warn("favorites load failed", failure.reason);
    error = "Could not load favorites.";
    publish();
    if (worthRetrying(failure.reason) && retries < RETRY_DELAYS_MS.length) {
      retryTimer = setTimeout(() => void load(), RETRY_DELAYS_MS[retries]);
      retries += 1;
      return;
    }
    all?.reject(failure.reason);
    all = null;
  }

  /**
   * Revalidates the ids and the first rows. Joins a refresh that's already
   * running, so opening a page doesn't restart it.
   */
  function refresh(): Promise<void> {
    if (work?.session !== session || !(idsWanted || firstWanted)) {
      idsWanted = true;
      firstWanted = true;
      // After a failure, what it was asked for is still being waited on, and
      // what it got is recent.
      if (error === null) {
        target = FIRST_ROWS;
        fresh.clear();
      }
    }
    retries = 0;
    loading = true;
    error = null;
    publish();
    return load();
  }

  /** Has the first `count` rows, and a few more, loaded and up to date. */
  function loadTo(count: number) {
    target = Math.max(target, count + ROWS_AHEAD);
    if (retryTimer === null) void load();
  }

  /** Loads the rows still missing and resolves to the complete list. */
  function loadAll(): Promise<TrackListItem[]> {
    if (!snapshot.hasMore) return Promise.resolve(snapshot.tracks);
    all ??= deferred();
    const { promise } = all;
    retries = 0;
    void load();
    return promise;
  }

  /** Makes a track a favorite, or no longer one. Does nothing if that's what it is. */
  async function setFavorite(trackId: string, favorited: boolean): Promise<void> {
    const id = canonicalTrackId(trackId);
    await guard.run(id, async () => {
      if (snapshot.ids.has(id) === favorited) return;
      sending.set(id, favorited);
      publish();
      try {
        if (favorited) await api.favorite(trackId);
        else await api.unfavorite(trackId);
      } catch {
        sending.delete(id);
        publish();
        return;
      }
      sending.delete(id);
      confirmed.push([id, favorited]);
      if (!favorited) {
        unsettled.delete(id);
        // One row fewer is ready now, which is no reason to fetch the next page.
        target -= 1;
      } else if (!rows.has(id) || favoriting() || saved.has(id)) {
        // Not surely the newest: another is on its way too, or an answer had it
        // meanwhile, at a place it may have left.
        unsettled.add(id);
      } else {
        fresh.add(id);
      }
      // With nothing else on its way this is what's shown already.
      saved = sending.size === 0 ? snapshot.ids : withFavoriteId(saved, id, favorited);
      publish();
    });
    if (settleWanted() || all) void load();
  }

  function toggle(trackId: string): Promise<void> {
    return setFavorite(trackId, !snapshot.ids.has(canonicalTrackId(trackId)));
  }

  /** Starts loading; returns what stops it. What's known stays. */
  function start(): () => void {
    const started = new AbortController();
    session = started;
    void refresh();
    return () => {
      started.abort();
      if (session !== started) return;
      session = null;
      if (retryTimer !== null) clearTimeout(retryTimer);
      retryTimer = null;
      all?.reject(started.signal.reason);
      all = null;
    };
  }

  return {
    start,
    refresh,
    loadTo,
    loadAll,
    setFavorite,
    toggle,
    getSnapshot: () => snapshot,
    subscribe(listener: () => void) {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
  };
}

/** Waits for all of them, so one failure doesn't lose what the others bring, then throws the first. */
async function settled(jobs: (Promise<void> | false)[]) {
  for (const result of await Promise.allSettled(jobs)) {
    if (result.status === "rejected") throw result.reason;
  }
}
