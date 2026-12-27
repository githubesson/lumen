import type { LibraryChange, SearchType, TrackDetail } from "@music-library/core";
import { hashKey, type QueryClient, type QueryKey } from "@tanstack/react-query";

/**
 * Centralized React Query key factory.
 *
 * Every `useQuery` / `useInfiniteQuery` read and every
 * `invalidateQueries` / `setQueryData` write must build its key here so reads
 * and writes can never drift into mismatched namespaces. React Query matches
 * keys by prefix from index 0, so a write that targets a shorter prefix
 * invalidates every longer key beneath it — which only works if both sides
 * agree on that prefix. Hand-spelling keys at each call site is exactly how
 * that agreement was lost before (e.g. a read under `["user", id, "playlists"]`
 * that a write tried to invalidate with `["playlists"]`, which never matched).
 *
 * Namespaces:
 *  - User-scoped `["user", userId, …]` for anything tied to the signed-in
 *    account (library detail, favorites, recent, playlists). Invalidating
 *    {@link qk.userRoot} refreshes them all at once.
 *  - Library browse lists `["tracks" | "albums" | "artists", search?]` for the
 *    paginated lists (the backend already scopes these to the caller). Call
 *    with no argument for the invalidation root, with a search term for a read.
 *  - A few standalone keys (share fetch, collaborators) and the
 *    `["admin", …]` keys.
 */

export type UserId = string | undefined;
type Id = string | undefined;

export const qk = {
  /** Root of every user-scoped key; invalidating this refreshes the account. */
  userRoot: ["user"] as const,

  search: (userId: UserId, query: string, type: SearchType) => ["user", userId, "search", query, type] as const,
  tidalReleases: (userId: UserId, id: Id) => ["user", userId, "tidal-releases", id] as const,
  tidalArtist: (userId: UserId, id: Id) => ["user", userId, "tidal-artist", id] as const,
  /** TIDAL's details for a track's info screen; fetched live, never persisted. */
  tidalTrack: (userId: UserId, id: Id) => ["user", userId, "tidal-track", id] as const,

  discovery: (userId: UserId, day: string) => ["user", userId, "discovery", day] as const,
  radio: (userId: UserId, seed: string) => ["user", userId, "radio", seed] as const,

  // ---- user-scoped ----
  playlists: (userId: UserId) => ["user", userId, "playlists"] as const,
  /** The playlists list asked which of them hold `trackId` (the add-to-playlist
   *  picker's badges). Under `playlists`, so refreshing those refreshes it. */
  playlistsWithTrack: (userId: UserId, trackId: Id) =>
    ["user", userId, "playlists", "with-track", trackId] as const,
  playlist: (userId: UserId, id: Id) =>
    ["user", userId, "playlist", id] as const,
  playlistTracks: (userId: UserId, id: Id) =>
    ["user", userId, "playlist-tracks", id] as const,
  playlistInvites: (userId: UserId) =>
    ["user", userId, "playlist-invites"] as const,

  favoriteSummary: (userId: UserId) => ["user", userId, "favorite-summary"] as const,
  favorites: (userId: UserId) => ["user", userId, "favorites"] as const,
  recent: (userId: UserId) => ["user", userId, "recent"] as const,

  /** Flat first page of albums for the CarPlay browse list. Separate from
   *  {@link qk.albumsList}, which the phone reads as an infinite query — the
   *  same key would mean two cache shapes clobbering each other. */
  carPlayAlbums: (userId: UserId) => ["user", userId, "carplay-albums"] as const,

  album: (userId: UserId, id: Id) => ["user", userId, "album", id] as const,
  albumTracks: (userId: UserId, id: Id) =>
    ["user", userId, "album-tracks", id] as const,
  tidalAlbum: (userId: UserId, id: Id) =>
    ["user", userId, "tidal-album", id] as const,
  artist: (userId: UserId, id: Id) => ["user", userId, "artist", id] as const,
  artistTracks: (userId: UserId, id: Id) =>
    ["user", userId, "artist-tracks", id] as const,
  artistReleasePreview: (userId: UserId, id: Id) =>
    ["user", userId, "artist-release-preview", id] as const,
  track: (userId: UserId, id: Id) => ["user", userId, "track", id] as const,

  // ---- library browse lists (search-scoped) ----
  tracksList: (search?: string) =>
    search === undefined ? (["tracks"] as const) : (["tracks", search] as const),
  albumsList: (search?: string) =>
    search === undefined ? (["albums"] as const) : (["albums", search] as const),
  artistsList: (search?: string) =>
    search === undefined
      ? (["artists"] as const)
      : (["artists", search] as const),

  // ---- standalone ----
  /** Public/share track fetch used by the share modal (not user-scoped). */
  shareTrack: (id: Id) => ["track", id] as const,
  /** Keyed on everything the lyrics request sends, duration included. */
  lyrics: (
    id: Id,
    title?: string,
    artist?: string,
    album?: string,
    durationSec?: number,
  ) =>
    ["lyrics", id, title ?? "", artist ?? "", album ?? "", durationSec ?? ""] as const,
  playlistCollaborators: (id: Id) =>
    ["playlist-collaborators", id] as const,

  // ---- admin ----
  adminMusicRoots: ["admin", "music-roots"] as const,
  adminRemoveMusicRoot: (userId: UserId, id: string) => ["admin", "remove-music-root", userId, id] as const,
  adminRescanStatus: ["admin", "rescan-status"] as const,
  adminInvites: ["admin", "invites"] as const,
  adminTidalStatus: ["admin", "tidal-status"] as const,
  adminTidalAutoDownload: ["admin", "tidal-auto-download"] as const,

  // ---- replay ----
  /** Keyed on `replayRequest(period).cacheKey`: the period and the days it
   *  covers, so a rolling period's persisted answer can't outlive its window. */
  replay: (cacheKey: string) => ["replay", cacheKey] as const,

  // ---- home ----
  /** Root of the home screen's library-derived sections. */
  homeRoot: ["home"] as const,
  /** Daily "Rediscover" album sample on the home screen, seeded by date. */
  homeRediscover: (seed: string) => ["home", "rediscover", seed] as const,
} as const;

// React Query ignores repeated invalidations of a stale query. Track edits
// separately, including when a cold Siri read has no query to invalidate.
const playlistEdits = new WeakMap<QueryClient, Map<string, symbol>>();

export function watchPlaylistEdits(client: QueryClient, key: QueryKey) {
  let edits = playlistEdits.get(client);
  if (!edits) {
    edits = new Map();
    playlistEdits.set(client, edits);
  }
  const hash = hashKey(key);
  const revision = edits.get(hash);
  return () => playlistEdits.get(client) !== edits || edits.get(hash) !== revision;
}

export function invalidatePlaylistTracks(client: QueryClient, queryKey: ReturnType<typeof qk.playlistTracks>) {
  playlistEdits.get(client)?.set(hashKey(queryKey), Symbol());
  return client.invalidateQueries({ queryKey });
}

/**
 * Invalidate every query affected by a library content change — uploads, track
 * deletes, metadata edits, album edits, and admin rescans. This is the single
 * definition of "the library changed": the browse lists plus all user-scoped
 * queries (detail screens, favorites, recent, playlists). The root layout
 * subscribes to {@link libraryChanged} and calls this, so mutation sites only
 * need to `emit()` rather than remember the full invalidation set themselves.
 */
export function invalidateLibrary(queryClient: QueryClient, change?: LibraryChange): void {
  // Every playlist read observes the change, except for cover-only edits.
  if (change?.kind !== "album-cover") playlistEdits.delete(queryClient);
  if (change) {
    // The edit screen has already written the authoritative album. Exclude
    // unrelated detail pages, history and account administration queries.
    const coverOnly = change.kind === "album-cover";
    void queryClient.invalidateQueries({
      predicate: ({ queryKey: [root, , kind, id], state }) => {
        if (root === "albums" || root === "home") return true;
        if (root !== "user") return !coverOnly && (root === "tracks" || root === "artists");
        if (kind === "album" || kind === "tidal-album") return false;
        if (kind === "album-tracks") return id === change.id;
        if (coverOnly && kind === "track") {
          return (state.data as TrackDetail | undefined)?.album_id === change.id;
        }
        if (kind === "carplay-albums" || kind === "artist") return true;
        return !coverOnly && ["search", "track", "artist-tracks", "artist-release-preview", "recent", "playlist-tracks",
          "favorites", "favorite-summary"].includes(String(kind));
      },
    });
    return;
  }
  void queryClient.invalidateQueries({ queryKey: qk.tracksList() });
  void queryClient.invalidateQueries({ queryKey: qk.albumsList() });
  void queryClient.invalidateQueries({ queryKey: qk.artistsList() });
  void queryClient.invalidateQueries({ queryKey: qk.userRoot });
  void queryClient.invalidateQueries({ queryKey: qk.homeRoot });
}
