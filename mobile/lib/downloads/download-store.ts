import { readDirectoryAsync } from "expo-file-system/legacy";
import { DownloadIndex, yieldToUI } from "./download-index";
import { DownloadCatalog } from "./download-catalog";
import { Directory, File, Paths } from "expo-file-system";
import {
  completeHandler,
  createDownloadTask,
  directories,
  getExistingDownloadTasks,
} from "@kesha-antonov/react-native-background-downloader";
import CookieManager from "@preeternal/react-native-cookie-manager";
import {
  getBaseUrl,
  offlineStreamUrl,
  trackCoverUrl,
  isApiOrigin,
  type TrackListItem,
} from "@music-library/core";
import { extensionForContentType } from "@music-library/core/audio-format";
import {
  extensionForMediaBytes,
  isRejectedStreamContentType,
  looksLikeMediaBytes,
  MP3_PROBE_BYTES,
} from "../track-download";
import {
  describeError,
  asciiSnippet,
  diagnosticsLog,
  trackLabel,
  BODY_PROBE_BYTES,
  type LogEntry,
} from "../diagnostics/log";
import { downloadLiveActivity } from "./live-activity";

/**
 * Device-local offline audio store, Spotify-style: files live in the app's
 * private document directory (never exposed to a file browser) and are keyed by
 * track id so playback can swap in a `file://` URI transparently.
 *
 * A single module-level instance backs both the reactive UI (via
 * `useSyncExternalStore`) and the player's synchronous URI resolver, so the
 * in-memory record map is the source of truth. A per-account journal mirrors
 * changed records and pending transfers to disk.
 */

const STORAGE_KEY = "offline-downloads.v2";
const DIR_NAME = "offline-audio-v2";
const DEFAULT_EXTENSION = "mp3";
/** Subdirectory (inside the offline dir) holding downloaded cover artwork. */
const COVER_DIR = "covers";
/** Pixel size fetched for offline covers — large enough for the now-playing
 *  hero, downscaled by expo-image for rows. */
const COVER_SIZE = 640;
/** Artwork is optional; give up on it rather than delay recording the audio. */
const COVER_FETCH_TIMEOUT_MS = 20_000;
const COVER_CONCURRENCY = 3;
const ENQUEUE_BATCH = 16;

/** An owner that keeps a downloaded track alive; a track is deleted only when
 *  its last owner is removed. Playlists own their tracks as `playlist:<id>`. */
export type DownloadOwner = string;

const PLAYLIST_OWNER_PREFIX = "playlist:";

export function playlistOwner(playlistId: string): DownloadOwner {
  return PLAYLIST_OWNER_PREFIX + playlistId;
}

export interface DownloadRecord {
  trackId: string;
  /** Basename inside the offline directory; the absolute URI is rebuilt on
   *  read since iOS can change the container path across app updates. */
  filename: string;
  size: number;
  downloadedAt: number;
  /** Reasons this file is retained (playlist ids, etc.). */
  owners: DownloadOwner[];
  /** Basename of the stored cover image inside {@link COVER_DIR}, if any.
   *  Shared across tracks of the same album (keyed by album id). */
  coverFilename?: string;
  /** Snapshot of the track's list metadata, taken when the download was
   *  registered. Lets offline surfaces (e.g. a playlist screen with no
   *  persisted query cache) render and play stored tracks without the
   *  network. Records from before this field may lack it until a download
   *  action touches them again. */
  track?: TrackListItem;
}

type Listener = () => void;

type Task = ReturnType<typeof createDownloadTask>;
type ChangeListener = (ids: ReadonlySet<string> | null) => void;

interface CoverRequest {
  track: TrackListItem;
  targets: Set<DownloadRecord>;
  abort: AbortController;
}

export class DownloadStore {
  private enabled: boolean;
  readonly accountKey: string;
  private readonly directoryName: string;
  private tasks = new Map<string, Task>();
  private queued = new Map<string, TrackListItem>();
  /** Other accounts' transfers, to stop once this account is confirmed. */
  private foreign: Task[] = [];
  /** Keep cancellation markers and legacy ownership until native lookup succeeds. */
  private retryOwners?: Map<string, DownloadOwner[]>;
  private retrying?: Promise<void>;
  private index = new DownloadIndex();
  readonly catalog = new DownloadCatalog();

  constructor(
    readonly accountId: string | null,
    private isOffline: () => boolean = () => false,
  ) {
    this.enabled = accountId !== null;
    this.accountKey = JSON.stringify([getBaseUrl(), accountId]);
    this.directoryName = `${DIR_NAME}/${scopePathSegment(getBaseUrl()) || "local"}/${scopePathSegment(accountId ?? "guest")}`;
  }

  retire(): void {
    this.enabled = false;
    for (const task of this.tasks.values()) void task.stop().catch(() => {});
    this.tasks.clear();
    this.foreign = [];
    this.retryOwners = undefined;
    this.records.clear();
    this.catalog.restore([]);
    this.ownerCounts.clear();
    this.playlistTrackIds.clear();
    this.queued.clear();
    this.audioURIs.clear();
    this.coverURIs.clear();
    this.coverNames.clear();
    this.coverAlbums.clear();
    for (const { abort } of this.coverRequests.values()) abort.abort();
    this.coverQueue.clear();
    this.missingCovers.clear();
    this.coverReferences.clear();
    this.coverRequests.clear();
    this.active.clear();
    this.pendingOwners.clear();
    downloadLiveActivity.cancel();
    this.emit(true);
  }

  private get storageKey(): string { return `${STORAGE_KEY}:${this.accountKey}`; }

  private records = new Map<string, DownloadRecord>();
  /** Reference counts include every stored record sharing an album cover. */
  private coverReferences = new Map<string, Set<DownloadRecord>>();
  private coverRequests = new Map<string, CoverRequest>();
  private coverQueue = new Set<CoverRequest>();
  private missingCovers = new Set<DownloadRecord>();
  private fetchingCovers = 0;
  private coverNames = new Map<string, string>();
  readonly coverAlbums = new Map<string, string>();
  private audioURIs = new Map<string, string>();
  private coverURIs = new Map<string, string>();
  private directory?: Directory;
  private covers?: Directory;
  private persistPending = false;
  private uncommitted = new Set<string>();
  private awaitingAck = new Set<string>();
  private persisting: Promise<boolean> | null = null;
  /** Track ids with an in-flight download. */
  private active = new Set<string>();
  /** Owners requested for a track while its download is in flight. */
  private pendingOwners = new Map<string, Set<DownloadOwner>>();
  private listeners = new Set<Listener>();
  private hydrated = false;
  private hydrating: Promise<void> | null = null;
  /**
   * Set when hydration could not read the stored index. Persisting would then
   * replace the real index with this session's partial view and orphan every
   * file it listed, so writes are skipped until the next launch retries.
   */
  private indexUnreadable = false;
  /** Bumped on every mutation; used as the external-store snapshot. */
  private version = 0;
  private ownerCounts = new Map<DownloadOwner, number>();
  /** All playlist memberships, including pending transfers. A successful
   * transfer keeps its memberships and only then contributes to ownerCounts. */
  private playlistTrackIds = new Map<DownloadOwner, Set<string>>();
  private changes = new Set<string>();
  private changeListeners = new Set<ChangeListener>();

  // ── subscription (useSyncExternalStore) ───────────────────────────────────
  subscribe = (listener: Listener): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  getVersion = (): number => this.version;

  subscribeChanges = (listener: ChangeListener) => {
    this.changeListeners.add(listener);
    return () => { this.changeListeners.delete(listener); };
  };

  private mark(trackId: string) {
    this.index.mark(trackId);
    this.changes.add(trackId);
  }

  private emit(reset = false): void {
    this.version += 1;
    const ids = this.changes;
    this.changes = new Set();
    for (const listener of this.changeListeners) listener(reset ? null : ids);
    for (const listener of this.listeners) listener();
  }

  get ready(): boolean {
    return this.hydrated;
  }

  // ── paths ─────────────────────────────────────────────────────────────────
  private get dir(): Directory {
    return this.directory ??= new Directory(Paths.document, this.directoryName);
  }

  private fileFor(filename: string): File {
    return new File(this.dir, filename);
  }

  private ensureDir(): Directory {
    const dir = this.dir;
    if (!dir.exists) dir.create({ intermediates: true, idempotent: true });
    return dir;
  }

  private get coverDir(): Directory {
    return this.covers ??= new Directory(this.dir, COVER_DIR);
  }

  private coverFileFor(filename: string): File {
    return new File(this.coverDir, filename);
  }

  private ensureCoverDir(): Directory {
    this.ensureDir();
    const dir = this.coverDir;
    if (!dir.exists) dir.create({ intermediates: true, idempotent: true });
    return dir;
  }

  // ── synchronous reads (safe for the player resolver) ──────────────────────
  trackFor = (trackId: string): TrackListItem | undefined => this.records.get(trackId)?.track;

  /** Absolute `file://` URI for offline playback, or undefined if not stored. */
  uriFor = (trackId: string): string | undefined => {
    const record = this.records.get(trackId);
    if (!record) return undefined;
    let uri = this.audioURIs.get(record.filename);
    if (!uri) {
      uri = this.fileFor(record.filename).uri;
      this.audioURIs.set(record.filename, uri);
    }
    return uri;
  };

  /** Absolute `file://` URI for a stored offline cover, or undefined. */
  coverUriFor = (trackId: string | undefined): string | undefined => {
    if (!trackId) return undefined;
    const record = this.records.get(trackId);
    if (!record?.coverFilename) return undefined;
    return this.coverURI(record.coverFilename);
  };

  albumCoverUriFor = (albumId: string | undefined): string | undefined => {
    if (!albumId) return undefined;
    const name = this.coverNames.get(`cover_${sanitizeId(albumId)}`);
    return name ? this.coverURI(name) : undefined;
  };

  /** Resolve a stored sibling immediately when a newer song has no artwork. */
  albumCoverRecord(albumId: string): DownloadRecord | undefined {
    const name = this.coverNames.get(`cover_${sanitizeId(albumId)}`);
    return name ? this.coverReferences.get(name)?.values().next().value : undefined;
  }

  get storedCoverCount() { return this.coverReferences.size; }

  private coverURI(name: string) {
    let uri = this.coverURIs.get(name);
    if (!uri) {
      uri = this.coverFileFor(name).uri;
      this.coverURIs.set(name, uri);
    }
    return uri;
  }

  isDownloaded(trackId: string, owner?: DownloadOwner): boolean {
    if (owner === undefined) return this.records.has(trackId);
    return this.records.get(trackId)?.owners.includes(owner) ?? false;
  }

  /** Whether any downloaded track is owned by `owner` (e.g. a playlist). */
  hasOwner(owner: DownloadOwner): boolean {
    return this.ownerCounts.has(owner);
  }

  private countOwner(owner: DownloadOwner, delta: number) {
    const next = (this.ownerCounts.get(owner) ?? 0) + delta;
    if (next > 0) this.ownerCounts.set(owner, next);
    else this.ownerCounts.delete(owner);
  }

  private indexPlaylistTrack(trackId: string, owner: DownloadOwner) {
    if (typeof owner !== "string" || !owner.startsWith(PLAYLIST_OWNER_PREFIX)) return;
    let ids = this.playlistTrackIds.get(owner);
    if (!ids) this.playlistTrackIds.set(owner, ids = new Set());
    ids.add(trackId);
  }

  private unindexPlaylistTrack(trackId: string, owner: DownloadOwner) {
    const ids = this.playlistTrackIds.get(owner);
    if (ids?.delete(trackId) && !ids.size) this.playlistTrackIds.delete(owner);
  }

  private replacePendingOwners(trackId: string, owners?: DownloadOwner[]) {
    for (const owner of this.pendingOwners.get(trackId) ?? []) this.unindexPlaylistTrack(trackId, owner);
    if (owners) {
      this.pendingOwners.set(trackId, new Set(owners));
      for (const owner of owners) this.indexPlaylistTrack(trackId, owner);
    } else {
      this.pendingOwners.delete(trackId);
    }
  }

  /** Snapshots of `owner`'s downloaded tracks, in stored order. Only records
   *  carrying a snapshot appear; returns a fresh array (memoize by version). */
  tracksForOwner(owner: DownloadOwner): TrackListItem[] {
    const tracks: TrackListItem[] = [];
    for (const record of this.records.values()) {
      if (record.track && record.owners.includes(owner)) {
        tracks.push(record.track);
      }
    }
    return tracks;
  }

  /** Every stored record, in insertion order. Returns a fresh array
   *  (memoize by version); callers must treat the records as read-only. */
  listRecords(): readonly Readonly<DownloadRecord>[] {
    return [...this.records.values()];
  }

  isActive(trackId: string): boolean {
    return this.active.has(trackId);
  }

  // ── hydration ─────────────────────────────────────────────────────────────
  hydrate(): Promise<void> {
    if (!this.enabled || this.hydrated) return Promise.resolve();
    if (this.hydrating) return this.hydrating;
    this.hydrating = this.doHydrate();
    return this.hydrating;
  }

  private async doHydrate(): Promise<void> {
    // A process kill orphans any Live Activity from the previous run; end it
    // before re-attaching tasks (which finish without one — the session
    // context needed to resume the card doesn't survive the kill).
    downloadLiveActivity.clearOrphaned();
    try {
      // A read failure (unlike unparseable JSON, which is unrecoverable
      // anyway) may be transient, so the stored index must survive it.
      this.indexUnreadable = true;
      const restored = await this.index.load(this.dir, this.storageKey);
      if (!this.enabled) return;
      const restoredOwners = restored.pending;
      let mutated = !!restored.needsCheckpoint;
      const [audioFiles, coverFiles] = restored.records.size ? await Promise.all([
        this.filesIn(this.dir),
        this.filesIn(this.coverDir),
      ]) : [new Set<string>(), new Set<string>()];
      if (!this.enabled) return;
      let processed = 0;
      for (const record of restored.records.values()) {
        if (++processed % 256 === 0) {
          await yieldToUI();
          if (!this.enabled) return;
        }
        if (!record?.trackId || !audioFiles.has(record.filename)) {
          if (record?.trackId) this.mark(record.trackId);
          mutated = true;
          continue;
        }
        if (record.coverFilename && !coverFiles.has(record.coverFilename)) {
          record.coverFilename = undefined;
          this.mark(record.trackId);
          mutated = true;
        }
        if (record.track?.id !== record.trackId) record.track = undefined;
        record.size ||= this.fileFor(record.filename).size || 0;
        record.downloadedAt ||= Date.now();
        if (!Array.isArray(record.owners) || !record.owners.length) record.owners = ["track"];
        for (const owner of record.owners) {
          this.countOwner(owner, 1);
          this.indexPlaylistTrack(record.trackId, owner);
        }
        if (record.coverFilename) this.retainCover(record.coverFilename, record);
        else if (record.track && record.track.has_cover !== false) this.missingCovers.add(record);
        this.records.set(record.trackId, record);
      }
      this.catalog.restore(this.records.values());
      for (const [id, track] of restored.queued) {
        const owners = restoredOwners.get(id);
        if (!owners?.length || this.records.has(id)) continue;
        this.queued.set(id, track);
        this.replacePendingOwners(id, owners);
      }

      this.indexUnreadable = false;

      await this.reattach(restoredOwners);
      if (mutated) await this.persist();
    } catch (error) {
      // The session starts empty but the stored index is left alone (see
      // `indexUnreadable`). Log it: an empty store looks identical to
      // "nothing was ever downloaded".
      diagnosticsLog.append({
        scope: "store",
        level: "error",
        event: "hydrate-failed",
        message: `Could not read the download index: ${describeError(error)}`,
      });
    } finally {
      this.hydrated = true;
      this.hydrating = null;
      if (!this.indexUnreadable) void this.resumeKnownWork();
      this.catalog.changed();
      this.emit(true);
    }
  }

  /** Reconnect to native transfers that survived a process death. */
  private async reattach(restoredOwners: Map<string, DownloadOwner[]>) {
    try {
      const tasks = await getExistingDownloadTasks();
      if (!this.enabled) return;
      for (const task of tasks) {
        const meta = (task.metadata ?? {}) as TaskMeta;
        // Legacy/unowned transfers cannot safely be attributed to this account.
        // They may still belong to the one the server is about to confirm:
        // `resumePending` stops them once it has.
        if (meta.accountKey !== this.accountKey || !meta.track?.id) {
          this.foreign.push(task);
          continue;
        }
        const trackId = meta.track.id;
        // A manual retry may already be observing a task with this id.
        if (this.tasks.has(trackId)) continue;
        if (this.records.has(trackId)) {
          // Already stored: this transfer is redundant. Left alone it would
          // keep downloading into a stray .part file, and iOS would never
          // hear that the background session finished.
          void task.stop().catch(() => {});
          void completeHandler(task.id);
          continue;
        }
        // A removal or a shared download since hydration supersedes the journal.
        const current = this.pendingOwners.get(trackId);
        const owners = current
          ? [...current]
          : restoredOwners.get(trackId) ?? (meta.owners?.length ? meta.owners : ["track"]);
        if (!owners.length) {
          void task.stop().catch(() => {});
          void completeHandler(task.id);
          continue;
        }
        this.active.add(trackId);
        this.replacePendingOwners(trackId, owners);
        this.queued.set(trackId, meta.track);
        this.observe(task, meta.track, meta);
      }
      // Only advertise restored work as active once we can safely submit
      // missing tasks. A failed native lookup must leave manual retry usable.
      for (const id of this.queued.keys()) this.active.add(id);
      this.retryOwners = undefined;
    } catch (error) {
      if (!this.enabled) return;
      this.retryOwners = restoredOwners;
      diagnosticsLog.append({
        scope: "store",
        level: "warn",
        event: "reattach-failed",
        message: `Could not re-attach native download tasks: ${describeError(error)}`,
      });
    }
  }

  private async filesIn(dir: Directory) {
    if (!dir.exists) return new Set<string>();
    return new Set(await readDirectoryAsync(dir.uri));
  }

  // Coalesce same-turn changes and serialize writes. Each caller waits through
  // the latest committed change before releasing a native completion.
  private persist(): Promise<boolean> {
    if (!this.enabled || this.indexUnreadable) return Promise.resolve(false);
    this.persistPending = true;
    if (!this.persisting) {
      this.persisting = Promise.resolve().then(async () => {
        try {
          while (this.enabled && this.persistPending) {
            this.persistPending = false;
            await this.index.save(this.dir, this.records, this.pendingOwners, this.queued, () => this.enabled);
          }
          if (this.enabled) {
            this.uncommitted.clear();
            for (const id of this.awaitingAck) void completeHandler(id);
            this.awaitingAck.clear();
          }
          return this.enabled;
        } catch (error) {
          diagnosticsLog.append({
            scope: "store", level: "warn", event: "persist-failed",
            message: `Could not persist the download index: ${describeError(error)}`,
          });
          return false;
        } finally {
          this.persisting = null;
        }
      });
    }
    return this.persisting;
  }

  // ── mutations ───────────────────────────────────────────────────────────
  /**
   * Enqueue a background download for a single track (idempotent) and attach
   * `owner`. Resolves when the native task is ENQUEUED, not completed —
   * completion is observed via store subscription (`isActive`). If the track
   * is already stored, the owner is simply registered; if a download is in
   * flight, the owner is queued so it lands when the download settles.
   */
  async downloadTrack(track: TrackListItem, owner: DownloadOwner): Promise<void> {
    await this.hydrate();
    if (!this.enabled) return;

    const existing = this.records.get(track.id);
    if (existing) {
      if (this.retainStoredTrack(existing, track, owner)) {
        await this.persist();
        this.emit();
      }
      return;
    }

    if (this.active.has(track.id)) {
      if (this.queueOwner(track.id, owner)) await this.persist();
      return;
    }

    this.active.add(track.id);
    this.queued.set(track.id, track);
    this.queueOwner(track.id, owner);
    this.emit();

    try {
      await this.persist();
      if (!this.enabled) return;
      if (this.retryOwners) return this.resumePending();
      const headers = await this.authHeaders();
      if (!this.enabled || this.isOffline()) return;
      this.ensureDir();
      this.startTask(track, headers);
    } catch (error) {
      this.fail(track.id, describeError(error, "Download failed"), {
        event: "enqueue-failed",
        title: trackLabel(track),
        source: track.source,
        owner,
      });
      throw error;
    }
  }

  /** Session cookie for the stream endpoint; warns once per call if missing. */
  private async authHeaders(): Promise<Record<string, string>> {
    const headers = await sessionCookieHeader();
    if (this.enabled && !headers.Cookie) {
      // Without the session cookie the stream endpoint 401s and the error page
      // lands in the file — the single most common cause of "not a valid audio
      // file" below.
      diagnosticsLog.append({
        scope: "download",
        level: "warn",
        event: "no-session-cookie",
        message: "Starting downloads with no session cookie — expect a 401.",
      });
    }
    return headers;
  }

  private startTask(
    track: TrackListItem,
    headers: Record<string, string>,
    files?: Set<string>,
  ): void {
    // Callers await the cookie read first, and the store may have been retired
    // meanwhile. Check before touching the filesystem: a retired store must
    // not delete a .part file that a newer store for the same account owns.
    if (!this.enabled || this.isOffline() || this.tasks.has(track.id) ||
        this.queued.get(track.id) !== track || !this.pendingOwners.get(track.id)?.size) return;
    const partName = `${sanitizeId(track.id)}.part`;
    try {
      if (!files || files.delete(partName)) {
        const stale = this.fileFor(partName);
        if (files || stale.exists) stale.delete();
      }
    } catch {
      // A stale temp file only risks a failed rename; finalize re-checks.
    }

    const meta: TaskMeta = {
      accountKey: this.accountKey,
      // queueOwner ran before startTask, so pendingOwners holds the owner.
      owners: [...(this.pendingOwners.get(track.id) ?? [])],
      // Full snapshot: finalize stores it on the record so offline surfaces
      // can render the track, and reads cover fields from it.
      track,
    };
    const url = offlineStreamUrl(track.id);
    const taskId = `${this.accountKey}:${track.id}`;
    const task = createDownloadTask({
      // The track id makes the task re-attachable after a restart.
      id: taskId,
      url,
      // The library expects a plain path (not a file:// URI); its documents
      // dir is the same container as expo-file-system's Paths.document.
      destination: `${directories.documents}/${this.directoryName}/${partName}`,
      // Android's downloader resumes without naming the version it began with.
      // This names none, so every server sends the whole file again.
      headers: process.env.EXPO_OS === "android" ? { ...headers, "If-Range": '"none"' } : headers,
      metadata: meta,
    });
    this.observe(task, track, meta, url);
    task.start();
  }

  private observe(task: Task, track: TrackListItem, meta: TaskMeta, url?: string) {
    this.tasks.set(track.id, task);
    let contentType: string | undefined;
    let expectedBytes: number | undefined;
    const done = () => {
      if (this.tasks.get(track.id) !== task) return;
      this.tasks.delete(track.id);
      // Keep the OS completion pending until the audio record is committed.
      // Failures and cancellations have no playable file to commit.
      void this.finalize(track.id, contentType, meta, url).then(() => {
        if (this.uncommitted.has(track.id)) this.awaitingAck.add(task.id);
        else void completeHandler(task.id);
      });
    };
    // getExistingDownloadTasks can report a completed transfer whose event
    // arrived before JS registered its callbacks. Its done() setter only
    // installs a handler, it does not replay the event.
    if (task.state === "DONE") {
      if (this.fileFor(`${sanitizeId(track.id)}.part`).exists) done();
      else this.tasks.delete(track.id); // resumePending will resubmit it
      return;
    }
    task
      .begin(({ headers: responseHeaders, expectedBytes: total }) => {
        contentType = headerValue(responseHeaders, "content-type");
        expectedBytes = total;
      })
      // Byte-level Live Activity progress. Foreground-only in practice: iOS
      // doesn't deliver progress events to a suspended app (the count beats
      // in finalize/fail cover background updates).
      .progress(({ bytesDownloaded, bytesTotal }) => {
        if (this.tasks.get(track.id) !== task) return;
        downloadLiveActivity.noteProgress(track.id, bytesDownloaded, bytesTotal);
      })
      .done(done)
      // `errorCode` is the native transport's own reason (NSURLError on iOS,
      // DownloadManager reason on Android) and is often the only thing that
      // distinguishes "no network" from "server hung up".
      .error(({ error, errorCode }) => {
        if (this.tasks.get(track.id) !== task) return;
        this.tasks.delete(track.id);
        this.fail(track.id, error || "Download failed", {
          event: "task-error",
          errorCode,
          title: trackLabel(track),
          source: track.source,
          url,
          contentType,
          bytes: expectedBytes,
        });
        void completeHandler(task.id);
      });
  }

  /**
   * Validate and persist a finished native download. NSURLSession does NOT
   * error on HTTP 401/500 — the error body lands in the file — so sniffing
   * the payload here is the only guard against storing an error page as
   * audio (parity with the old `fetchStreamBytes` validation).
   */
  private async finalize(
    trackId: string,
    contentType: string | undefined,
    meta: TaskMeta,
    url?: string,
  ): Promise<void> {
    if (!this.enabled || meta.accountKey !== this.accountKey) return;
    const context = {
      title: trackLabel(meta.track),
      source: meta.track?.source,
      url,
      contentType,
    };
    try {
      const part = new File(this.dir, `${sanitizeId(trackId)}.part`);
      if (!part.exists) {
        this.fail(trackId, "Download finished but the file is missing", {
          event: "part-missing",
          ...context,
        });
        return;
      }

      const size = part.size;
      if (size <= 0) {
        try {
          part.delete();
        } catch {
          // Overwritten by the next attempt.
        }
        this.fail(trackId, "Download finished but the file is empty", {
          event: "part-empty",
          bytes: 0,
          ...context,
        });
        return;
      }

      // Read past the magic bytes: when this turns out not to be audio, the
      // same buffer is the server's error body ("not found", "forbidden",
      // "file missing on disk"), which is what actually identifies the cause.
      // NSURLSession does not fail the task on a 4xx/5xx, so this is the only
      // place that text is ever visible. A download that finished while the
      // app was closed comes without its type, so the bytes have to tell more.
      const handle = part.open();
      const head = handle.readBytes(Math.min(size, contentType ? BODY_PROBE_BYTES : MP3_PROBE_BYTES));
      handle.close();
      if (
        isRejectedStreamContentType(contentType) ||
        !looksLikeMediaBytes(head, contentType)
      ) {
        try {
          part.delete();
        } catch {
          // Overwritten by the next attempt.
        }
        this.fail(trackId, "Downloaded stream was not a valid audio file.", {
          event: "not-audio",
          bytes: size,
          body: asciiSnippet(head),
          ...context,
        });
        return;
      }

      const ext =
        extensionForContentType(contentType) ??
        extensionForMediaBytes(head) ??
        DEFAULT_EXTENSION;
      const filename = `${sanitizeId(trackId)}.${ext}`;
      const file = new File(this.dir, filename);
      if (file.exists) file.delete();
      // Rename within the same directory without a gap where logout or a new
      // owner could race the file move.
      part.moveSync(file);
      const owners = [...(this.pendingOwners.get(trackId) ?? [])];
      this.pendingOwners.delete(trackId);
      this.queued.delete(trackId);
      this.active.delete(trackId);
      this.mark(trackId);
      if (!owners.length) {
        file.delete();
        await this.persist();
        this.emit();
        return;
      }

      const coverFilename = meta.track && this.coverNames.get(coverStorageKey(meta.track));
      const record = {
        trackId, filename, size, downloadedAt: Date.now(),
        owners, coverFilename, track: meta.track,
      };
      this.records.set(trackId, record);
      this.catalog.add(record);
      for (const owner of owners) this.countOwner(owner, 1);
      if (coverFilename) this.retainCover(coverFilename, record);
      this.uncommitted.add(trackId);
      await this.persist();
      if (!this.enabled || this.records.get(trackId) !== record) return;
      this.emit();
      diagnosticsLog.append({
        scope: "download", level: "info", event: "downloaded",
        message: `Stored ${filename} (${size} bytes)`,
        trackId, bytes: size, ...context,
      });
      downloadLiveActivity.noteDone(trackId);
      if (!coverFilename && meta.track) this.requestCover(record, meta.track);
    } catch (error) {
      this.fail(trackId, describeError(error, "Download failed"), {
        event: "finalize-failed",
        ...context,
      });
    }
  }

  /**
   * Record a per-track failure. Task callbacks have no awaiter to reject, so
   * this is the only funnel every failure passes through, and the on-disk
   * diagnostics log is where each one is kept.
   */
  private fail(trackId: string, message: string, details?: FailDetails): void {
    if (!this.enabled) return;
    this.active.delete(trackId);
    this.tasks.delete(trackId);
    this.queued.delete(trackId);
    this.replacePendingOwners(trackId);
    this.mark(trackId);
    void this.persist();
    this.emit();
    diagnosticsLog.append({
      ...details,
      scope: "download",
      level: "error",
      event: details?.event ?? "download-failed",
      message,
      trackId,
    });
    downloadLiveActivity.noteFailed(trackId);
  }

  /** Remove an owner; deletes the file only when no owners remain. */
  async removeOwner(trackId: string, owner: DownloadOwner): Promise<void> {
    await this.hydrate();
    if (!this.enabled || !this.removeOwnerRecord(trackId, owner)) return;
    await this.persist();
    this.emit();
  }

  /** Synchronous mutation; callers persist and notify once after a batch. */
  private removeOwnerRecord(trackId: string, owner: DownloadOwner): boolean {
    this.unindexPlaylistTrack(trackId, owner);
    const pendingChanged = this.pendingOwners.get(trackId)?.delete(owner) ?? false;
    if (pendingChanged) {
      this.mark(trackId);
      if (!this.pendingOwners.get(trackId)?.size) {
        // Persist the empty owner list. A native callback after cancellation
        // (including one reattached after a kill) must not revive the owner.
        this.active.delete(trackId);
        this.queued.delete(trackId);
        const task = this.tasks.get(trackId);
        this.tasks.delete(trackId);
        if (task) void task.stop().catch(() => {}).finally(() => completeHandler(task.id));
        downloadLiveActivity.noteDropped(trackId);
      }
    }
    const record = this.records.get(trackId);
    if (!record?.owners.includes(owner)) return pendingChanged;
    this.mark(trackId);
    this.countOwner(owner, -1);
    record.owners = record.owners.filter((existing) => existing !== owner);
    if (record.owners.length === 0) this.deleteRecord(trackId, record);
    return true;
  }

  private deleteRecord(trackId: string, record: DownloadRecord): void {
    try {
      const file = this.fileFor(record.filename);
      if (file.exists) file.delete();
    } catch {
      // A failed filesystem deletion must not retain an ownerless record.
    }
    this.records.delete(trackId);
    this.missingCovers.delete(record);
    this.audioURIs.delete(record.filename);
    this.catalog.remove(record);
    if (record.track) {
      const key = coverStorageKey(record.track);
      const request = this.coverRequests.get(key);
      if (request?.targets.delete(record) && request.targets.size === 0) {
        this.coverRequests.delete(key);
        this.coverQueue.delete(request);
        request.abort.abort();
      }
    }
    if (record.coverFilename) this.releaseCover(record.coverFilename, record);
  }

  private retainCover(name: string, record: DownloadRecord): void {
    this.missingCovers.delete(record);
    let refs = this.coverReferences.get(name);
    if (!refs) this.coverReferences.set(name, refs = new Set());
    refs.add(record);
    this.coverNames.set(name.slice(0, name.lastIndexOf(".")), name);
    if (record.track?.album_id) this.coverAlbums.set(name, record.track.album_id);
  }

  private releaseCover(name: string, record: DownloadRecord): void {
    const refs = this.coverReferences.get(name);
    refs?.delete(record);
    if (refs?.size) return;
    this.coverReferences.delete(name);
    this.coverNames.delete(name.slice(0, name.lastIndexOf(".")));
    this.coverAlbums.delete(name);
    this.coverURIs.delete(name);
    try {
      this.coverFileFor(name).delete();
    } catch {
      // Artwork cleanup is best effort.
    }
  }

  // ── playlist-level ─────────────────────────────────────────────────────────
  /**
   * Enqueue background downloads for every track of a playlist under a
   * `playlist:<id>` owner. Resolves when all tasks are ENQUEUED — completion
   * is observed via store subscription; the native layers manage their own
   * concurrency. Per-track failures are swallowed so one bad track never
   * aborts the batch.
   */
  async downloadPlaylist(
    playlistId: string,
    tracks: TrackListItem[],
    options?: {
      playlistName?: string;
      /** Only true for a complete, successful server response. */
      reconcile?: boolean;
    },
  ): Promise<void> {
    await this.hydrate();
    if (!this.enabled) return;
    // Only tracks that will actually transfer belong to the Live Activity
    // session (an empty list means it never starts). Tracks already in
    // flight from an earlier tap are included — the session dedupes them and
    // their completion callbacks still land.
    const pending = tracks.filter((track) => !this.records.has(track.id));
    downloadLiveActivity.begin(options?.playlistName ?? "Playlist", pending);
    const owner = playlistOwner(playlistId);
    // One line per sweep instead of one per track: with auto-download
    // re-enqueueing on every foreground, per-track enqueue lines would bury
    // everything else.
    diagnosticsLog.append({
      scope: "download",
      level: "info",
      event: "playlist-enqueue",
      message: `${options?.playlistName ?? "Playlist"}: ${pending.length} of ${tracks.length} track(s) to fetch`,
      playlistId,
      owner,
    });
    let changed = false;
    const toStart: TrackListItem[] = [];
    for (const track of tracks) {
      const record = this.records.get(track.id);
      if (record) {
        changed = this.retainStoredTrack(record, track, owner) || changed;
      } else {
        changed = this.queueOwner(track.id, owner) || changed;
        if (!this.active.has(track.id)) {
          this.active.add(track.id);
          this.queued.set(track.id, track);
          toStart.push(track);
          changed = true;
        }
      }
    }
    if (options?.reconcile) {
      const keep = new Set(tracks.map((track) => track.id));
      for (const trackId of this.playlistTrackIds.get(owner) ?? []) {
        if (!keep.has(trackId)) changed = this.removeOwnerRecord(trackId, owner) || changed;
      }
    }
    if (changed) {
      await this.persist();
      this.emit();
    }
    // Record owners before a slow lookup. Removing a playlist during the
    // lookup must cancel its retry along with the rest of the batch.
    if (this.retryOwners && toStart.length) await this.resumePending();
    else await this.submit(toStart);
  }

  /** Re-submit durable work that had not reached the OS before suspension. */
  async resumePending() {
    if (this.hydrating) return; // hydration resumes the inventory once complete
    if (this.retryOwners && this.enabled && !this.isOffline()) {
      // Foreground, reconnect and a playlist sync can arrive together.
      this.retrying ??= this.reattach(this.retryOwners).then(() => {
        this.retrying = undefined;
        if (this.enabled && !this.retryOwners) this.emit(true);
      });
      await this.retrying;
    }
    await this.resumeKnownWork();
  }

  private async resumeKnownWork() {
    if (this.awaitingAck.size) await this.persist();
    if (!this.enabled || this.isOffline()) return;
    for (const task of this.foreign.splice(0)) void task.stop().catch(() => {});
    // Audio may have been acknowledged just before the OS suspended us.
    // Reuse the shared request queue and only revisit records still missing art.
    for (const record of this.missingCovers) {
      if (record.track) this.requestCover(record, record.track);
    }
    this.drainCovers();
    const missing = [...this.queued.values()].filter((track) =>
      this.active.has(track.id) && !this.tasks.has(track.id));
    await this.submit(missing);
  }

  private async submit(tracks: TrackListItem[]) {
    if (!tracks.length || !this.enabled || this.isOffline()) return;
    const headers = await this.authHeaders();
    if (!this.enabled || this.isOffline()) return;
    let files: Set<string> | undefined;
    try {
      files = await this.filesIn(this.ensureDir());
    } catch {
      // An unavailable listing falls back to checking individual partials.
    }
    for (let i = 0; i < tracks.length; i++) {
      if (i && i % ENQUEUE_BATCH === 0) await yieldToUI();
      if (!this.enabled || this.isOffline()) return;
      const track = tracks[i];
      try {
        this.startTask(track, headers, files);
      } catch (error) {
        this.fail(track.id, describeError(error, "Download failed"), {
          event: "enqueue-failed", title: trackLabel(track), source: track.source,
        });
      }
    }
  }

  /** Drop ownership from supplied tracks, or every stored/pending track when omitted. */
  async removePlaylist(playlistId: string, trackIds?: string[]): Promise<void> {
    await this.hydrate();
    if (!this.enabled) return;
    const owner = playlistOwner(playlistId);
    let changed = false;
    for (const trackId of trackIds ?? this.playlistTrackIds.get(owner) ?? []) {
      changed = this.removeOwnerRecord(trackId, owner) || changed;
    }
    if (changed) {
      await this.persist();
      this.emit();
    }
  }

  private retainStoredTrack(record: DownloadRecord, track: TrackListItem, owner: DownloadOwner): boolean {
    let changed = false;
    if (!record.track) {
      this.backfill(record, track);
      changed = true;
    }
    if (!record.owners.includes(owner)) {
      record.owners = [...record.owners, owner];
      this.countOwner(owner, 1);
      this.indexPlaylistTrack(record.trackId, owner);
      changed = true;
    }
    if (changed) this.mark(track.id);
    return changed;
  }

  /**
   * Backfill offline snapshots for already-downloaded tracks whose records
   * predate the `track` field. Called by screens when fresh list data flows
   * through them, so old downloads self-heal without a re-download press.
   */
  noteTracks(tracks: TrackListItem[]): void {
    if (!this.enabled) return;
    if (!this.hydrated) {
      void this.hydrate().then(() => this.noteTracks(tracks));
      return;
    }
    let mutated = false;
    for (const track of tracks) {
      const record = this.records.get(track.id);
      if (record && !record.track) {
        this.backfill(record, track);
        this.mark(track.id);
        mutated = true;
      }
    }
    if (mutated) {
      void this.persist();
      this.emit();
    }
  }

  private backfill(record: DownloadRecord, track: TrackListItem) {
    record.track = track;
    if (!record.coverFilename && track.has_cover !== false) this.missingCovers.add(record);
    this.catalog.changed();
    if (track.album_id && record.coverFilename) this.coverAlbums.set(record.coverFilename, track.album_id);
  }

  private queueOwner(trackId: string, owner: DownloadOwner): boolean {
    const owners = this.pendingOwners.get(trackId) ?? new Set<DownloadOwner>();
    if (owners.has(owner)) return false;
    this.mark(trackId);
    owners.add(owner);
    this.pendingOwners.set(trackId, owners);
    this.indexPlaylistTrack(trackId, owner);
    return true;
  }

  private requestCover(record: DownloadRecord, track: TrackListItem) {
    if (track.has_cover === false) return;
    this.missingCovers.add(record);
    if (this.isOffline()) return;
    const key = coverStorageKey(track);
    const existing = this.coverNames.get(key);
    if (existing) {
      this.retainCover(existing, record);
      record.coverFilename = existing;
      this.mark(record.trackId);
      this.catalog.changed(true);
      void this.persist();
      this.emit();
      return;
    }
    const pending = this.coverRequests.get(key);
    if (pending) {
      pending.targets.add(record);
      return;
    }
    const request = { track, targets: new Set([record]), abort: new AbortController() };
    this.coverRequests.set(key, request);
    this.coverQueue.add(request);
    this.drainCovers();
  }

  private drainCovers() {
    if (!this.enabled || this.isOffline()) return;
    for (const request of this.coverQueue) {
      if (this.fetchingCovers >= COVER_CONCURRENCY) break;
      this.coverQueue.delete(request);
      this.fetchingCovers++;
      const key = coverStorageKey(request.track);
      void this.fetchCover(request.track, key, request.abort).then(async (name) => {
        if (!this.enabled || request.abort.signal.aborted || !name) return;
        for (const record of request.targets) {
          if (this.records.get(record.trackId) !== record || record.coverFilename) continue;
          record.coverFilename = name;
          this.retainCover(name, record);
          this.mark(record.trackId);
        }
        this.catalog.changed(true);
        await this.persist();
        if (this.enabled) this.emit();
      }).finally(() => {
        if (this.coverRequests.get(key) === request) this.coverRequests.delete(key);
        this.fetchingCovers--;
        this.drainCovers();
      });
    }
  }

  private async fetchCover(
    track: TrackListItem, key: string, abort: AbortController,
  ): Promise<string | undefined> {
    let timeout: ReturnType<typeof setTimeout> | undefined;
    try {
      const stored = this.coverNames.get(key);
      if (stored) return stored;
      // `cover_url` can be a server- (or upstream-TIDAL-) supplied absolute URL,
      // so credentials only go to our own origin. Off-origin artwork is still
      // fetched, just anonymously.
      const coverUrl = trackCoverUrl(track, COVER_SIZE);
      timeout = setTimeout(() => abort.abort(), COVER_FETCH_TIMEOUT_MS);
      const response = await fetch(coverUrl, {
        credentials: isApiOrigin(coverUrl) ? "include" : "omit",
        signal: abort.signal,
      });
      if (!this.enabled || abort.signal.aborted) return undefined;
      if (!response.ok) {
        diagnosticsLog.append({
          scope: "cover",
          level: "warn",
          event: "cover-http-error",
          message: `Cover fetch returned ${response.status}`,
          trackId: track.id,
          title: trackLabel(track),
          url: coverUrl,
          status: response.status,
        });
        return undefined;
      }
      const contentType = response.headers.get("content-type") ?? undefined;
      if (!contentType?.toLowerCase().startsWith("image/")) {
        diagnosticsLog.append({
          scope: "cover",
          level: "warn",
          event: "cover-not-image",
          message: `Cover response was ${contentType ?? "an unknown type"}`,
          trackId: track.id,
          title: trackLabel(track),
          url: coverUrl,
          status: response.status,
          contentType,
        });
        return undefined;
      }
      const filename = `${key}.${extensionForImageContentType(contentType)}`;
      const file = new File(this.ensureCoverDir(), filename);
      if (!file.exists) {
        const bytes = new Uint8Array(await response.arrayBuffer());
        if (!this.enabled || abort.signal.aborted || bytes.length < 4) return undefined;
        file.create({ intermediates: true, overwrite: true });
        file.write(bytes);
      }
      return filename;
    } catch (error) {
      diagnosticsLog.append({
        scope: "cover",
        level: "warn",
        event: "cover-failed",
        message: `Cover download failed: ${describeError(error)}`,
        trackId: track.id,
        title: trackLabel(track),
      });
      return undefined;
    } finally {
      clearTimeout(timeout);
    }
  }
}

/** Extra context attached to a failure line. `trackId`, `scope` and `level`
 *  are supplied by {@link DownloadStore.fail} itself. */
type FailDetails = Partial<
  Pick<
    LogEntry,
    | "event"
    | "title"
    | "source"
    | "owner"
    | "playlistId"
    | "url"
    | "status"
    | "contentType"
    | "bytes"
    | "errorCode"
    | "body"
  >
>;

function sanitizeId(id: string): string {
  return id.replace(/[^a-zA-Z0-9._-]/g, "_");
}

/** Metadata attached to native download tasks; restored (best-effort) by
 *  `getExistingDownloadTasks()` after a process death. */
interface TaskMeta {
  accountKey?: string;
  owners?: DownloadOwner[];
  /** Snapshot persisted onto the record by `finalize`; also the source of
   *  the cover fields. May be absent on tasks restored after a restart. */
  track?: TrackListItem;
}

/**
 * All cookies for the API origin as one `Cookie` header. The native
 * downloaders (notably Android's DownloadManager) don't share RN's cookie
 * jar, so the session cookie must be attached explicitly for
 * `/api/tracks/{id}/stream` to authenticate. expo-image's `prefetch` has the
 * same problem against the cover endpoints, so it shares this helper.
 */
export async function sessionCookieHeader(): Promise<Record<string, string>> {
  try {
    const cookies = await CookieManager.get(getBaseUrl());
    const pairs = Object.values(cookies).map((c) => `${c.name}=${c.value}`);
    return pairs.length ? { Cookie: pairs.join("; ") } : {};
  } catch (error) {
    // No cookie -> the server 401s -> finalize rejects the body. Silently
    // returning {} here used to make that look like a corrupt audio file.
    diagnosticsLog.append({
      scope: "download",
      level: "warn",
      event: "cookie-read-failed",
      message: `Could not read the session cookie: ${describeError(error)}`,
    });
    return {};
  }
}

/** Case-insensitive response-header lookup. */
function headerValue(
  headers: Record<string, string | null>,
  name: string,
): string | undefined {
  const lower = name.toLowerCase();
  for (const [key, value] of Object.entries(headers)) {
    if (key.toLowerCase() === lower && value != null) return value;
  }
  return undefined;
}

function extensionForImageContentType(contentType: string): string {
  switch (contentType.split(";")[0]?.toLowerCase().trim()) {
    case "image/jpeg":
    case "image/jpg":
      return "jpg";
    case "image/png":
      return "png";
    case "image/webp":
      return "webp";
    case "image/gif":
      return "gif";
    case "image/heic":
    case "image/heif":
      return "heic";
    case "image/avif":
      return "avif";
    default:
      return "jpg";
  }
}

// Avoid percent escapes in actual filenames: URI-based Expo paths and native
// downloader destinations must refer to the same directory on both platforms.
function scopePathSegment(value: string): string {
  return encodeURIComponent(value).replace(/_/g, "%5F").replace(/%/g, "_");
}

export let downloadStore = new DownloadStore(null);

export function setDownloadAccount(accountId: string | null, isOffline?: () => boolean): DownloadStore {
  downloadStore.retire();
  downloadStore = new DownloadStore(accountId, isOffline);
  return downloadStore;
}

function coverStorageKey(track: TrackListItem): string {
  return `cover_${sanitizeId(track.album_id || track.id)}`;
}
