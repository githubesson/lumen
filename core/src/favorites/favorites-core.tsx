import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  useSyncExternalStore,
  type ReactNode,
} from "react";
import type { TrackListItem } from "../api";
import { useAuth } from "../auth/auth-core";
import { canonicalTrackId } from "../track";
import { createFavoritesStore, type FavoritesSnapshot } from "./favorites-store";

export interface FavoritesState extends FavoritesSnapshot {
  /** Takes a track's id in any form the server lists it in. */
  isFavorite: (id: string) => boolean;
  /** Changes what's shown for the track: for a heart that's pressed. */
  toggle: (id: string) => Promise<void>;
  /** Makes the track a favorite, or no longer one, whatever it is by now. */
  setFavorite: (id: string, favorited: boolean) => Promise<void>;
  refresh: () => Promise<void>;
  /** Has the first `count` rows, and a few more, loaded and up to date. */
  loadTo: (count: number) => void;
  /** Loads the rows still missing and resolves to the complete list. */
  loadAll: () => Promise<TrackListItem[]>;
}

const Ctx = createContext<FavoritesState | null>(null);

/**
 * Context-backed favorites provider. Mirrors the server's favorite set in
 * memory and applies optimistic toggles with rollback on API failure.
 *
 * This is the web client's provider. The mobile app deliberately does not use
 * it: it keeps favorites in the React Query cache instead, which lets a single
 * row subscribe to its own boolean rather than re-rendering every row on any
 * toggle. Both share `withFavoriteId`/`withFavorite` and the in-flight guard,
 * so the transition and rollback rules stay identical across the two storage
 * strategies.
 */
export function FavoritesProvider({ children }: { children: ReactNode }) {
  const { status } = useAuth();
  const [store] = useState(createFavoritesStore);
  const state = useSyncExternalStore(store.subscribe, store.getSnapshot, store.getSnapshot);
  useEffect(() => (status === "authed" ? store.start() : undefined), [status, store]);

  const { ids } = state;
  const isFavorite = useCallback((id: string) => ids.has(canonicalTrackId(id)), [ids]);

  const value = useMemo<FavoritesState>(() => {
    const { toggle, setFavorite, refresh, loadTo, loadAll } = store;
    return { ...state, isFavorite, toggle, setFavorite, refresh, loadTo, loadAll };
  }, [state, isFavorite, store]);

  return <Ctx.Provider value={value}>{children}</Ctx.Provider>;
}

export function useFavorites() {
  const ctx = useContext(Ctx);
  if (!ctx) throw new Error("useFavorites requires FavoritesProvider");
  return ctx;
}
