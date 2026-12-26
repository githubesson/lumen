import {
  ApiError,
  buildQuery,
  fetchAndRead,
  fetchPage,
  readJson,
  request,
  requestVoid,
  untilAborted,
  watchSession,
} from "./api-transport";
import type { PageParams, RequestOptions, SearchOffsets } from "./api-transport";
import type { ArtistRelease } from "./artist-releases";
import { markAlbumCoverChanged, type LyricsResult, type ReplayBucket, type ReplayData } from "./api-media";
import type {
  AdminUser,
  ApiKey,
  CreatedApiKey,
  Invite,
  InviteCheck,
  LastFMConnectResponse,
  LastFMStatus,
  Me,
  Role,
} from "./api-auth-types";
import {
  apiTrackerPinPathID,
  artistGridPinPathID,
  filenPinPathID,
  normalizeArtistGridPin,
  waitForLastFMAuthorization,
  waitForTidalAuthorization,
  type RawArtistGridPin,
} from "./api-integration-helpers";

export {
  ApiError,
  getBaseUrl,
  isApiOrigin,
  setBaseUrl,
  setFormFetch,
  setOfflineCheck,
  setUnauthorizedHandler,
  watchSession,
} from "./api-transport";
export * from "./api-media";
export { isValidPinID } from "./api-integration-helpers";
export type * from "./api-auth-types";

/**
 * Narrow an unknown thrown value to a user-facing message. Surfaces the
 * server's message for ApiError; otherwise returns the caller's fallback so
 * raw network/parse errors don't leak into the UI. Centralizes the
 * `err instanceof ApiError ? err.message : fallback` idiom used everywhere.
 * A failure with no body and no status text (HTTP/2, React Native's XHR)
 * has an empty message, and gets the fallback too.
 */
export function errorMessage(err: unknown, fallback: string): string {
  return err instanceof ApiError && err.message ? err.message : fallback;
}

export type AnalysisAction = "sample" | "enable" | "pause" | "retry";

export interface AnalysisStatus {
  ffmpeg: boolean;
  mode: "off" | "sample" | "running" | "paused";
  total: number;
  completed: number;
  failed: number;
  concurrency?: number;
  sample_limit: number;
  sample_left: number;
  estimate_seconds: number;
}

export type TrackSource = "local" | "tidal";
export type SearchType = "all" | "track" | "album" | "artist";
export const SEARCH_TYPE_OPTIONS: { value: SearchType; label: string }[] = [
  { value: "all", label: "All" },
  { value: "track", label: "Songs" },
  { value: "album", label: "Albums" },
  { value: "artist", label: "Artists" },
];
export function isSearchType(value: string | null): value is SearchType {
  return SEARCH_TYPE_OPTIONS.some((option) => option.value === value);
}
/** How long typing pauses before a search box fires its query. */
export const SEARCH_DEBOUNCE_MS = 250;
/**
 * The same pause for asking TIDAL, which is slower and rate-limits: long
 * enough that steady typing doesn't send it a search per letter.
 */
export const TIDAL_SEARCH_DEBOUNCE_MS = 350;
let typedAt = 0;
/** Search boxes call this on every edit: `searchLocalFirst` asks TIDAL once they stop. */
export function searchTyped(): void {
  typedAt = Date.now();
}
/** Milliseconds until typing has paused for long enough to ask TIDAL. */
function typingLeft(): number {
  const since = Date.now() - typedAt;
  // Below zero the clock was set back: don't wait for it to catch up.
  return since < 0 ? 0 : TIDAL_SEARCH_DEBOUNCE_MS - since;
}
/**
 * Warnings to show for a search after another page lands: the ones already
 * shown plus the new page's, each once. Pass no `previous` for a first page.
 */
export function mergeSearchWarnings(
  previous: readonly string[] | null | undefined,
  next: readonly string[] | null | undefined,
): string[] {
  return [...new Set([...(previous ?? []), ...(next ?? [])].filter(Boolean))];
}
export type { SearchStream, SearchOffsets } from "./api-transport";

export type SearchParams = PageParams & {
  type?: SearchType;
  sources?: TrackSource[];
};

/** A page of mixed search results. */
export type SearchPage = Page<SearchResult> & {
  warnings?: string[];
  /** Lacks TIDAL's results: they're still on their way, or never made it here. */
  partial?: boolean;
};

function searchPage(result: LocalFirstResponse, offset = 0): SearchPage {
  const items: SearchResult[] = [
    ...(result.artists ?? []).map((item): SearchResult => ({ type: "artist", item })),
    ...(result.albums ?? []).map((item): SearchResult => ({ type: "album", item })),
    ...(result.tracks ?? []).map((item): SearchResult => ({ type: "track", item })),
  ];
  return {
    items,
    total: offset + items.length,
    nextOffsets: result.next_offsets ?? {},
    warnings: result.warnings,
    partial: result.partial,
  };
}

// Whether the server last said it can search TIDAL; false until a search has
// answered. While false, a search hears the library's answer before it asks.
let serverHasTidal = false;
// What servers that don't report `tidal` answer an explicit TIDAL search with
// when they have none. A search that never named a source isn't told.
const TIDAL_NOT_CONFIGURED = "TIDAL is not configured.";

/**
 * Percent-encode a value destined for a URL *path* segment.
 *
 * Track ids went through this while album, playlist, invite, collaborator and
 * position ids were raw-interpolated. `pathID` is the one helper; `trackPathID`
 * remains as its original name.
 */
function pathID(value: string | number): string {
  return encodeURIComponent(String(value));
}

const trackPathID = pathID;

/** A read sent with the ETag of the last one, if there was one. */
const readIfChanged = <T>(
  path: string,
  etag: string | undefined,
  options: RequestOptions,
): Promise<IfChanged<T>> =>
  fetchAndRead(
    path,
    { ...options, headers: etag ? { "If-None-Match": etag } : {} },
    { allowNotModified: true },
    async (response) => {
      const nextEtag = response.headers.get("ETag") ?? undefined;
      if (response.status === 304) return { etag: nextEtag ?? etag, data: null };
      return { etag: nextEtag, data: await readJson<T>(response) };
    },
  );

// A proxy must never turn a count vector into a typed whole-list read.
function fullPlaylist(data: PlaylistTracks): PlaylistTracks {
  if (!Array.isArray(data?.tracks) || "counts" in data) throw new ApiError(200, "Invalid playlist response.");
  return data;
}

/** An edit to a list, and what the server confirms about it. */
const sendEdit = async <T extends ListReceipt>(path: string, method: string): Promise<T | void> => {
  let made = false;
  try {
    return await fetchAndRead(path, { method }, {}, (response) => {
      made = true;
      return response.status === 200 ? readJson<T>(response) : undefined;
    });
  } catch (error) {
    // Once the server has accepted the edit, a receipt that's broken or that
    // stalls past the deadline mustn't look like a failure: whoever tries a
    // removal again would remove the entry that moved up.
    if (!made) throw error;
  }
};

export const api = {
  login: (username: string, password: string) =>
    request<Me>("/api/auth/login", {
      method: "POST",
      body: JSON.stringify({ username, password }),
    }, { notifyUnauthorized: false }),
  logout: () => requestVoid("/api/auth/logout", { method: "POST" }, { notifyUnauthorized: false }),
  // AuthProvider applies its refresh generation check before treating /me's 401
  // as a logout. An older pre-registration request must not clear a new session.
  me: () =>
    request<Me>("/api/auth/me", {}, { notifyUnauthorized: false }),
  register: (token: string, username: string, password: string) =>
    request<Me>("/api/auth/register", {
      method: "POST",
      body: JSON.stringify({ token, username, password }),
    }),
  checkInvite: (token: string) =>
    request<InviteCheck>(`/api/auth/invite?token=${encodeURIComponent(token)}`),
  // A wrong current password is also a 401 ("invalid credentials"); only a
  // missing session should sign the user out.
  resetPassword: (current_password: string, new_password: string) =>
    requestVoid("/api/auth/reset-password", {
      method: "POST",
      body: JSON.stringify({ current_password, new_password }),
    }, { notifyUnauthorized: (body) => body !== "invalid credentials" }),

  // The server refuses these to API keys; only a signed-in app manages them.
  listApiKeys: (options: RequestOptions = {}) =>
    request<ApiKey[]>("/api/auth/api-keys", options),
  /** `expires_in_days` 0 or absent: the key lasts until it's revoked. */
  createApiKey: (input: { name: string; expires_in_days?: number }) =>
    request<CreatedApiKey>("/api/auth/api-keys", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  deleteApiKey: (id: string) =>
    requestVoid(`/api/auth/api-keys/${pathID(id)}`, { method: "DELETE" }),

  analysisStatus: (options: RequestOptions = {}) =>
    request<AnalysisStatus>("/api/admin/analysis", options),
  controlAnalysis: (action: AnalysisAction) =>
    requestVoid("/api/admin/analysis", {
      method: "POST",
      body: JSON.stringify({ action }),
    }),

  listAdminUsers: (options: RequestOptions = {}) =>
    request<AdminUser[]>("/api/admin/users", options),
  disableUser: (id: string) =>
    requestVoid(`/api/admin/users/${pathID(id)}/disable`, { method: "POST" }),
  enableUser: (id: string) =>
    requestVoid(`/api/admin/users/${pathID(id)}/enable`, { method: "POST" }),
  userDeparturePreview: (id: string, options: RequestOptions = {}) =>
    request<UserDeparturePreview>(
      `/api/admin/users/${pathID(id)}/departure-preview`,
      options,
    ),
  /**
   * Every playlist the user owns needs a disposition; a 409 (carrying a fresh
   * preview) means one was missing, e.g. a playlist created meanwhile.
   */
  deleteUser: (id: string, dispositions: PlaylistDisposition[]) =>
    requestVoid(`/api/admin/users/${pathID(id)}`, {
      method: "DELETE",
      body: JSON.stringify({ playlist_dispositions: dispositions }),
    }),

  listInvites: (options: RequestOptions = {}) =>
    request<Invite[]>("/api/admin/invites", options),
  createInvite: (input: {
    target_role?: Role;
    max_uses?: number;
    expires_at?: string;
  }) =>
    request<Invite>("/api/admin/invites", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  revokeInvite: (id: string) =>
    requestVoid(`/api/admin/invites/${pathID(id)}`, { method: "DELETE" }),

  listMusicRoots: (options: RequestOptions = {}) =>
    request<MusicRoot[]>("/api/admin/library/roots", options),
  /**
   * Walks every folder on disk; the server allows 5 minutes for a cold walk of
   * a big library, so the client waits a little longer than that.
   */
  musicRootUsage: (opts: { refresh?: boolean } = {}, options: RequestOptions = {}) =>
    request<MusicRootUsage>(
      `/api/admin/library/roots/usage${opts.refresh ? "?refresh=1" : ""}`,
      options,
      { timeoutMs: 5 * 60_000 + 15_000 },
    ),
  addMusicRoot: (input: { path: string; label?: string }) =>
    request<MusicRoot>("/api/admin/library/roots", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  setMusicRootEnabled: (id: string, enabled: boolean) =>
    request<MusicRoot>(`/api/admin/library/roots/${pathID(id)}`, {
      method: "PATCH",
      body: JSON.stringify({ enabled }),
    }),
  deleteMusicRoot: (id: string, opts: { purge?: boolean } = {}) => {
    const qs = opts.purge === false ? "?purge=false" : "";
    return request<{ deleted_tracks: number }>(
      `/api/admin/library/roots/${pathID(id)}${qs}`,
      { method: "DELETE" },
    );
  },

  listIngestErrors: (options: RequestOptions = {}) =>
    request<IngestErrors>("/api/admin/library/errors", options),

  startRescan: () =>
    requestVoid("/api/admin/library/rescan", { method: "POST" }),
  rescanStatus: (options: RequestOptions = {}) =>
    request<RescanStatus>("/api/admin/library/rescan", options),

  listArtistGridPins: async () =>
    (await request<RawArtistGridPin[]>("/api/admin/library/artistgrid/pins")).map(
      normalizeArtistGridPin,
    ),
  createArtistGridPin: async (input: ArtistGridPinCreate) =>
    normalizeArtistGridPin(
      await request<RawArtistGridPin>("/api/admin/library/artistgrid/pins", {
        method: "POST",
        body: JSON.stringify(input),
      }),
    ),
  updateArtistGridPin: async (id: string, input: ArtistGridPinPatch) =>
    normalizeArtistGridPin(
      await request<RawArtistGridPin>(
        `/api/admin/library/artistgrid/pins/${artistGridPinPathID(id)}`,
        {
          method: "PATCH",
          body: JSON.stringify(input),
        },
      ),
    ),
  deleteArtistGridPin: (id: string) =>
    requestVoid(
      `/api/admin/library/artistgrid/pins/${artistGridPinPathID(id)}`,
      { method: "DELETE" },
    ),
  scanArtistGridPin: (id: string) =>
    requestVoid(
      `/api/admin/library/artistgrid/pins/${artistGridPinPathID(id)}/scan`,
      { method: "POST" },
    ),
  listArtistGridDownloads: (id: string, limit = 50) => {
    const safeLimit = Math.max(1, Math.min(500, Math.trunc(limit) || 50));
    return request<ArtistGridDownload[]>(
      `/api/admin/library/artistgrid/pins/${artistGridPinPathID(id)}/downloads?limit=${safeLimit}`,
    );
  },
  listFilenPins: () => request<FilenPin[]>("/api/admin/library/filen/pins"),
  createFilenPin: (input: FilenPinCreate) =>
    request<FilenPin>("/api/admin/library/filen/pins", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  updateFilenPin: (id: string, input: FilenPinPatch) =>
    request<FilenPin>(`/api/admin/library/filen/pins/${filenPinPathID(id)}`, {
      method: "PATCH",
      body: JSON.stringify(input),
    }),
  deleteFilenPin: (id: string) =>
    requestVoid(`/api/admin/library/filen/pins/${filenPinPathID(id)}`, {
      method: "DELETE",
    }),
  scanFilenPin: (id: string) =>
    requestVoid(`/api/admin/library/filen/pins/${filenPinPathID(id)}/scan`, {
      method: "POST",
    }),
  listFilenDownloads: (id: string, limit = 50) => {
    const safeLimit = Math.max(1, Math.min(500, Math.trunc(limit) || 50));
    return request<FilenDownload[]>(
      `/api/admin/library/filen/pins/${filenPinPathID(id)}/downloads?limit=${safeLimit}`,
    );
  },
  listAPITrackerPins: () =>
    request<APITrackerPin[]>("/api/admin/library/api-trackers/pins"),
  createAPITrackerPin: (input: APITrackerPinCreate) =>
    request<APITrackerPin>("/api/admin/library/api-trackers/pins", {
      method: "POST",
      body: JSON.stringify(input),
    }),
  updateAPITrackerPin: (id: string, input: APITrackerPinPatch) =>
    request<APITrackerPin>(
      `/api/admin/library/api-trackers/pins/${apiTrackerPinPathID(id)}`,
      {
        method: "PATCH",
        body: JSON.stringify(input),
      },
    ),
  deleteAPITrackerPin: (id: string) =>
    requestVoid(
      `/api/admin/library/api-trackers/pins/${apiTrackerPinPathID(id)}`,
      { method: "DELETE" },
    ),
  scanAPITrackerPin: (id: string) =>
    requestVoid(
      `/api/admin/library/api-trackers/pins/${apiTrackerPinPathID(id)}/scan`,
      { method: "POST" },
    ),
  listAPITrackerDownloads: (id: string, limit = 50) => {
    const safeLimit = Math.max(1, Math.min(500, Math.trunc(limit) || 50));
    return request<APITrackerDownload[]>(
      `/api/admin/library/api-trackers/pins/${apiTrackerPinPathID(id)}/downloads?limit=${safeLimit}`,
    );
  },

  listTracks: (params: PageParams = {}) =>
    request<TrackListItem[]>(
      `/api/tracks${buildQuery({ limit: params.limit, offset: params.offset, q: params.q, sort: params.sort })}`,
      { signal: params.signal },
    ),
  listTracksPage: (params: PageParams = {}) =>
    fetchPage<TrackListItem>("/api/tracks", params),
  search: (params: SearchParams = {}) => {
    const query = buildQuery({
      limit: params.limit,
      offset: params.offset,
      q: params.q,
      type: params.type ?? "all",
      sources: params.sources?.join(","),
      ...Object.fromEntries(Object.entries(params.searchOffsets ?? {}).map(([key, value]) => [`${key}_offset`, value])),
    });
    // buildQuery omits empty strings; streams= explicitly means exhausted.
    const streams = params.searchOffsets === undefined ? "" : `&streams=${encodeURIComponent(Object.keys(params.searchOffsets).join(","))}`;
    return request<SearchResponse>(`/api/search${query}${streams}`, { signal: params.signal });
  },
  /**
   * The first page of `search`, without the library's results waiting for
   * TIDAL's: `onLocal` gets them once they are in, unless there are none, and
   * the promise resolves with the same lists in the same order as `search`.
   * TIDAL failing adds a warning; the library failing rejects. TIDAL is asked
   * once typing has paused (see `searchTyped`).
   */
  searchLocalFirst: async (
    params: Omit<SearchParams, "sources" | "offset" | "searchOffsets">,
    onLocal: (local: LocalFirstResponse) => void,
  ): Promise<LocalFirstResponse> => {
    const abandoned = new AbortController();
    const localSearch = api.search({ ...params, sources: ["local"] }).then((result) => {
      serverHasTidal = result.tidal !== false;
      return result;
    });
    const askTidal = async (): Promise<Partial<LocalFirstResponse>> => {
      while (!abandoned.signal.aborted && typingLeft() > 0) {
        await new Promise((resolve) => setTimeout(resolve, typingLeft()));
      }
      if (!serverHasTidal) await localSearch;
      if (!serverHasTidal || abandoned.signal.aborted) return {};
      return api.search({ ...params, sources: ["tidal"], signal: abandoned.signal });
    };
    const tidalSearch = askTidal().catch((): Partial<LocalFirstResponse> => ({
      warnings: ["TIDAL search is unavailable. Try again later."],
      partial: true,
    }));
    try {
      const local = await localSearch;
      if (local.tidal === false) return local;
      if (local.tracks?.length || local.albums?.length || local.artists?.length) onLocal({ ...local, partial: true });
      const tidal = await (params.signal ? untilAborted(params.signal, tidalSearch) : tidalSearch);
      return {
        tracks: [...(local.tracks ?? []), ...(tidal.tracks ?? [])],
        albums: [...(local.albums ?? []), ...(tidal.albums ?? [])],
        artists: [...(local.artists ?? []), ...(tidal.artists ?? [])],
        sources: [...(local.sources ?? []), ...(tidal.sources ?? [])],
        next_offsets: { ...local.next_offsets, ...tidal.next_offsets },
        warnings: mergeSearchWarnings(local.warnings, tidal.warnings).filter((warning) => warning !== TIDAL_NOT_CONFIGURED),
        partial: tidal.partial,
      };
    } finally {
      // The library failed or the caller has gone: nobody is left to show
      // TIDAL's results to.
      abandoned.abort();
    }
  },
  /**
   * With `onLocal`, a first page from every source brings the library's
   * results ahead of TIDAL's (see `searchLocalFirst`); others come whole.
   */
  searchPage: async (
    { onLocal, ...params }: SearchParams & { onLocal?: (page: SearchPage) => void } = {},
  ): Promise<SearchPage> => {
    const limited = { ...params, limit: Math.min(params.limit ?? 25, 50) };
    const result = onLocal && params.searchOffsets === undefined && params.sources === undefined
      ? await api.searchLocalFirst(limited, (local) => onLocal({ ...searchPage(local), nextOffsets: {} }))
      : await api.search(limited);
    return searchPage(result, params.offset);
  },
  // Song-only callers (playlist pickers, Siri, etc.) never receive other types.
  searchTracks: (params: Omit<SearchParams, "type"> = {}) => {
    const searchOffsets = params.searchOffsets === undefined ? undefined : Object.fromEntries(
      Object.entries(params.searchOffsets).filter(([key]) => key === "local" || key === "tidal"),
    );
    const sources = searchOffsets === undefined ? params.sources : Object.keys(searchOffsets).filter(
      (key): key is TrackSource => key === "local" || key === "tidal",
    );
    return api.search({ ...params, type: "track", searchOffsets, sources });
  },
  getTidalReleases: (id: string, options: RequestOptions = {}) =>
    request<Pick<TidalArtist, "albums">>(`/api/tidal/artists/${pathID(id)}?releases=1`, options),
  getTidalArtist: (id: string, options: RequestOptions = {}) =>
    request<TidalArtist>(`/api/tidal/artists/${pathID(id)}`, options),
  /** TIDAL can be slow; past 10 s the info view shows what the server stores. */
  getTidalTrack: (id: string, options: RequestOptions = {}) =>
    request<TidalTrackInfo>(`/api/tidal/tracks/${pathID(id)}`, options, {
      timeoutMs: 10_000,
    }),

  listAlbumsPage: (params: PageParams = {}) =>
    fetchPage<Album>("/api/albums", params),
  getAlbum: (id: string, options: RequestOptions = {}) =>
    request<Album>(`/api/albums/${pathID(id)}`, options),
  listAlbumTracks: (id: string, options: RequestOptions = {}) =>
    request<TrackListItem[]>(`/api/albums/${pathID(id)}/tracks`, options),
  getTidalAlbum: (id: string, options: RequestOptions = {}) =>
    request<TidalAlbum>(`/api/tidal/albums/${encodeURIComponent(id)}`, options),

  listArtistsPage: (params: PageParams = {}) =>
    fetchPage<Artist>("/api/artists", params),
  getArtist: (id: string, options: RequestOptions = {}) =>
    request<Artist>(`/api/artists/${pathID(id)}`, options),
  listArtistTracks: (id: string, options: RequestOptions = {}) =>
    request<TrackListItem[]>(`/api/artists/${pathID(id)}/tracks`, options),
  // Servers predating release_preview ignore it and return the full track list.
  getArtistReleasePreview: (id: string, options: RequestOptions = {}) =>
    request<{ releases: ArtistRelease[] } | TrackListItem[]>(
      `/api/artists/${pathID(id)}/tracks?release_preview=1`, options,
    ),
  getTrack: (id: string, options: RequestOptions = {}) =>
    request<TrackDetail>(`/api/tracks/${trackPathID(id)}`, options),
  updateTrack: (id: string, patch: TrackPatch, options: RequestOptions = {}) =>
    request<TrackDetail>(`/api/tracks/${trackPathID(id)}`, {
      method: "PATCH",
      body: JSON.stringify(patch),
      ...options,
    }),
  // Delete a track from the caller's personal library. Owner-scoped on the
  // server: only the user's own personal uploads can be removed (others 404).
  deleteTrack: (id: string) =>
    requestVoid(`/api/tracks/${trackPathID(id)}`, { method: "DELETE" }),
  // Remove a global (shared-library) track. Admin-only on the server: it
  // hard-deletes the track and unlinks its file(s) from disk so a rescan
  // won't re-add it. Personal uploads aren't global and 404 here — use
  // `deleteTrack` for those.
  deleteGlobalTrack: (id: string) =>
    requestVoid(`/api/admin/tracks/${trackPathID(id)}`, { method: "DELETE" }),
  // Admin-only: link another library track with this one as a file of the
  // same song. Answers with the group's shown track, which may be the other.
  linkTrack: (id: string, otherId: string) =>
    request<TrackDetail>(`/api/admin/tracks/${trackPathID(id)}/links`, {
      method: "POST",
      body: JSON.stringify({ track_id: otherId }),
    }),
  // Admin-only: take a track out of its linked group. Answers with the
  // group's shown track afterwards.
  unlinkTrack: (id: string) =>
    request<TrackDetail>(`/api/admin/tracks/${trackPathID(id)}/links`, { method: "DELETE" }),
  updateAlbum: (id: string, patch: AlbumPatch) =>
    request<Album>(`/api/albums/${pathID(id)}`, {
      method: "PATCH",
      body: JSON.stringify(patch),
    }),
  // Replace an album's cover art. `file` is a browser File (web) or the
  // RN-style { uri, name, type } part React Native's FormData accepts.
  // Admin-only on the server; returns the updated album.
  setAlbumCover: async (id: string, file: CoverUploadFile, options: RequestOptions = {}) => {
    const fd = new FormData();
    fd.append("file", file as unknown as Blob);
    const album = await request<Album>(`/api/albums/${pathID(id)}/cover`, { method: "PUT", body: fd, ...options });
    markAlbumCoverChanged(id);
    return album;
  },
  // The uploader's own cover for their personal track (on its album, seen
  // only by them). The track needs an album; returns the updated track.
  setTrackCover: async (id: string, file: CoverUploadFile, options: RequestOptions = {}) => {
    const fd = new FormData();
    fd.append("file", file as unknown as Blob);
    const track = await request<TrackDetail>(`/api/tracks/${trackPathID(id)}/cover`, { method: "PUT", body: fd, ...options });
    if (track.album_id) markAlbumCoverChanged(track.album_id);
    return track;
  },
  // Clear an album's cover art, reverting it to the placeholder. Admin only.
  removeAlbumCover: async (id: string) => {
    const album = await request<Album>(`/api/albums/${pathID(id)}/cover`, { method: "DELETE" });
    markAlbumCoverChanged(id);
    return album;
  },
  recordPlay: (id: string, completion: number) =>
    requestVoid(`/api/tracks/${trackPathID(id)}/play`, {
      method: "POST",
      body: JSON.stringify({ completion }),
    }),
  scrobbleTrack: (id: string, startedAt: number, listenedSeconds: number) =>
    requestVoid(`/api/tracks/${trackPathID(id)}/scrobble`, {
      method: "POST",
      body: JSON.stringify({
        started_at: startedAt,
        listened_seconds: listenedSeconds,
      }),
    }),
  updateNowPlaying: (id: string) =>
    requestVoid(`/api/tracks/${trackPathID(id)}/now-playing`, {
      method: "POST",
    }),
  getLastFMStatus: () => request<LastFMStatus>("/api/integrations/lastfm"),
  connectLastFM: () =>
    request<LastFMConnectResponse>("/api/integrations/lastfm/connect", {
      method: "POST",
    }),
  waitForLastFMAuthorization,
  disconnectLastFM: () =>
    requestVoid("/api/integrations/lastfm", { method: "DELETE" }),
  upsertPlaybackActivity: (input: PlaybackActivityInput) =>
    request<PlaybackActivity>("/api/activity", {
      method: "PUT",
      body: JSON.stringify(input),
    }),
  clearPlaybackActivity: (deviceId: string) =>
    requestVoid(`/api/activity/${encodeURIComponent(deviceId)}`, {
      method: "DELETE",
    }),

  // Files are browser `File`s or React Native `{ uri, name, type }` parts.
  // `append`, not `set`: React Native's FormData has no `set`.
  uploadMusic: (files: CoverUploadFile[], scope: "personal" | "global", options: RequestOptions = {}) => {
    const fd = new FormData();
    fd.append("scope", scope);
    for (const f of files) fd.append("files", f as unknown as Blob);
    return request<UploadResult[]>("/api/library/upload", {
      method: "POST",
      body: fd,
      ...options,
    });
  },

  /** With `edit`, resolves to a receipt if the edited copy is now the server's list. */
  favorite: (id: string, edit?: FavoriteEdit) =>
    sendEdit<FavoriteReceipt>(`/api/tracks/${trackPathID(id)}/favorite${buildQuery({ ...edit })}`, "POST"),
  unfavorite: (id: string, edit?: FavoriteEdit) =>
    sendEdit<FavoriteReceipt>(`/api/tracks/${trackPathID(id)}/favorite${buildQuery({ ...edit })}`, "DELETE"),
  favoriteSummary: (seed: string, options: RequestOptions = {}) =>
    request<{ ids: string[]; tracks: TrackListItem[] }>(
      `/api/favorites/summary${buildQuery({ seed })}`, options,
    ),
  /** One page of favorites, most recent first. The server sends at most 500. */
  listFavoritesPage: (limit: number, offset: number, options: RequestOptions = {}) =>
    request<TrackListItem[]>(`/api/favorites${buildQuery({ limit, offset })}`, options),
  listFavorites: async (options: RequestOptions = {}) => {
    const tracks: TrackListItem[] = [];
    // The server's largest page; fewer round trips for long lists.
    const limit = 500;
    for (let offset = 0; ; offset += limit) {
      const page = await api.listFavoritesPage(limit, offset, options);
      tracks.push(...page);
      if (page.length < limit) return tracks;
    }
  },
  /** `favoriteSummary`, unless it's still what `etag` came with. */
  favoriteSummaryIfChanged: (seed: string, etag?: string, options: RequestOptions = {}) =>
    readIfChanged<{ ids: string[]; tracks: TrackListItem[] }>(
      `/api/favorites/summary${buildQuery({ seed })}`, etag, options,
    ),
  /** `listFavorites` as one answer, unless it's still what `etag` came with. */
  listFavoritesIfChanged: async (
    etag?: string,
    options: RequestOptions = {},
  ): Promise<IfChanged<TrackListItem[]>> => {
    const sessionEnded = watchSession();
    const all = await readIfChanged<TrackListItem[]>("/api/favorites?limit=all", etag, options)
      .catch((error: Error) => {
        if (error.name === "AbortError" && !options.signal?.aborted && !sessionEnded()) return null;
        throw error;
      });
    // Servers from before `limit=all` answer it with their default page of
    // 200, and no ETag.
    if (all && (all.etag || !all.data || all.data.length < 200)) return all;
    // Those, and connections too slow for a long list to beat the deadline,
    // get it page by page.
    return { data: await api.listFavorites(options) };
  },
  getDiscovery: (options: RequestOptions = {}) =>
    request<DiscoveryHome>("/api/discovery", options),
  checkReleases: (options: RequestOptions = {}) =>
    request<ReleaseCheck>("/api/discovery/releases", options),
  getSongRadio: (seed: string, page = 0, { station, ...options }: RequestOptions & { station?: string } = {}) => {
    const cursor = station ? `&station=${encodeURIComponent(station)}` : "";
    return request<DiscoveryMix>(`/api/discovery/radio?seed=${encodeURIComponent(seed)}&page=${page}${cursor}`, options);
  },

  listRecent: (limit = 100, options: RequestOptions = {}) =>
    request<TrackListItem[]>(`/api/recent?limit=${limit}`, options),

  getReplay: (
    params: { from?: string; to?: string; bucket?: ReplayBucket } = {},
    options: RequestOptions = {},
  ) =>
    request<ReplayData>(
      `/api/stats/replay${buildQuery({ from: params.from, to: params.to, bucket: params.bucket })}`,
      options,
    ),
  generateReplayPlaylist: (input: {
    from?: string;
    to?: string;
    name: string;
    limit?: number;
  }) =>
    request<Playlist>(`/api/stats/replay/playlist`, {
      method: "POST",
      body: JSON.stringify(input),
    }),
  /**
   * Fetches the Replay top-songs share card as a 1080×1920 PNG, read in full
   * under the request deadline; callers hand the bytes to the platform share
   * sheet or a download.
   */
  getReplayImage: (
    params: { from?: string; to?: string; title?: string } = {},
    options: RequestOptions = {},
  ): Promise<ArrayBuffer> =>
    fetchAndRead(
      `/api/stats/replay/image${buildQuery({ from: params.from, to: params.to, title: params.title })}`,
      { ...options, headers: { Accept: "image/png" } },
      // Rendering and then downloading a large PNG gets a longer deadline.
      { timeoutMs: 60_000 },
      (response) => response.arrayBuffer(),
    ),

  /**
   * Every playlist the user owns or collaborates on. With `trackId`, each
   * also says whether it already holds that track (`contains_track`); an
   * older server ignores it and leaves the field out.
   */
  listPlaylists: (options: RequestOptions & { trackId?: string } = {}) =>
    request<Playlist[]>(`/api/playlists${buildQuery({ track_id: options.trackId })}`, {
      signal: options.signal,
    }),
  getPlaylist: (id: string, options: RequestOptions = {}) =>
    request<Playlist>(`/api/playlists/${pathID(id)}`, options),
  startPlaylistImport: (url: string, tidal: boolean) =>
    request<PlaylistImportStatus>("/api/playlist-imports", {
      method: "POST",
      body: JSON.stringify({ url, tidal }),
    }),
  playlistImportStatus: (id: string, options: RequestOptions = {}) =>
    request<PlaylistImportStatus>(`/api/playlist-imports/${pathID(id)}`, options),
  keepPlaylistImportAlive: (id: string) =>
    requestVoid(`/api/playlist-imports/${pathID(id)}/keep-alive`, { method: "POST" }),
  cancelPlaylistImport: (id: string) =>
    requestVoid(`/api/playlist-imports/${pathID(id)}`, { method: "DELETE" }),
  savePlaylistImport: (id: string, name: string, trackIds: string[], positions: number[]) =>
    request<Playlist>(
      `/api/playlist-imports/${pathID(id)}`,
      { method: "POST", body: JSON.stringify({ name, track_ids: trackIds, positions }) },
      { timeoutMs: 125_000 },
    ),
  createPlaylist: (input: {
    name: string;
    description?: string;
    visibility?: "private" | "collaborative";
  }) =>
    request<Playlist>(`/api/playlists`, {
      method: "POST",
      body: JSON.stringify(input),
    }),
  updatePlaylist: (
    id: string,
    input: { name: string; description: string; visibility: "private" | "collaborative" },
  ) =>
    requestVoid(`/api/playlists/${pathID(id)}`, {
      method: "PATCH",
      body: JSON.stringify(input),
    }),
  deletePlaylist: (id: string) =>
    requestVoid(`/api/playlists/${pathID(id)}`, { method: "DELETE" }),
  /** Admin-only: save the playlist's TIDAL tracks into the server library. */
  // Give a playlist its own cover (see `setAlbumCover` for `file`). Owner
  // only; returns the updated playlist.
  setPlaylistCover: (id: string, file: CoverUploadFile) => {
    const fd = new FormData();
    fd.append("file", file as unknown as Blob);
    return request<Playlist>(`/api/playlists/${pathID(id)}/cover`, { method: "PUT", body: fd });
  },
  // Go back to the first track's art. Owner only.
  removePlaylistCover: (id: string) =>
    request<Playlist>(`/api/playlists/${pathID(id)}/cover`, { method: "DELETE" }),

  setPlaylistTidalAutoDownload: (id: string, enabled: boolean) =>
    requestVoid(`/api/playlists/${pathID(id)}/tidal-auto-download`, {
      method: "PUT",
      body: JSON.stringify({ enabled }),
    }),

  checkPlaylistTidalQuality: (id: string) =>
    request<TidalQualityCheck>(`/api/playlists/${pathID(id)}/tidal-auto-download/check-quality`, {
      method: "POST",
    }),

  /** Older servers ignore the preview request and return every row without a total. */
  previewPlaylistTracks: (id: string, limit: number, options: RequestOptions = {}) =>
    request<{ tracks: PlaylistTrackEntry[]; total?: number }>(
      `/api/playlists/${pathID(id)}/tracks${buildQuery({ preview: 1, limit })}`, options,
    ),

  listPlaylistTracks: (id: string, options: RequestOptions = {}) =>
    request<PlaylistTracks>(`/api/playlists/${pathID(id)}/tracks`, options).then(fullPlaylist),
  /**
   * `listPlaylistTracks`, sent with the ETag of the last read so an unchanged
   * list costs a 304. `data` is null when nothing changed since `etag`.
   */
  listPlaylistTracksIfChanged: (
    id: string,
    etag?: string,
    options: RequestOptions = {},
  ): Promise<PlaylistTracksIfChanged> =>
    readIfChanged<PlaylistTracks>(`/api/playlists/${pathID(id)}/tracks`, etag, options).then((answer) => {
      if (answer.data !== null) fullPlaylist(answer.data);
      return answer;
    }),
  /** Only readers that can reconstruct the whole list may negotiate counts.
   * Keep these responses off the ordinary list URL, including on old servers. */
  playlistTracksUpdate: (
    id: string, userId: string, etag: string | undefined, base: string | undefined, options: RequestOptions = {},
  ): Promise<PlaylistUpdate> => fetchAndRead(
    `/api/playlists/${pathID(id)}/tracks?play_counts=1`,
    {
      ...options,
      headers: {
        "X-Lumen-Playlist-User": userId,
        ...(etag && { "If-None-Match": etag }),
        ...(etag && base && { "X-Lumen-Playlist-Base": base }),
      },
    },
    { allowNotModified: true },
    async (response) => {
      const tag = response.headers.get("ETag") ?? undefined;
      if (response.status === 304) return { data: null, etag: tag ?? etag };
      const data = await readJson<PlaylistTracks | PlaylistCounts>(response);
      if (!data || typeof data !== "object") throw new SyntaxError("Invalid playlist response.");
      return { data, etag: tag, base: response.headers.get("X-Lumen-Playlist-Base") ?? undefined };
    },
  ),
  addPlaylistTracks: (id: string, trackIds: string[]) =>
    requestVoid(`/api/playlists/${pathID(id)}/tracks`, {
      method: "POST",
      body: JSON.stringify({ track_ids: trackIds }),
    }),
  /**
   * With `base`, the ETag of the list as shown, resolves to a receipt if that
   * list without the entry is now the server's. With `track`, the entry's
   * `db_track_id`, the server answers 409 if another track is there by now;
   * older servers remove that one.
   */
  removePlaylistTrack: (id: string, position: number, shown?: { base?: string; track?: string }) =>
    sendEdit(`/api/playlists/${pathID(id)}/tracks/${pathID(position)}${buildQuery({ ...shown })}`, "DELETE"),
  reorderPlaylist: (id: string, trackIds: string[]) =>
    requestVoid(`/api/playlists/${pathID(id)}/order`, {
      method: "PUT",
      body: JSON.stringify({ track_ids: trackIds }),
    }),

  listCollaborators: (id: string, options: RequestOptions = {}) =>
    request<Collaborator[]>(`/api/playlists/${pathID(id)}/collaborators`, options),
  inviteCollaborator: (
    id: string,
    input: { username: string; role: "viewer" | "editor" },
  ) =>
    requestVoid(`/api/playlists/${pathID(id)}/collaborators`, {
      method: "POST",
      body: JSON.stringify(input),
    }),
  removeCollaborator: (id: string, userId: string) =>
    requestVoid(`/api/playlists/${pathID(id)}/collaborators/${pathID(userId)}`, {
      method: "DELETE",
    }),
  setCollaboratorRole: (id: string, userId: string, role: "viewer" | "editor") =>
    requestVoid(`/api/playlists/${pathID(id)}/collaborators/${pathID(userId)}`, {
      method: "PATCH",
      body: JSON.stringify({ role }),
    }),

  listPendingInvites: (options: RequestOptions = {}) =>
    request<PendingInvite[]>(`/api/playlists/invites`, options),
  acceptInvite: (id: string) =>
    requestVoid(`/api/playlists/invites/${pathID(id)}/accept`, { method: "POST" }),
  declineInvite: (id: string) =>
    requestVoid(`/api/playlists/invites/${pathID(id)}/decline`, { method: "POST" }),

  tidalStatus: (options: RequestOptions = {}) =>
    request<TidalStatus>("/api/admin/tidal/status", options),
  startTidalAuth: (options: RequestOptions = {}) =>
    request<TidalAuthStart>("/api/admin/tidal/auth", {
      method: "POST",
      signal: options.signal,
    }),
  waitForTidalAuthorization,
  removeTidalAccount: (accountId: string, options: RequestOptions = {}) =>
    requestVoid(`/api/admin/tidal/accounts/${pathID(accountId)}`, {
      method: "DELETE",
      signal: options.signal,
    }),
  tidalAutoDownload: (options: RequestOptions = {}) =>
    request<TidalAutoDownloadStatus>("/api/admin/tidal/auto-download", options),
  saveTidalAutoDownloadSettings: (input: { root_id?: string; subdir: string }) =>
    request<TidalAutoDownloadStatus>("/api/admin/tidal/auto-download", {
      method: "PUT",
      body: JSON.stringify(input),
    }),
  retryTidalAutoDownloads: () =>
    request<{ retried: number }>("/api/admin/tidal/auto-download/retry", {
      method: "POST",
    }),
  /** Admin: queue every track of a TIDAL release the library has no copy of. */
  downloadTidalAlbum: (id: string) =>
    request<{ queued: number; saved: number; unavailable: number }>(
      `/api/admin/tidal/albums/${pathID(id)}/download`,
      { method: "POST" },
    ),
  cancelTidalAlbumDownload: (id: string) =>
    request<{ cancelled: number }>(
      `/api/admin/tidal/albums/${pathID(id)}/download`,
      { method: "DELETE" },
    ),

  // Lyrics API (fastest valid result from the configured providers)
  getLyrics: (params: {
    track_name: string;
    artist_name?: string;
    album_name?: string;
    duration?: number;
    /** Take provisional lyrics rather than wait for a slow provider. */
    provisional?: boolean;
  }, options: RequestOptions = {}) =>
    request<LyricsResult>(
      `/api/lyrics${buildQuery({
        track_name: params.track_name,
        artist_name: params.artist_name,
        album_name: params.album_name,
        duration: params.duration,
        provisional: params.provisional ? 1 : undefined,
      })}`,
      options,
    ),
};

export interface DiscoveryMix {
  id: string;
  title: string;
  subtitle: string;
  tracks: TrackListItem[];
  next_page?: number;
  station?: string;
}

export interface ReleaseCheck {
  tracks: TrackListItem[];
  warnings: string[];
}

export interface DiscoveryHome {
  mixes: DiscoveryMix[];
  release_radar: DiscoveryMix;
}

export interface ImportSong {
  title: string;
  artist: string;
  album: string;
  duration_ms: number;
}

export type ImportMatch = ImportSong & { id: string };
export type ImportRow = ImportSong & { match?: ImportMatch; review?: boolean };
export interface PlaylistImportStatus {
  id: string;
  state: "working" | "ready" | "failed" | "saved";
  done: number;
  total: number;
  error?: string;
  preview?: { name: string; warning?: string; rows: ImportRow[] };
}

export interface TrackListItem {
  id: string;
  db_track_id?: string;
  source?: TrackSource;
  source_id?: string;
  /** Original TIDAL ID of a playlist row now backed by a local download. */
  tidal_origin?: string;
  source_album_id?: string;
  title: string;
  album_id?: string;
  album_title?: string;
  track_no?: number;
  duration_ms: number;
  artist?: string;
  aka?: string;
  favorited?: boolean;
  has_cover?: boolean;
  /** Skip this listing's thumbnail lookup. A queued copy can gain art later. */
  skip_list_cover?: boolean;
  cover_url?: string;
  /** True when the track is the current user's own personal upload — only
   *  these can be deleted via `deleteTrack`. */
  owned?: boolean;
  /** A TIDAL release entry TIDAL no longer lists and the library has no copy
   *  of. Listed for completeness; it can't be played. */
  unavailable?: boolean;
}

export interface PlaybackActivityInput {
  device_id: string;
  device_name: string;
  track_id: string;
  title: string;
  artist?: string;
  album?: string;
  album_id?: string;
  cover_url?: string;
  duration_sec?: number;
  position_sec: number;
  is_playing: boolean;
  volume?: number;
  muted?: boolean;
}

export interface PlaybackActivity extends PlaybackActivityInput {
  updated_at: string;
}

export interface SearchAlbum extends Album {
  source: TrackSource;
  source_id?: string;
  cover_url?: string;
  /**
   * TIDAL releases: what tells a release's versions apart, which TIDAL
   * lists as separate albums under one title (see `foldReleaseVersions`).
   * `version` names a variant ("Deluxe"); `dolby_atmos` marks an Atmos-only
   * release.
   */
  version?: string;
  explicit?: boolean;
  dolby_atmos?: boolean;
}
export interface SearchArtist extends Artist {
  source: TrackSource;
  source_id?: string;
  cover_url?: string;
}
/** Match the detail route's source and tolerate older remote payloads without source_id. */
export function searchEntityID(item: { id: string; source?: TrackSource; source_id?: string }): string {
  return item.source === "tidal" ? item.source_id || item.id.replace(/^tidal:/, "") : item.id;
}

export type SearchResult =
  | { type: "track"; item: TrackListItem }
  | { type: "album"; item: SearchAlbum }
  | { type: "artist"; item: SearchArtist };

export interface SearchResponse {
  albums: SearchAlbum[];
  artists: SearchArtist[];
  next_offsets?: SearchOffsets;
  tracks: TrackListItem[];
  sources: TrackSource[];
  /** Whether the server can search TIDAL; older servers don't say. */
  tidal?: boolean;
  warnings?: string[];
}

/** `partial`: see `SearchPage`. */
export interface LocalFirstResponse extends SearchResponse {
  partial?: boolean;
}

export interface TrackArtist {
  id: string;
  name: string;
  role: string;
}

/** Another copy of the track's audio whose tags lost out to the shown ones. */
export interface TrackAlias {
  file_name: string;
  title?: string;
  artist_names?: string;
  album_title?: string;
}

/**
 * A track linked with others as another file of the same song, with its own
 * tags and audio. The group shows the fullest tags (`shown`) and plays the
 * best file (`plays`).
 */
export interface TrackLinkedFile {
  id: string;
  file_name: string;
  title: string;
  artist_names?: string;
  album_title?: string;
  format?: string;
  bitrate?: number;
  bit_depth?: number;
  sample_rate?: number;
  duration_ms: number;
  file_size: number;
  shown?: boolean;
  plays?: boolean;
}

export interface TrackDetail {
  id: string;
  db_track_id?: string;
  source: TrackSource;
  source_id?: string;
  source_album_id?: string;
  title: string;
  album_id?: string;
  album_title?: string;
  track_no?: number;
  disc_no?: number;
  duration_ms: number;
  genre?: string;
  year?: number;
  composer?: string;
  comments?: string;
  format: string;
  bitrate?: number;
  bit_depth?: number;
  sample_rate?: number;
  channels?: number;
  file_size: number;
  artists: TrackArtist[];
  has_cover: boolean;
  cover_url?: string;
  favorited: boolean;
  /** The viewer's own personal upload, which they can delete (as on `TrackListItem`). Older servers leave it out. */
  owned?: boolean;
  /** A TIDAL track TIDAL dropped from its release, with no library copy: it can't play. Older servers leave it out. */
  unavailable?: boolean;
  /** The file the track plays; only on GET /api/tracks/:id for local tracks. */
  file_name?: string;
  /** Where the shown tags came from, when that's another copy's file. */
  tags_file_name?: string;
  /** The shown tags were edited on purpose rather than read from a file. */
  metadata_edited?: boolean;
  /** Other metadata versions, oldest first and capped; only on GET /api/tracks/:id. */
  aliases?: TrackAlias[];
  /** How many other versions there are in all, `aliases` being the first few. */
  alias_count?: number;
  /**
   * The tracks linked with this one as other files of the same song, its own
   * included and the shown one first; only on GET /api/tracks/:id. The audio
   * fields above then describe the file that plays.
   */
  linked?: TrackLinkedFile[];
  /** The track this one is hidden behind, when it's linked to another. */
  linked_to?: string;
}

export type Visibility = "private" | "collaborative";
export type EffectiveRole = "owner" | "editor" | "viewer" | "";
export type CollaboratorRole = "viewer" | "editor";
export type CollaboratorStatus = "pending" | "accepted";

export interface Playlist {
  id: string;
  owner_id: string;
  name: string;
  description?: string;
  visibility: Visibility;
  is_smart: boolean;
  /** Its TIDAL tracks are being saved into the server library. */
  tidal_auto_download?: boolean;
  effective_role?: EffectiveRole;
  created_at: string;
  updated_at: string;
  /** Set when the owner uploaded a cover: pass it to `playlistCoverUrl`. It
   *  changes with the image, so the URL never serves a stale copy. */
  custom_cover?: string;
  /** The track whose art stands for the playlist when there's no custom
   *  cover. Only on `listPlaylists`, and absent when the playlist has no
   *  tracks you can see. */
  cover?: PlaylistCover;
  /** The owner's username. Only on `listPlaylists`. */
  owner_name?: string;
  /** Whether it already holds the track `listPlaylists` was asked about.
   *  Absent without `trackId`, and from servers that predate it. */
  contains_track?: boolean;
}

/** Pass to `trackCoverUrl` as `{ id: track_id, album_id, cover_url }`. */
export interface PlaylistCover {
  track_id: string;
  album_id?: string;
  cover_url?: string;
}

export interface PlaylistTrackEntry {
  position: number;
  track_id: string;
  unavailable?: boolean;
  db_track_id?: string;
  source?: TrackSource;
  source_id?: string;
  /** Original TIDAL ID of a playlist row now backed by a local download. */
  tidal_origin?: string;
  source_album_id?: string;
  title: string;
  album_id?: string;
  album_title?: string;
  track_no?: number;
  duration_ms: number;
  artist?: string;
  has_cover?: boolean;
  cover_url?: string;
  added_by_id?: string;
  added_by?: string;
  added_at: string;
  /** Viewer's all-time play count for this track. */
  play_count?: number;
}

export interface TidalQualityCheck {
  total: number;
  pending: number;
  upgraded: number;
  failed: number;
}

export interface PlaylistTracks {
  tidal_quality_check?: TidalQualityCheck;
  tracks: PlaylistTrackEntry[];
  /**
   * TIDAL entries auto-download saves next; a failed download counts again
   * once its retry is due. Missing from older servers; read it through
   * `playlistTidalQueued`.
   */
  tidal_queued?: number;
  /** When the next failed download is retried (RFC 3339), if one waits. */
  tidal_retry_at?: string;
}

/** A conditional read; see `api.listPlaylistTracksIfChanged`. */
export interface IfChanged<T> {
  etag?: string;
  /** The whole snapshot, or null when it hasn't changed since the ETag sent. */
  data: T | null;
}
export type PlaylistTracksIfChanged = IfChanged<PlaylistTracks>;

interface PlaylistCounts {
  base: string;
  etag: string;
  counts: number[];
}
export type PlaylistUpdate = IfChanged<PlaylistTracks | PlaylistCounts> & { base?: string };

/** The ETag of a list after an edit: what the client's edited copy now stands for. */
export interface ListReceipt {
  etag: string;
}

/** Which favorites a toggle was made to: their summary's ETag and seed. */
export interface FavoriteEdit {
  base: string;
  seed: string;
  /** Where in `ids` the track was, for a removal. A new one goes first. */
  at?: number;
}

export interface FavoriteReceipt extends ListReceipt {
  /** The summary's shelf after the toggle. Left out when it's empty. */
  tracks?: TrackListItem[];
}

export interface TidalStatus {
  connected: boolean;
  proxy_url?: string;
  country_code?: string;
  quality?: string;
  version?: string;
  repo?: string;
  error?: string;
  management_supported: boolean;
  management_error?: string;
  accounts: TidalAccount[];
}

export interface TidalAutoDownloadStatus {
  /** Absent = the primary music root. */
  root_id?: string;
  subdir: string;
  destination?: string;
  destination_error?: string;
  ffmpeg: boolean;
  summary: {
    playlists: number;
    queued: number;
    failed: number;
    saved: number;
  };
  recent: TidalDownload[];
}

export interface TidalDownload {
  tidal_id: string;
  status: "downloaded" | "existing" | "failed";
  local_track_id?: string;
  file_path?: string;
  title?: string;
  artist?: string;
  error?: string;
  attempts: number;
  next_attempt_at?: string;
  updated_at: string;
}

export interface TidalAccount {
  id: string;
  user_id: string;
  removable: boolean;
}

export interface TidalAuthStart {
  flow_id: string;
  verification_url: string;
  user_code?: string;
  expires_at: string;
}

export interface TidalAuthPoll {
  state: "pending" | "linked" | "denied" | "expired";
  message?: string;
  account?: TidalAccount;
}

export interface TidalAuthorizationPollOptions {
  signal?: AbortSignal;
  intervalMs?: number;
  timeoutMs?: number;
}

export interface TidalArtist {
  /** Absent when the profile lookup failed; the releases are still valid. */
  artist?: { name: string; cover_url?: string };
  albums: SearchAlbum[];
  tracks: TrackListItem[];
  warnings?: string[];
}

/** A TIDAL stream tier, best first. */
export type TidalStreamQuality = "HI_RES_LOSSLESS" | "LOSSLESS" | "HIGH" | "LOW";

/**
 * TIDAL's side of a track's info view, fetched from TIDAL on each request
 * and never stored: a saved copy has its own tags.
 */
export interface TidalTrackInfo {
  id: string;
  /**
   * TIDAL's split of the track's artists, main ones first. `id` is the
   * artist's TIDAL id; older servers leave it out.
   */
  artists: { id?: string; name: string; role: "main" | "featured" }[];
  /** YYYY-MM-DD: the album's release, else when TIDAL started streaming it. */
  release_date?: string;
  copyright?: string;
  isrc?: string;
  bpm?: number;
  /** E.g. "F♯ minor". */
  key?: string;
  /** The tier of the stream this server is serving now, if it has one. */
  streamed_quality?: TidalStreamQuality;
  /** The best tier this server would ask for; playback can fall below it. */
  max_quality?: TidalStreamQuality;
  channels?: number;
  /**
   * Each role and who filled it, in TIDAL's order. `contributors` are the
   * same people as `names`, in order, with the TIDAL artist id of each who is
   * one; older servers leave it out.
   */
  credits: { role: string; names: string[]; contributors?: { id?: string; name: string }[] }[];
  /** The credits couldn't be loaded, so an empty list doesn't mean none. */
  credits_failed?: boolean;
  /** Why, in the server's words, when TIDAL refused them. */
  credits_failure?: string;
  /** Why the release date may be missing or only the stream start date. */
  release_failure?: string;
}

export interface TidalAlbum {
  id: string;
  title: string;
  /** The primary artist's TIDAL id, whose releases list this album's other versions. */
  artist_id?: string;
  artist?: string;
  /** Every main artist, primary first. */
  artists?: string[];
  release_year?: number;
  /** The release's full date ("2020-03-27") and copyright line, when TIDAL gives them. */
  release_date?: string;
  copyright?: string;
  /** Tracks served from the library instead of TIDAL. */
  saved_count?: number;
  /** The library album copying this release, if any. */
  library_album_id?: string;
  /** Tracks waiting for an album download. */
  queued_count?: number;
  track_count: number;
  duration_ms: number;
  cover_url?: string;
  tracks: TrackListItem[];
}

export interface Collaborator {
  user_id: string;
  username: string;
  role: CollaboratorRole;
  status: CollaboratorStatus;
  invited_at: string;
  accepted_at?: string;
  playlist_id?: string;
}

export interface PendingInvite {
  playlist_id: string;
  playlist_name: string;
  owner_id: string;
  owner_name: string;
  role: CollaboratorRole;
  invited_at: string;
}

export interface Page<T> {
  /** Search has independent source cursors; an empty object means exhausted. */
  nextOffsets?: SearchOffsets;
  items: T[];
  total: number;
}

/**
 * Where the page after `lastPage` starts, or undefined when the list is done.
 * Search pages carry per-source cursors (an empty set means exhausted); other
 * lists page by offset until `loadedCount` reaches the total.
 */
export function nextPageParam(
  lastPage: Pick<Page<unknown>, "nextOffsets" | "total">,
  loadedCount: number,
): { offset: number; searchOffsets?: SearchOffsets } | undefined {
  if (lastPage.nextOffsets !== undefined) {
    return Object.keys(lastPage.nextOffsets).length > 0
      ? { offset: loadedCount, searchOffsets: lastPage.nextOffsets }
      : undefined;
  }
  return loadedCount < lastPage.total ? { offset: loadedCount } : undefined;
}

export interface TrackPatch {
  title?: string;
  year?: number;
  genre?: string;
  disc_no?: number;
  track_no?: number;
  artists?: string[];
  /** Move the track into an existing album by id. Takes precedence over
   *  album_title (which upserts/detaches by name). */
  album_id?: string;
  album_title?: string;
  album_artist?: string;
}

export interface AlbumPatch {
  title?: string;
  album_artist?: string;
  release_year?: number;
  is_compilation?: boolean;
}

/**
 * A cover image to upload. On web this is a `File` from an `<input type=file>`;
 * on React Native it's the `{ uri, name, type }` shape `FormData` accepts for
 * multipart file parts (there is no `File` constructor on RN).
 */
export type CoverUploadFile =
  | File
  | { uri: string; name: string; type: string };

export type StoryBackgroundUploadFile = CoverUploadFile;

export interface StoryBackgroundCrop {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface Album {
  id: string;
  title: string;
  artist_id?: string;
  artist_name?: string;
  /**
   * Set (true) by single-album responses when the album artist has a library
   * page to open; absent otherwise, and from list and search rows.
   */
  artist_has_page?: boolean;
  is_compilation: boolean;
  release_year?: number;
  track_count: number;
  duration_ms: number;
  has_cover: boolean;
  /**
   * Set when the album copies a TIDAL release: its track list is then the
   * whole release, `saved_count` of it served from the library.
   */
  tidal_album_id?: string;
  saved_count?: number;
  /** Tracks waiting for an album download. */
  queued_count?: number;
  /** Every main artist of the TIDAL release, primary first. */
  artist_names?: string[];
  /**
   * The copied TIDAL release's full date ("2020-03-27", only when the album's
   * year is the release's) and copyright line.
   */
  release_date?: string;
  copyright?: string;
}

export interface Artist {
  id: string;
  name: string;
  track_count: number;
  album_count: number;
}

export interface UploadResult {
  file: string;
  inserted: boolean;
  /**
   * A shared upload that took over someone's personal copy of the same
   * audio: inserted into the shared library, but not a new track, so undoing
   * the upload must leave it. Missing from servers older than the field: a
   * shared upload's result there can't be told apart, so it isn't undone.
   */
  promoted?: boolean;
  dedup?: boolean;
  skipped?: boolean;
  error?: string;
  track_id?: string;
}

export interface MusicRoot {
  id: string;
  path: string;
  label: string;
  enabled: boolean;
  primary: boolean;
  exists: boolean;
  /** Another watched root containing this one; its files stay watched without it. */
  covered_by?: string;
  created_at?: string;
}

/** Files that failed to import: the latest error per file, newest first. */
export interface IngestErrors {
  errors: IngestError[];
  /** Failing files in all; can exceed `errors.length`. */
  total: number;
}

export interface IngestError {
  id: number;
  file_path: string;
  error: string;
  created_at: string;
  /** Failed attempts for this file (each rescan retries it). */
  attempts: number;
}

/** What deleting a user would orphan: the playlists they own. */
export interface UserDeparturePreview {
  user_id: string;
  username: string;
  owned_playlists: Array<{
    playlist_id: string;
    name: string;
    /** Longest-standing collaborator, when there is one. */
    suggested_heir_id?: string;
    has_collaborators: boolean;
  }>;
}

export type PlaylistDisposition =
  | { playlist_id: string; action: "transfer"; new_owner_id: string }
  | { playlist_id: string; action: "delete" };

/** On-disk footprint of each root, keyed by `MusicRoot.path`. */
export interface MusicRootUsage {
  roots: Array<{ path: string; files: number; bytes: number }>;
  measured_at: string;
}

export interface RescanStatus {
  running: boolean;
  total?: number;
  processed?: number;
  inserted?: number;
  dedup?: number;
  errored?: number;
  pruned?: number;
  /** Folders whose missing files the scan left in the library. */
  kept?: RescanKeptFolder[];
}

export interface RescanKeptFolder {
  folder: string;
  tracks: number;
  /**
   * `away`: its drive doesn't seem to be connected. `empty`: it is there, but
   * has none of its tracks left. `unreadable`: it couldn't be read, so whether
   * the tracks are missing isn't known.
   */
  reason: string;
}

export interface ArtistGridPin {
  id: string;
  root_id?: string;
  root_path: string;
  destination_subdir: string;
  destination_path: string;
  tracker_id: string;
  tracker_url: string;
  tab: string;
  label: string;
  primary_artist: string;
  enabled: boolean;
  scan_interval_seconds: number;
  last_scan_at?: string | null;
  last_success_at?: string | null;
  last_error?: string;
  created_at: string;
  updated_at: string;
  root_exists: boolean;
}

export interface ArtistGridPinCreate {
  root_id?: string;
  root_path?: string;
  destination_subdir?: string;
  tracker?: string;
  tracker_id?: string;
  tracker_url?: string;
  tab?: string;
  label?: string;
  primary_artist?: string;
  enabled?: boolean;
  scan_interval_seconds?: number;
}

export interface ArtistGridPinPatch {
  destination_subdir?: string;
  tab?: string;
  label?: string;
  primary_artist?: string;
  enabled?: boolean;
  scan_interval_seconds?: number;
}

export type ArtistGridDownloadStatus =
  | "downloaded"
  | "existing"
  | "skipped"
  | "failed";

export interface ArtistGridDownload {
  id: number;
  pin_id: string;
  source_url: string;
  resolved_url?: string;
  file_path?: string;
  status: ArtistGridDownloadStatus;
  error?: string;
  track_id?: string;
  metadata?: unknown;
  first_seen_at: string;
  downloaded_at?: string | null;
  updated_at: string;
}

export interface FilenPin {
  id: string;
  root_id?: string;
  root_path: string;
  destination_subdir: string;
  destination_path: string;
  share_url: string;
  password_set: boolean;
  label: string;
  enabled: boolean;
  scan_interval_seconds: number;
  last_scan_at?: string | null;
  last_success_at?: string | null;
  last_error?: string;
  created_at: string;
  updated_at: string;
  root_exists: boolean;
}

export interface FilenPinCreate {
  root_id?: string;
  root_path?: string;
  destination_subdir?: string;
  share_url?: string;
  url?: string;
  password?: string;
  label?: string;
  enabled?: boolean;
  scan_interval_seconds?: number;
}

export interface FilenPinPatch {
  destination_subdir?: string;
  password?: string;
  label?: string;
  enabled?: boolean;
  scan_interval_seconds?: number;
}

export type FilenDownloadStatus =
  | "downloaded"
  | "existing"
  | "skipped"
  | "failed";

export interface FilenDownload {
  id: number;
  pin_id: string;
  source_path: string;
  file_path?: string;
  size_bytes: number;
  status: FilenDownloadStatus;
  error?: string;
  track_id?: string;
  metadata?: Record<string, unknown>;
  first_seen_at: string;
  downloaded_at?: string | null;
  updated_at: string;
}

export interface APITrackerPin {
  id: string;
  root_id?: string;
  root_path: string;
  destination_subdir: string;
  destination_path: string;
  api_base_url: string;
  tracker_id: number;
  tracker_name: string;
  tracker_url: string;
  tab: string;
  label: string;
  primary_artist: string;
  enabled: boolean;
  scan_interval_seconds: number;
  last_scan_at?: string | null;
  last_success_at?: string | null;
  last_error?: string;
  created_at: string;
  updated_at: string;
  root_exists: boolean;
}

export interface APITrackerPinCreate {
  root_id?: string;
  root_path?: string;
  destination_subdir?: string;
  api_base_url?: string;
  tracker?: string;
  tracker_id?: string | number;
  tracker_url?: string;
  tracker_name?: string;
  tab?: string;
  label?: string;
  primary_artist?: string;
  enabled?: boolean;
  scan_interval_seconds?: number;
}

export interface APITrackerPinPatch {
  destination_subdir?: string;
  tab?: string;
  label?: string;
  primary_artist?: string;
  enabled?: boolean;
  scan_interval_seconds?: number;
}

export type APITrackerDownloadStatus =
  | "downloaded"
  | "existing"
  | "skipped"
  | "failed";

export interface APITrackerDownload {
  id: number;
  pin_id: string;
  entry_id?: number;
  source_url: string;
  resolved_url?: string;
  file_path?: string;
  status: APITrackerDownloadStatus;
  error?: string;
  track_id?: string;
  metadata?: Record<string, unknown>;
  first_seen_at: string;
  downloaded_at?: string | null;
  updated_at: string;
}
