import { apiUrl, rawFetch, request } from "./api-transport";
import type {
  StoryBackgroundCrop,
  StoryBackgroundUploadFile,
  TrackArtist,
  TrackListItem,
  TrackSource,
} from "./api";

const pathID = (value: string | number) => encodeURIComponent(String(value));

export function streamUrl(id: string): string {
  return apiUrl(`/api/tracks/${pathID(id)}/stream`);
}

/**
 * A track's file to save: tagged by the server with the track's metadata and
 * cover (the library's for local files, TIDAL's for TIDAL tracks).
 */
export function downloadStreamUrl(id: string): string {
  return apiUrl(`/api/tracks/${pathID(id)}/stream?download=1`);
}

/**
 * A track's file to keep for offline playback: as stored, without the tags,
 * which the app never reads and the server would build a copy for. A server
 * from before `raw` sends the tagged copy.
 */
export function offlineStreamUrl(id: string): string {
  return apiUrl(`/api/tracks/${pathID(id)}/stream?download=raw`);
}

/**
 * The URL that tells what a track's file is (its Content-Type) without the
 * server building a download: a local track's stored file, or for a TIDAL
 * track its assembled download, since playback serves an HLS playlist.
 */
export function probeStreamUrl(id: string): string {
  return id.toLowerCase().startsWith("tidal:") ? downloadStreamUrl(id) : streamUrl(id);
}

// Match coverThumbSizes in tracks_covers.go. The image cache keys by URL,
// so two nearby layout sizes can share the thumbnail the server already sends.
const COVER_SIZES = [64, 128, 256, 384, 512, 768, 1024];
function coverRequestSize(size?: number): number | undefined {
  if (!size || !Number.isFinite(size) || size <= 0) return undefined;
  const pixels = Math.round(size);
  return COVER_SIZES.find((bucket) => bucket >= pixels) ?? 1024;
}

function withCoverSize(path: string, size?: number, version?: string | number): string {
  const query = new URLSearchParams();
  const pixels = coverRequestSize(size);
  if (pixels) query.set("size", String(pixels));
  if (version) query.set("v", String(version));
  const qs = query.toString();
  return apiUrl(qs ? `${path}?${qs}` : path);
}

export function coverUrl(id: string, size?: number): string {
  return withCoverSize(`/api/tracks/${pathID(id)}/cover`, size);
}

// Albums whose cover art changed in this session. The server lets browsers
// keep an album's cover for a day under one URL, so once it changes, every
// URL for it carries a revision and the new art loads everywhere.
const coverRevisions = new Map<string, number>();

/** Call after an album's cover (or the user's own cover for it) changes. */
export function markAlbumCoverChanged(albumId: string): void {
  coverRevisions.set(albumId, Date.now());
}

/**
 * `version` busts caches after an admin replaces the artwork, since the URL
 * itself doesn't change; without one, a change made in this session
 * ({@link markAlbumCoverChanged}) still does. Falsy versions are left off.
 */
export function albumCoverUrl(id: string, size?: number, version?: string | number): string {
  return withCoverSize(`/api/albums/${pathID(id)}/cover`, size, version || coverRevisions.get(id));
}

/** A playlist's uploaded cover; `version` is its `custom_cover`. */
export function playlistCoverUrl(id: string, version: string, size?: number): string {
  const path = `/api/playlists/${pathID(id)}/cover?v=${encodeURIComponent(version)}`;
  const pixels = coverRequestSize(size);
  return apiUrl(pixels ? `${path}&size=${pixels}` : path);
}

/**
 * The art that stands for a playlist: the owner's uploaded cover, else its
 * first track's (only known on listed playlists). Null when it has neither.
 */
export function playlistArtUrl(
  playlist: {
    id: string;
    custom_cover?: string;
    cover?: { track_id: string; album_id?: string; cover_url?: string };
  },
  size?: number,
): string | null {
  if (playlist.custom_cover) {
    return playlistCoverUrl(playlist.id, playlist.custom_cover, size);
  }
  const cover = playlist.cover;
  if (!cover) return null;
  return trackCoverUrl(
    { id: cover.track_id, album_id: cover.album_id, cover_url: cover.cover_url },
    size,
  );
}

// TIDAL has album covers at 80, 640 and 1280px only (tidalCoverSize in
// tracks_covers.go), and links the 640px one. Every size it stands in for uses
// the linked URL, so the image cache holds that file once.
const TIDAL_ALBUM_COVER = /^\/api\/covers\/remote\?url=[^&#]*(?:%2F|\/)640x640\.jpg$/i;

const RESIZABLE_COVER = /^\/api\/(?:covers\/remote|tidal\/cover|(?:albums|playlists|tracks)\/[^/?#]+\/cover)(?:[?#]|$)/;

export function resolveCoverUrl(coverURL: string, size?: number): string {
  // Our cover endpoints support resizing. Leave signed and external URLs intact.
  const pixels = coverRequestSize(size);
  if (pixels && pixels > 64 && pixels <= 512 && TIDAL_ALBUM_COVER.test(coverURL)) {
    return apiUrl(coverURL);
  }
  if (pixels && RESIZABLE_COVER.test(coverURL) && !coverURL.includes("sig=")) {
    const url = new URL(coverURL, "https://lumen.invalid");
    url.searchParams.set("size", String(pixels));
    return apiUrl(url.pathname + url.search);
  }
  return apiUrl(coverURL);
}

export function trackCoverUrl(track: {
  id: string;
  album_id?: string | null;
  cover_url?: string | null;
}, size?: number): string {
  if (track.cover_url) return resolveCoverUrl(track.cover_url, size);
  return track.album_id ? albumCoverUrl(track.album_id, size) : coverUrl(track.id, size);
}

export type TrackArtSource = Pick<TrackListItem, "id" | "has_cover" | "skip_list_cover"> & {
  album_id?: string | null;
  cover_url?: string | null;
};

/** A queued track can outlive its listing. Only list thumbnails use this hint. */
export function trackListArtUrl(
  track: TrackArtSource,
  size?: number,
  albumVersion?: string | number,
): string | null {
  if (track.skip_list_cover && !track.album_id && !track.cover_url && track.has_cover === undefined) return null;
  return trackArtUrl(track, size, albumVersion);
}

/** A track's artwork, or null for an explicit `has_cover: false` without a remote cover. */
export function trackArtUrl(
  track: TrackArtSource,
  size?: number,
  albumVersion?: string | number,
): string | null {
  if (!track.cover_url && track.has_cover === false) return null;
  if (track.album_id && !track.cover_url && albumVersion) {
    return albumCoverUrl(track.album_id, size, albumVersion);
  }
  return trackCoverUrl(track, size);
}

/**
 * An album's artwork: its remote cover when it has one, else the library
 * cover endpoint unless the payload says there is no cover. A TIDAL release
 * has only its remote cover; its id isn't a library album.
 */
export function albumArtUrl(
  album: { id: string; has_cover?: boolean; cover_url?: string | null; source?: TrackSource },
  size?: number,
  version?: string | number,
): string | null {
  if (album.cover_url) return resolveCoverUrl(album.cover_url, size);
  if (album.source === "tidal" || album.has_cover === false) return null;
  return albumCoverUrl(album.id, size, version);
}

/**
 * An artist's picture: its own when the payload has one, else the cover of
 * its first track that may have art.
 */
export function artistImageUrl(
  artist: { name?: string; cover_url?: string | null } | null | undefined,
  tracks: readonly { id: string; album_id?: string | null; cover_url?: string | null; has_cover?: boolean }[],
  size?: number,
): string | null {
  if (artist?.cover_url) return resolveCoverUrl(artist.cover_url, size);
  const track = tracks.find((candidate) => candidate.has_cover !== false);
  return track ? trackCoverUrl(track, size) : null;
}

export interface SignedCoverUrl {
  url: string;
  expires_at: number;
}

export function signAlbumCoverUrl(albumId: string): Promise<SignedCoverUrl> {
  const query = new URLSearchParams({ album_id: albumId });
  return request<SignedCoverUrl>(`/api/covers/sign?${query.toString()}`);
}

export interface ShareLink {
  url: string;
  start_sec: number;
  duration_sec: number;
}

export const MIN_SHARE_SNIPPET_DURATION_SEC = 5;
export const DEFAULT_SHARE_SNIPPET_DURATION_SEC = 30;
export const MAX_SHARE_SNIPPET_DURATION_SEC = 120;

export interface PublicTrackShare {
  track_id: string;
  title: string;
  artist?: string;
  album?: string;
  album_id?: string;
  start_sec: number;
  duration_ms: number;
  preview_duration_sec: number;
  preview_url: string;
  /** The preview's audio alone, as M4A. Missing from older backends. */
  audio_url?: string;
  story_url?: string;
  story_background_url?: string;
  embed_url?: string;
  cover_url?: string;
  accent_color?: string;
  canonical_url: string;
  open_url: string;
}

/** The parts of a signed share URL (/share/track/{id}?t=…&d=…&sig=…). */
export interface TrackShareRef {
  trackId: string;
  sig: string;
  startSec: number;
  /** Absent on links minted before snippets had a selectable length. */
  durationSec?: number;
}

export function parseTrackShareUrl(raw: string): TrackShareRef | null {
  try {
    const parsed = new URL(raw, "https://lumen.invalid");
    const parts = parsed.pathname.split("/").filter(Boolean);
    const trackIndex = parts.findIndex((part) => part === "track");
    const trackId = trackIndex >= 0 ? parts[trackIndex + 1] : "";
    const sig = parsed.searchParams.get("sig") ?? "";
    const startSec = Number.parseInt(parsed.searchParams.get("t") ?? "0", 10);
    const rawDurationSec = parsed.searchParams.get("d");
    const durationSec = rawDurationSec === null
      ? undefined
      : Number(rawDurationSec);
    if (
      !trackId ||
      !sig ||
      !Number.isFinite(startSec) ||
      startSec < 0 ||
      (durationSec !== undefined && (
        !Number.isInteger(durationSec) ||
        durationSec <= 0 ||
        durationSec > MAX_SHARE_SNIPPET_DURATION_SEC
      ))
    ) {
      return null;
    }
    return { trackId, sig, startSec, durationSec };
  } catch {
    return null;
  }
}

/**
 * The snippet's generated preview MP4 (cover + audio) — the same file chat
 * apps embed. Signed by the share link itself, so it doesn't expire.
 */
export function trackSharePreviewVideoUrl(ref: TrackShareRef): string {
  const query = new URLSearchParams({ t: String(ref.startSec) });
  if (ref.durationSec !== undefined) query.set("d", String(ref.durationSec));
  query.set("sig", ref.sig);
  return apiUrl(
    `/api/public/preview-videos/${pathID(ref.trackId)}.mp4?${query.toString()}`,
  );
}

export function createTrackShareLink(
  trackId: string,
  startSec: number,
  durationSec = DEFAULT_SHARE_SNIPPET_DURATION_SEC,
): Promise<ShareLink> {
  const query = new URLSearchParams({
    t: String(Math.max(0, Math.floor(startSec))),
    d: String(
      Math.max(1, Math.min(MAX_SHARE_SNIPPET_DURATION_SEC, Math.floor(durationSec))),
    ),
  });
  return request<ShareLink>(`/api/tracks/${pathID(trackId)}/share?${query.toString()}`, {
    method: "POST",
  });
}

/**
 * Render a story video over an uploaded background. Returns the raw
 * Response for the caller to save: like every form upload it has no request
 * deadline, so reading the video isn't bounded either.
 */
export function createTrackStoryBackgroundVideo(
  trackId: string,
  startSec: number,
  file: StoryBackgroundUploadFile,
  crop: StoryBackgroundCrop,
  durationSec = DEFAULT_SHARE_SNIPPET_DURATION_SEC,
): Promise<Response> {
  const form = new FormData();
  form.append("start_sec", String(Math.max(0, Math.floor(startSec))));
  form.append(
    "duration_sec",
    String(Math.max(1, Math.min(MAX_SHARE_SNIPPET_DURATION_SEC, Math.floor(durationSec)))),
  );
  form.append("crop_x", String(crop.x));
  form.append("crop_y", String(crop.y));
  form.append("crop_width", String(crop.width));
  form.append("crop_height", String(crop.height));
  form.append("file", file as unknown as Blob);
  return rawFetch(`/api/tracks/${pathID(trackId)}/story-background`, {
    method: "POST",
    body: form,
  });
}

export type ReplayBucket = "day" | "week" | "month";

export interface ReplayHeadlineArtist {
  id: string;
  name: string;
  plays: number;
}

export interface ReplaySummary {
  total_plays: number;
  total_ms: number;
  unique_tracks: number;
  unique_artists: number;
  headline_artist?: ReplayHeadlineArtist;
}

/** One of a top track's primary artists. */
export interface ReplayTrackArtist {
  id: string;
  name: string;
  /** Whether the artist has a library page (see `ReplayArtist.has_page`). */
  has_page: boolean;
}

export interface ReplayTrack extends TrackListItem {
  plays: number;
  /**
   * The artists that `artist` names, in its order, with their ids: a name
   * can hold the ", " that joins them. Unset from servers before it was added.
   */
  primary_artists?: ReplayTrackArtist[];
}

export interface ReplayArtist {
  id: string;
  name: string;
  plays: number;
  /**
   * Whether the artist has a library page to open. Plays count every track,
   * but an artist known only from TIDAL plays has none. Unset from servers
   * before it was added, which can't promise a page either.
   */
  has_page?: boolean;
}

export interface ReplayAlbum {
  id: string;
  title: string;
  artist?: string;
  source?: TrackSource;
  source_album_id?: string;
  plays: number;
}

export interface ReplayGenreSlice {
  genre: string;
  plays: number;
}

export interface ReplayActivityBucket {
  bucket_start: string;
  plays: number;
}

export interface ReplayData {
  summary: ReplaySummary;
  top_tracks: ReplayTrack[];
  top_artists: ReplayArtist[];
  top_albums: ReplayAlbum[];
  top_genres: ReplayGenreSlice[];
  activity: ReplayActivityBucket[];
  bucket: ReplayBucket;
  available_years: number[];
}

export interface LyricsResult {
  id: number;
  trackId?: number;
  name?: string;
  syncedLyrics?: string | null;
  plainLyrics?: string | null;
  /**
   * The synced lines with real word timings, when the server found them. Times
   * are in seconds; `words` starts each space-separated word of `text`, with
   * null for a backing vocal sung under the lead, and is left out for a line
   * without usable times.
   */
  wordLyrics?: { time: number; text: string; words?: (number | null)[] }[] | null;
  /** A provider with timed lyrics was slow: show these, but don't keep them. See fetchLyrics. */
  provisional?: boolean;
  lang?: string | null;
  isrc?: string | null;
  spotifyId?: string | null;
  releaseDate?: string | null;
  duration?: number | null;
  instrumental?: boolean;
  explicit?: boolean;
  trackName: string;
  artistName: string;
  albumName?: string | null;
  lyricsfile?: string | null;
}

export function getPublicTrackShare(
  trackId: string,
  startSec: number,
  signature: string,
  durationSec?: number,
): Promise<PublicTrackShare> {
  const query = new URLSearchParams({
    t: String(Math.max(0, Math.floor(startSec))),
    sig: signature,
  });
  if (durationSec !== undefined) {
    query.set(
      "d",
      String(Math.max(1, Math.min(MAX_SHARE_SNIPPET_DURATION_SEC, Math.floor(durationSec)))),
    );
  }
  return request<PublicTrackShare>(
    `/api/public/share/track/${pathID(trackId)}?${query.toString()}`,
  );
}

// Backwards-compatible name for the canonical playlist-entry converter.
export { playlistEntryToTrack as toQueueItem } from "./track";

export function displayArtists(track: { artists?: TrackArtist[] }): string {
  return (track.artists ?? [])
    .filter((artist) => artist.role !== "composer")
    .map((artist) => artist.name)
    .join(", ");
}

function creditNames(track: { artists?: TrackArtist[] }, role: string): string {
  return (track.artists ?? [])
    .filter((artist) => artist.role === role)
    .map((artist) => artist.name)
    .join(", ");
}

/**
 * The credit rows of a track's info view, "—" when empty. Producers come from
 * the composer tag, else composer-role credits (the server stores the tag as
 * those).
 */
export function trackCredits(track: {
  artists?: TrackArtist[];
  composer?: string;
}): { label: string; value: string }[] {
  return [
    { label: "Primary artist", value: creditNames(track, "primary") || "—" },
    { label: "Featured", value: creditNames(track, "featured") || "—" },
    { label: "Producers", value: track.composer?.trim() || creditNames(track, "composer") || "—" },
  ];
}

/**
 * The name to show for "the" artist of a track: its primary credit, else its
 * first credit, else `fallback`.
 */
export function primaryArtistName(
  track: { artists?: TrackArtist[] } | null | undefined,
  fallback = "Unknown artist",
): string {
  const artists = track?.artists ?? [];
  return artists.find((artist) => artist.role === "primary")?.name ?? artists[0]?.name ?? fallback;
}
