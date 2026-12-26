import { useCallback, useSyncExternalStore } from "react";
import { AppState, type NativeEventSubscription } from "react-native";
import {
  onlineManager,
  queryOptions,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";
import {
  api,
  ApiError,
  canonicalTrackId,
  createToggleGuard,
  useAuth,
  withFavorite,
  type TrackListItem,
} from "@music-library/core";
import {
  favoriteIds,
  knownFavorites,
  shareFavorites,
  summarizeFavorites,
  updateFavoriteSummary,
  type FavoriteSummary,
} from "../lib/favorite-data";
import { listTag, tagList } from "../lib/list-tags";
import { qk } from "../lib/query-keys";

/**
 * Favorites, backed by the React Query cache rather than core's context
 * provider. The cache is what lets {@link useFavorite} subscribe a single row
 * to its own boolean, so toggling one favorite does not re-render the list.
 *
 * The optimistic transition itself is core's {@link withFavorite}, shared with
 * the web provider — the two had independently written rollback logic, which
 * is precisely the part that must not differ. So is the in-flight guard: a
 * second toggle of a track while its request is out is dropped.
 */

// Module-level, like the query cache it guards; keys carry the user id.
const toggleGuard = createToggleGuard();
// Each key's guarded request while it's out, so a removal whose Undo window
// closes during a toggle of the same track (its favorite still being sent)
// can wait for it instead of being dropped by the guard.
const inFlight = new Map<string, Promise<boolean>>();

/** `toggleGuard.run`, noting the request while it runs. */
function runGuarded(key: string, task: () => Promise<void>): Promise<boolean> {
  let started = false;
  const run = toggleGuard.run(key, () => {
    started = true;
    return task();
  });
  // The guard starts the task at once, so this is known already.
  if (started) {
    inFlight.set(key, run);
    void run
      .catch(() => false)
      .then(() => {
        if (inFlight.get(key) === run) inFlight.delete(key);
      });
  }
  return run;
}

/** A removal that finds its track's request still out tries this often after it. */
const COMMIT_RETRIES = 3;

/** A read started by a newly opened screen should see any outstanding writes. */
async function waitForWrites(userId: string | undefined) {
  if (!inFlight.size) return;
  const prefix = userId + ":";
  await Promise.allSettled([...inFlight].filter(([key]) => key.startsWith(prefix)).map(([, request]) => request));
}

function sameOrder(rows: TrackListItem[], ids: string[]) {
  return rows.length === ids.length && rows.every((row, i) => row.id === ids[i]);
}

/** A hydrated full list may not have had an observer yet. Attach the same
 * sharing policy before the first optimistic write to that restored cache. */
function updateLoadedFavorites(
  client: QueryClient,
  userId: string | undefined,
  update: (rows: TrackListItem[]) => TrackListItem[],
  updatedAt?: number,
) {
  const queryKey = qk.favorites(userId);
  const loaded = client.getQueryCache().find({ queryKey, exact: true });
  if (!loaded?.state.data) return;
  if (loaded.options.structuralSharing !== shareFavorites) {
    loaded.setOptions({ ...loaded.options, structuralSharing: shareFavorites });
  }
  client.setQueryData<TrackListItem[]>(queryKey, (rows) => rows && update(rows), { updatedAt });
}

export function favoritesQueryOptions(userId: string | undefined) {
  return queryOptions({
    queryKey: qk.favorites(userId),
    structuralSharing: shareFavorites,
    queryFn: async ({ client, signal }) => {
      await waitForWrites(userId);
      const previous = client.getQueryData<TrackListItem[]>(qk.favorites(userId));
      const answer = await api.listFavoritesIfChanged(listTag(previous), { signal });
      const rows = answer.data ? tagList(answer.data, answer.etag) : previous!;
      if (!signal.aborted) {
        const key = qk.favoriteSummary(userId);
        const summary = client.getQueryData<FavoriteSummary>(key);
        // A refresh in Favorites can be the first to see edits elsewhere.
        // Avoid bouncing a summary-initiated invalidation back to it.
        const invalidated = client.getQueryState(qk.favorites(userId))?.isInvalidated;
        if (summary && !invalidated && !sameOrder(rows, summary.ids)) {
          void client.invalidateQueries({ queryKey: key, exact: true }, { cancelRefetch: false });
        }
      }
      return rows;
    },
  });
}

export function favoriteSummaryOptions(client: QueryClient, userId: string | undefined) {
  const fullKey = qk.favorites(userId);
  return queryOptions({
    queryKey: qk.favoriteSummary(userId),
    structuralSharing: shareFavorites,
    // A previous app version persisted only the complete list. Show it
    // immediately offline, but fetch the compact daily shelf when online.
    initialData: () => {
      const rows = client.getQueryData<TrackListItem[]>(fullKey);
      return rows ? summarizeFavorites(rows, new Date().toDateString()) : undefined;
    },
    initialDataUpdatedAt: 0,
    queryFn: async ({ signal }): Promise<FavoriteSummary> => {
      await waitForWrites(userId);
      const seed = new Date().toDateString();
      const previous = client.getQueryData<FavoriteSummary>(qk.favoriteSummary(userId));
      let answer;
      try {
        answer = await api.favoriteSummaryIfChanged(seed, listTag(previous), { signal });
      } catch (error) {
        // Older deployments may serve the SPA shell for an unknown GET.
        if (signal.aborted || !(error instanceof ApiError) || ![200, 404, 405, 501].includes(error.status)) {
          throw error;
        }
        const rows = await client.fetchQuery({ ...favoritesQueryOptions(userId), staleTime: 0 });
        return summarizeFavorites(rows, seed);
      }
      const summary = answer.data ?? previous!;
      const full = client.getQueryState<TrackListItem[]>(fullKey);
      if (!signal.aborted && full?.data && full.fetchStatus === "idle" && !sameOrder(full.data, summary.ids)) {
        // Reorder and remove by ID. Only a genuinely new, unknown track needs
        // more metadata, and a hidden list can wait for its next consumer.
        const rows = knownFavorites(summary, full.data);
        if (!full.isInvalidated && rows.length === summary.ids.length) {
          updateLoadedFavorites(client, userId, () => rows, full.dataUpdatedAt);
        } else {
          void client.invalidateQueries({ queryKey: fullKey, exact: true });
        }
      }
      return tagList({ ...summary, seed }, answer.etag);
    },
  });
}

// Toggling a track outside the shelf should not re-render all of Home.
function selectShelf({ seed, tracks, ids }: FavoriteSummary) {
  return { seed, tracks, hasFavorites: ids.length > 0 };
}

export function useFavoriteShelf() {
  const { status, me } = useAuth();
  const client = useQueryClient();
  return useQuery({
    ...favoriteSummaryOptions(client, me?.id),
    select: selectShelf,
    enabled: status === "authed" && !!me?.id,
  });
}

/** How long a favorite swiped away in the Favorites list can be undone. */
export const FAVORITE_UNDO_MS = 4000;
/** The Undo strip's closing animation, before the track leaves the list. */
export const FAVORITE_REMOVAL_CLOSE_MS = 320;

/**
 * A favorite removed with Undo: `holding` while the Undo strip shows,
 * `closing` once it folds away and while the DELETE is out.
 */
export type PendingRemovalPhase = "holding" | "closing";

interface PendingRemoval {
  phase: PendingRemovalPhase;
  /** The DELETE has started: Undo is too late, and toggles wait for it. */
  committing: boolean;
  timer: ReturnType<typeof setTimeout> | null;
  /** Sends it now; the same promise however often it's asked. */
  commit: () => Promise<void>;
}

/**
 * Removals waiting out their Undo window, by `${userId}:${trackId}`. The
 * track stays in the favorites cache (and on the server) until the window
 * closes: favoriting it again would move it to the top, and Undo has to put
 * the row back where it was. Module state rather than row state, so a row
 * that scrolls away and is recycled finds its strip again, and the timer
 * outlives it.
 */
const pendingRemovals = new Map<string, PendingRemoval>();
const pendingListeners = new Set<() => void>();
let appStateSubscription: NativeEventSubscription | null = null;

function emitPendingRemovals() {
  for (const listener of pendingListeners) listener();
}

const noSubscription = () => () => {};

function subscribePendingRemovals(listener: () => void) {
  pendingListeners.add(listener);
  return () => {
    pendingListeners.delete(listener);
  };
}

// The app may be suspended in the background, timers and all: send what's
// waiting before that, rather than on some later launch or never.
function watchAppState() {
  appStateSubscription ??= AppState.addEventListener("change", (status) => {
    if (status !== "background") return;
    for (const removal of [...pendingRemovals.values()]) void removal.commit();
  });
}

function settlePendingRemoval(key: string, removal: PendingRemoval) {
  if (removal.timer) clearTimeout(removal.timer);
  if (pendingRemovals.get(key) !== removal) return;
  pendingRemovals.delete(key);
  if (pendingRemovals.size === 0) {
    appStateSubscription?.remove();
    appStateSubscription = null;
  }
  emitPendingRemovals();
}

/** How long signing out waits on removals it sends first. */
const FLUSH_LIMIT_MS = 3000;

/**
 * Sends every removal still waiting on Undo, and waits for them (up to
 * {@link FLUSH_LIMIT_MS}). For signing out: the session ends with it, and the
 * account switch clears the cache, so anything left would never be sent and
 * the server would keep the favorite. The root layout passes it to the
 * AuthProvider's `beforeLogout`.
 */
export async function flushPendingFavoriteRemovals(): Promise<void> {
  const sends = [...pendingRemovals.values()].map((removal) => removal.commit());
  if (sends.length === 0) return;
  let timer: ReturnType<typeof setTimeout> | undefined;
  await Promise.race([
    Promise.allSettled(sends),
    new Promise<void>((resolve) => {
      timer = setTimeout(resolve, FLUSH_LIMIT_MS);
    }),
  ]);
  clearTimeout(timer);
}

// Library rows leave out the source that favorites' ids start with.
function favoriteKey(userId: string | undefined, trackId: string | null) {
  return userId && trackId ? `${userId}:${canonicalTrackId(trackId)}` : null;
}

/** Full metadata, loaded by the Favorites tab, Shuffle and CarPlay. */
export function useFavoritesQuery(enabled = true) {
  const { status, me } = useAuth();
  return useQuery({
    ...favoritesQueryOptions(me?.id),
    enabled: enabled && status === "authed" && !!me?.id,
  });
}

/**
 * Where a favorite removed with Undo is (see {@link PendingRemovalPhase}),
 * or null. Pass null to skip the lookup.
 */
export function usePendingFavoriteRemoval(
  trackId: string | null,
): PendingRemovalPhase | null {
  const { me } = useAuth();
  const key = favoriteKey(me?.id, trackId);
  const snapshot = () => (key ? (pendingRemovals.get(key)?.phase ?? null) : null);
  return useSyncExternalStore(key ? subscribePendingRemovals : noSubscription, snapshot, snapshot);
}

const NO_PENDING_IDS: ReadonlySet<string> = new Set();
let pendingIdsSnapshot: { userId: string; ids: ReadonlySet<string> } | null = null;

/** The user's track ids waiting on Undo; the same set while they don't change. */
function pendingRemovalIds(userId: string | undefined): ReadonlySet<string> {
  if (!userId) return NO_PENDING_IDS;
  const prefix = `${userId}:`;
  const ids: string[] = [];
  for (const key of pendingRemovals.keys()) {
    if (key.startsWith(prefix)) ids.push(key.slice(prefix.length));
  }
  if (ids.length === 0) return NO_PENDING_IDS;
  const cached = pendingIdsSnapshot;
  if (
    cached?.userId === userId &&
    cached.ids.size === ids.length &&
    ids.every((id) => cached.ids.has(id))
  ) {
    return cached.ids;
  }
  pendingIdsSnapshot = { userId, ids: new Set(ids) };
  return pendingIdsSnapshot.ids;
}

/**
 * Ids of the favorites removed with Undo and not yet sent. Their rows stay
 * listed (with the Undo strip), but they already read as removed, so counts
 * and play queues leave them out.
 */
export function usePendingFavoriteRemovalIds(): ReadonlySet<string> {
  const { me } = useAuth();
  const userId = me?.id;
  const snapshot = () => pendingRemovalIds(userId);
  return useSyncExternalStore(subscribePendingRemovals, snapshot, snapshot);
}

/**
 * Select one boolean from the shared query. React Query only notifies this
 * observer when that track's result changes, rather than rerendering every row
 * after any favorite toggle. A removal waiting out its Undo window already
 * reads as not a favorite.
 */
export function useFavorite(id: string): boolean {
  const { status, me } = useAuth();
  const client = useQueryClient();
  const selectFavorite = useCallback(
    (summary: FavoriteSummary) => favoriteIds(summary).has(canonicalTrackId(id)),
    [id],
  );
  const query = useQuery({
    ...favoriteSummaryOptions(client, me?.id),
    enabled: status === "authed" && !!me?.id && !!id,
    select: selectFavorite,
  });
  const key = favoriteKey(me?.id, id);
  const removing = useSyncExternalStore(subscribePendingRemovals, () =>
    key ? pendingRemovals.has(key) : false,
  );
  return (query.data ?? false) && !removing;
}

/** Cancels a removal still inside its Undo window. Returns whether it did. */
function cancelPendingRemoval(key: string | null): boolean {
  const removal = key ? pendingRemovals.get(key) : undefined;
  if (!key || !removal || removal.committing) return false;
  settlePendingRemoval(key, removal);
  return true;
}

// Reconcile membership once the burst settles. A matching server response
// leaves all metadata alone, including open Favorites and CarPlay observers.
const reconcileTimers = new WeakMap<QueryClient, Map<string, ReturnType<typeof setTimeout>>>();
function reconcileFavorites(client: QueryClient, userId: string) {
  let timers = reconcileTimers.get(client);
  if (!timers) {
    timers = new Map();
    reconcileTimers.set(client, timers);
  }
  clearTimeout(timers.get(userId));
  timers.set(userId, setTimeout(() => {
    timers.delete(userId);
    if ([...inFlight.keys()].some((key) => key.startsWith(userId + ":"))) return;
    const fullKey = qk.favorites(userId);
    const summaryKey = qk.favoriteSummary(userId);
    const full = client.getQueryCache().find<TrackListItem[]>({ queryKey: fullKey, exact: true });
    const summary = client.getQueryCache().find<FavoriteSummary>({ queryKey: summaryKey, exact: true });
    // The account may have signed out, clearing both caches.
    if (!full && !summary) return;
    if (full?.isActive() && !full.state.data) {
      // The write interrupted the first load of the visible Favorites tab.
      void client.invalidateQueries({ queryKey: fullKey, exact: true });
    }
    // With the last edit confirmed, a read would only give the same summary.
    // It's still needed if an edit stopped the full list from catching up.
    const confirmed = listTag(summary?.state.data) ? summary?.state.data : undefined;
    if (confirmed && (!full?.state.data || sameOrder(full.state.data, confirmed.ids))) return;
    if (!summary?.isActive() && full?.isActive()) {
      void client.prefetchQuery({ ...favoriteSummaryOptions(client, userId), staleTime: 0 });
    } else {
      void client.invalidateQueries({ queryKey: summaryKey, exact: true });
    }
  }, 450));
}

async function changeFavorite(
  client: QueryClient,
  userId: string,
  pressed: TrackListItem,
  removeOnly = false,
) {
  if (!onlineManager.isOnline()) return;
  const track = { ...pressed, id: canonicalTrackId(pressed.id) };
  const fullKey = qk.favorites(userId);
  const summaryKey = qk.favoriteSummary(userId);
  await Promise.all([
    client.cancelQueries({ queryKey: fullKey, exact: true }),
    client.cancelQueries({ queryKey: summaryKey, exact: true }),
  ]);
  const rows = client.getQueryData<TrackListItem[]>(fullKey);
  const summary = client.getQueryData<FavoriteSummary>(summaryKey);
  const rowAt = rows?.findIndex((item) => item.id === track.id) ?? -1;
  const before = summary ?? summarizeFavorites(rows ?? [], new Date().toDateString());
  const idAt = before.ids.indexOf(track.id);
  const shelfAt = before.tracks.findIndex((item) => item.id === track.id);
  const wasFavorite = idAt >= 0;
  if (removeOnly && !wasFavorite) return;

  // Never create a partial full-list cache when only membership is loaded.
  // Restore just this track on error, retaining concurrent edits to others.
  function apply(rollback: boolean) {
    updateLoadedFavorites(client, userId, (current) => withFavorite(
      current,
      rollback ? rows?.[rowAt] ?? track : track,
      rollback ? rowAt >= 0 : !wasFavorite,
      rollback ? rowAt : 0,
    ));
    client.setQueryData<FavoriteSummary>(summaryKey, (current) => {
      if (!current && rollback) return;
      return updateFavoriteSummary(
        current ?? before,
        rollback ? before.tracks[shelfAt] ?? track : track,
        rollback ? wasFavorite : !wasFavorite,
        rollback ? idAt : 0,
        rollback ? shelfAt : 0,
      );
    });
  }
  apply(false);
  const edited = client.getQueryData<FavoriteSummary>(summaryKey);
  // Only an unedited copy has a tag, so this names the list on both sides.
  const base = listTag(summary);
  const edit = base ? [{ base, seed: before.seed, at: wasFavorite ? idAt : undefined }] as const : [];
  let receipt;
  try {
    receipt = await (wasFavorite ? api.unfavorite(track.id, ...edit) : api.favorite(track.id, ...edit));
  } catch {
    apply(true);
    return;
  }
  // Another toggle since then has made a list the receipt isn't for.
  if (receipt && edited && client.getQueryData(summaryKey) === edited) {
    const confirmed = { ...edited, tracks: receipt.tracks ?? [] };
    tagList(client.setQueryData<FavoriteSummary>(summaryKey, confirmed), receipt.etag);
  }
}

/**
 * Sends a removal once its Undo window has closed: the track leaves the
 * cache, then the server. It runs in the toggle guard, so a toggle while the
 * DELETE is out is dropped like any in-flight one; if the track's own request
 * is still out when the window closes, it goes after that one. A failure puts
 * the row back at its old index; the server never moved it.
 */
async function commitPendingRemoval(
  queryClient: QueryClient,
  userId: string,
  track: TrackListItem,
  key: string,
  removal: PendingRemoval,
) {
  if (removal.committing || pendingRemovals.get(key) !== removal) return;
  removal.committing = true;
  if (removal.timer) clearTimeout(removal.timer);
  removal.timer = null;
  // Sent early (the app went to the background, a sign-out): the strip
  // folds away as when its window runs out, rather than offering an Undo
  // that's too late.
  if (removal.phase !== "closing") {
    removal.phase = "closing";
    emitPendingRemovals();
  }
  let started = false;
  const send = () =>
    runGuarded(key, async () => {
      started = true;
      await changeFavorite(queryClient, userId, track, true);
    });
  try {
    let sent = await send();
    for (let tries = 0; !sent && tries < COMMIT_RETRIES; tries += 1) {
      await inFlight.get(key)?.catch(() => false);
      sent = await send();
    }
  } finally {
    // Only now, after the cache has dropped the row: settling first would
    // show it again for a moment.
    settlePendingRemoval(key, removal);
    if (started) reconcileFavorites(queryClient, userId);
  }
}

/** Optimistic favorites actions that update the same cache all screens read. */
export function useFavoriteActions() {
  const { me } = useAuth();
  const queryClient = useQueryClient();
  const userId = me?.id;

  const refresh = useCallback(async () => {
    if (!userId) return;
    await Promise.all([
      queryClient.invalidateQueries({ queryKey: qk.favorites(userId), exact: true }),
      queryClient.invalidateQueries({ queryKey: qk.favoriteSummary(userId), exact: true }),
    ]);
  }, [queryClient, userId]);

  /**
   * Flips `track`'s favorite, optimistically. Resolves once it's settled,
   * to whether it ran: not without a user, nor while the track's previous
   * request is still out (see {@link canToggle}).
   */
  const toggle = useCallback(
    async (track: TrackListItem): Promise<boolean> => {
      const key = favoriteKey(userId, track.id);
      if (!userId || !key) return false;
      // A removal still waiting on Undo reads as not a favorite, so this
      // toggle means "keep it": cancel the removal, and it stays in place.
      if (cancelPendingRemoval(key)) return true;
      if (!onlineManager.isOnline()) return false;
      let started = false;
      try {
        return await runGuarded(key, async () => {
          started = true;
          await changeFavorite(queryClient, userId, track);
        });
      } finally {
        // Outside the guard, so a tap during the refetch isn't dropped.
        if (started) reconcileFavorites(queryClient, userId);
      }
    },
    [queryClient, userId],
  );

  /**
   * Whether {@link toggle} would run for `track` now, known at once: a swipe
   * confirms on the spot, not after the request. False without a user or
   * while the track's previous request is still out (the guard drops it).
   */
  const canToggle = useCallback(
    (track: TrackListItem) => {
      const key = favoriteKey(userId, track.id);
      if (!key) return false;
      return pendingRemovals.has(key) || (onlineManager.isOnline() && !inFlight.has(key));
    },
    [userId],
  );

  /**
   * Removes a favorite with Undo (the Favorites list's swipe): it reads as
   * removed at once, holds for {@link FAVORITE_UNDO_MS}, folds away for
   * {@link FAVORITE_REMOVAL_CLOSE_MS}, and only then leaves the cache and the
   * server. Leaving the app sends it straight away. Returns whether it
   * started one (not without a user, nor twice).
   */
  const removeWithUndo = useCallback(
    (track: TrackListItem): boolean => {
      const key = favoriteKey(userId, track.id);
      if (!userId || !key || pendingRemovals.has(key) || !onlineManager.isOnline()) return false;
      let sending: Promise<void> | null = null;
      const removal: PendingRemoval = {
        phase: "holding",
        committing: false,
        timer: null,
        commit: () => {
          sending ??= commitPendingRemoval(queryClient, userId, track, key, removal);
          return sending;
        },
      };
      removal.timer = setTimeout(() => {
        removal.phase = "closing";
        removal.timer = setTimeout(() => void removal.commit(), FAVORITE_REMOVAL_CLOSE_MS);
        emitPendingRemovals();
      }, FAVORITE_UNDO_MS);
      pendingRemovals.set(key, removal);
      watchAppState();
      emitPendingRemovals();
      return true;
    },
    [queryClient, userId],
  );

  /** Undo for {@link removeWithUndo}, while there's still time. */
  const undoRemoval = useCallback(
    (track: TrackListItem) => cancelPendingRemoval(favoriteKey(userId, track.id)),
    [userId],
  );

  return { refresh, toggle, canToggle, removeWithUndo, undoRemoval };
}
