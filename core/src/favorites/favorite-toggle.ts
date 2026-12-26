/**
 * The optimistic-toggle transition, as pure functions.
 *
 * The two clients store favorites differently and should keep doing so: the
 * web holds a `Set<string>` in its favorites store, while mobile holds the
 * full rows in a React Query cache so a single row can subscribe to its own
 * boolean without re-rendering the list. What they must agree on is the
 * *transition* — and that is where both copies had subtly different rollback
 * logic.
 *
 * Both are expressed as "set membership to `favorited`" rather than "flip it",
 * which is what makes them idempotent: a toggle that lands twice, or a
 * rollback for a track another toggle already restored, converges instead of
 * flipping back and forth.
 */

/**
 * Set-of-ids form, for the web's favorites store. The set is in the server's
 * most-recent-first order, so a newly favorited track goes to the front.
 * Returns the original set when nothing changes.
 */
export function withFavoriteId(
  ids: ReadonlySet<string>,
  id: string,
  favorited: boolean,
): ReadonlySet<string> {
  if (ids.has(id) === favorited) return ids;
  if (favorited) return new Set([id, ...ids]);
  const next = new Set(ids);
  next.delete(id);
  return next;
}

/**
 * Row-list form, for the query-cache-backed provider. Newly favorited tracks
 * go to the front, matching the server's most-recent-first ordering, so the
 * optimistic row lands where the refetch will put it. `at` puts it back at
 * that index instead, for a removal that failed: the server never moved it.
 *
 * Returns the original array reference when nothing changes, so React Query
 * can skip notifying subscribers.
 */
export function withFavorite<T extends { id: string }>(
  rows: T[],
  track: T,
  favorited: boolean,
  at = 0,
): T[] {
  const present = rows.some((row) => row.id === track.id);
  if (favorited) {
    if (present) return rows;
    const index = Math.max(0, Math.min(at, rows.length));
    return [...rows.slice(0, index), track, ...rows.slice(index)];
  }
  return present ? rows.filter((row) => row.id !== track.id) : rows;
}

/**
 * Drops a second toggle of a track while its first is still in flight. Two
 * concurrent requests for one track (favorite, then unfavorite) can land in
 * either order, leaving the server opposite to what the UI shows; dropping the
 * second tap keeps them in step. Keys are per track (per user on mobile, whose
 * guard outlives a session).
 */
export interface ToggleGuard {
  /** Runs `task` unless one is in flight for `key`; resolves whether it ran. */
  run(key: string, task: () => Promise<void>): Promise<boolean>;
}

export function createToggleGuard(): ToggleGuard {
  const pending = new Set<string>();
  return {
    async run(key, task) {
      if (pending.has(key)) return false;
      pending.add(key);
      try {
        await task();
      } finally {
        pending.delete(key);
      }
      return true;
    },
  };
}
