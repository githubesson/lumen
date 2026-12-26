import { reconcileItems } from "../lib/reconcileItems";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useNavigate, useParams } from "react-router-dom";
import {
  ArrowDown as ArrowDownIcon,
  ArrowUp as ArrowUpIcon,
  ImageUp as ImageUpIcon,
  Lock as LockClosedIcon,
  Music as MusicalNoteIcon,
  Plus as PlusIcon,
  Trash2 as TrashIcon,
  Users as UsersIcon,
} from "lucide-react";
import {
  api,
  ApiError,
  errorMessage,
  playlistCoverUrl,
  toQueueItem,
  trackCoverUrl,
  watchSession,
  type Collaborator,
  type Playlist,
  type PlaylistCover,
  type PlaylistTracks,
  type TrackListItem,
} from "../api";
import { useAuth } from "../context/Auth";
import { useConfirm, type ConfirmSubject } from "../context/Confirm";
import { usePlayerControls } from "../context/Player";
import { Button } from "../components/Button";
import PlayListButton from "../components/PlayListButton";
import { Select } from "../components/Select";
import SegmentedControl, {
  type SegmentedOption,
} from "../components/SegmentedControl";
import SearchInput from "../components/SearchInput";
import ListPageHeader from "../components/ListPageHeader";
import ErrorBanner from "../components/ErrorBanner";
import LoadingState from "../components/LoadingState";
import { useFavorites } from "../context/Favorites";
import { usePlaylists } from "../context/Playlists";
import { dropCache, readCache, writeCache } from "../lib/resourceCache";
import { useKey } from "../lib/keybindings";
import { fmtTotalMs, pluralize } from "../lib/format";
import {
  playlistCoverSizeError,
  playlistSubtitle,
  type PlaylistDetailsPayload,
} from "@music-library/core/playlist-details";
import { playlistPermissions } from "@music-library/core/playlist-permissions";
import {
  movePlaylistEntry,
  playlistAutoDownloadRefetchMs,
  playlistTidalQueued,
  removePlaylistEntry,
} from "@music-library/core/playlist-tracks";
import { compareSortableTracks, sortForDisplay } from "@music-library/core/track-sort";
import CollaboratorsPanel from "./playlist/CollaboratorsPanel";
import AddTracksDialog from "./playlist/AddTracksDialog";
import PlaylistSettingsPanel from "./playlist/PlaylistSettingsPanel";
import PlaylistTracksPanel from "./playlist/PlaylistTracksPanel";
import {
  SORT_DEFAULT_ASC,
  SORT_OPTIONS,
  usePlaylistTrackKeys,
  type SortKey,
} from "./playlist/trackSort";
import type { PlaylistTrackEntry } from "../api";

type Tab = "tracks" | "collaborators" | "settings";
const PLAYLIST_SELECTION_CONTROLS_ID = "playlist-track-selection-controls";
// Header art is 200px wide; enough for a 2x screen.
const HEADER_ART_SIZE = 400;
const SUBJECT_ART_SIZE = 96;

// One ETag covers both the visible rows (including positions and play counts)
// and download progress. Keep the three together through batched renders.
type DownloadState = Omit<PlaylistTracks, "tracks">;
interface TrackState {
  tracks: PlaylistTrackEntry[] | null;
  download?: DownloadState;
  etag?: string;
  // Shared by edits derived from the same unconfirmed rows across visits.
  optimistic?: object;
}
const failedEdits = new WeakSet<object>();

interface TrackRead extends TrackState {
  tracks: PlaylistTrackEntry[];
  download: DownloadState;
}
interface CachedPlaylist extends TrackState {
  playlist: Playlist;
  collabs: Collaborator[];
  detailsRead?: number;
}
// Order details requests across route remounts. Track-only writes and
// download polls carry the existing details version forward.
let nextDetailsRead = 0;
const cacheKey = (id: string | undefined) => (id ? `playlist:${id}` : undefined);

async function readTracks(id: string, seed?: TrackState, signal?: AbortSignal): Promise<TrackRead> {
  const etag = seed?.download && seed.tracks && seed.etag !== "*" ? seed.etag : undefined;
  let response = etag || signal
    ? await api.listPlaylistTracksIfChanged(id, etag, { signal })
    : await api.listPlaylistTracksIfChanged(id);
  if (!response.data) {
    // A proxy can weaken a tag during compression. Never attach a different
    // tag to these rows, or turn an unexpected 304 into an empty playlist.
    const tag = response.etag ?? etag;
    if (etag && seed?.tracks && seed.download && tag?.replace(/^W\//, "") === etag.replace(/^W\//, "")) {
      return { tracks: seed.tracks, download: seed.download, etag: tag };
    }
    response = await api.listPlaylistTracksIfChanged(id, undefined, { signal });
  }
  if (!Array.isArray(response.data?.tracks)) throw new Error("Missing playlist tracks");
  const { tracks, ...download } = response.data;
  return { tracks, download, etag: response.etag };
}

function applyRead(previous: TrackState, read: TrackRead): TrackRead {
  if (!previous.tracks || read.tracks === previous.tracks) return read;
  return { ...read, tracks: reconcileItems(previous.tracks, read.tracks) };
}

// Whether the list exists doesn't depend on the viewer's account role.
const showsCollaborators = (p: Playlist) =>
  playlistPermissions(p, null).canSeeCollaborators;

// The same pick as the header art, and as the server's list: the first track
// with an album, else the first.
function coverFor(entries: PlaylistTrackEntry[]): PlaylistCover | undefined {
  const entry = entries.find((t) => t.album_id) ?? entries[0];
  if (!entry) return undefined;
  return {
    track_id: entry.db_track_id ?? entry.track_id,
    album_id: entry.album_id,
    cover_url: entry.cover_url,
  };
}

function sameListing(row: Playlist, p: Playlist, cover: PlaylistCover | undefined) {
  return (
    row.name === p.name &&
    (row.description ?? "") === (p.description ?? "") &&
    row.visibility === p.visibility &&
    row.custom_cover === p.custom_cover &&
    Boolean(row.tidal_auto_download) === Boolean(p.tidal_auto_download) &&
    row.cover?.track_id === cover?.track_id &&
    row.cover?.album_id === cover?.album_id &&
    row.cover?.cover_url === cover?.cover_url
  );
}

export default function PlaylistDetail() {
  const { id } = useParams<{ id: string }>();
  // Keyed on the route id so switching playlists remounts with fresh state
  // (tracks, collaborators, search, sort, tab) and drops in-flight responses
  // for the previous playlist instead of letting them overwrite the new one.
  return <PlaylistDetailView key={id} id={id} />;
}

function PlaylistDetailView({ id }: { id: string | undefined }) {
  const navigate = useNavigate();
  const { play } = usePlayerControls();
  const { isFavorite, toggle: toggleFav } = useFavorites();
  const { me } = useAuth();
  const confirm = useConfirm();

  // A revisit starts from what this page showed last time; a first visit
  // starts from the sidebar's row, so the header is up while tracks load.
  const [cached] = useState(() => readCache<CachedPlaylist>(cacheKey(id)));
  const cacheEntry = useRef(cached);
  const detailsRead = useRef(cached?.detailsRead);
  const [sessionEnded] = useState(watchSession);
  const {
    data: playlistRows,
    reload: reloadPlaylists,
    update: updatePlaylists,
  } = usePlaylists();
  // Deleted, or access lost: nothing cached or listed stands in for it.
  const [gone, setGone] = useState(false);
  const listed = gone ? null : (playlistRows?.find((p) => p.id === id) ?? null);
  const [loadedPlaylist, setPlaylist] = useState<Playlist | null>(cached?.playlist ?? null);
  const playlist = loadedPlaylist ?? listed;
  const listedRef = useRef(listed);
  useEffect(() => {
    listedRef.current = listed;
  }, [listed]);
  // Only show or poll cached download progress once the server confirms it.
  const [trackState, setTrackState] = useState<TrackState>({
    tracks: cached?.tracks ?? null,
    optimistic: cached?.optimistic,
  });
  const { tracks, download } = trackState;
  const [collabs, setCollabs] = useState<Collaborator[]>(cached?.collabs ?? []);
  const [error, setError] = useState<string | null>(null);
  const [tab, setTab] = useState<Tab>("tracks");
  const [showAddDialog, setShowAddDialog] = useState(false);
  const [searchQuery, setSearchQuery] = useState("");
  const [sortKey, setSortKey] = useState<SortKey>("custom");
  const [sortAsc, setSortAsc] = useState(true);
  const [savingAutoDownload, setSavingAutoDownload] = useState(false);
  const [savingCover, setSavingCover] = useState(false);
  const coverInputRef = useRef<HTMLInputElement>(null);
  const searchInputRef = useRef<HTMLInputElement>(null);
  const nameInputRef = useRef<HTMLInputElement>(null);

  useKey(
    "mod+f",
    (e) => {
      e.preventDefault();
      setTab("tracks");
      requestAnimationFrame(() => {
        searchInputRef.current?.focus();
        searchInputRef.current?.select();
      });
    },
    {
      id: "playlist:search",
      allowInInput: true,
    },
  );

  // Only the newest load may commit. The page is usable while its first
  // load is out (seeded from the cache or sidebar), so a mutation and its
  // reload can overtake it, and its older rows mustn't land on top.
  const loadGenRef = useRef(0);
  // Don't start a competing download poll while a foreground read is waiting
  // for the playlist or collaborators, or reconciling an edit.
  const foregroundRead = useRef<number>();
  // Track edits (remove, reorder) run one at a time: each one's positions
  // refer to the rows the edit before it left. While any are pending, the
  // table shows the optimistic rows and loads leave them alone.
  const trackMutationsRef = useRef<Promise<void>>(Promise.resolve());
  const pendingTrackMutationsRef = useRef(0);
  const trackMutationEpochRef = useRef(0);
  const trackMutationErrorRef = useRef<string | null>(null);
  const trackMutationGenRef = useRef(0);
  // Whether a full load (details, rows, collaborators) has committed since
  // mount. An edit can supersede the mount load; the edit then reloads it.
  const fullLoadDoneRef = useRef(false);
  // An in-flight read may have finished before its render. A removal
  // only offers the ETag of a confirmed snapshot still on screen.
  const editBase = useRef<TrackState>();
  useEffect(() => { editBase.current = trackState; }, [trackState]);
  const routeIdRef = useRef(id);
  useEffect(() => {
    routeIdRef.current = id;
    return () => { routeIdRef.current = undefined; };
  }, [id]);
  const invalidateLoads = () => {
    loadGenRef.current += 1;
    editBase.current = undefined;
  };
  const load = useCallback(async (seed?: CachedPlaylist) => {
    if (!id) return;
    const gen = ++loadGenRef.current;
    // A previous mount must never start a request as the next account.
    // The current account can still be mounted after a failed sign-out.
    if (routeIdRef.current !== id && sessionEnded()) {
      // Only a still-mounted provider for this account can refresh its list.
      void reloadPlaylists();
      return;
    }
    const order = ++nextDetailsRead;
    const superseded = () => {
      if (gen !== loadGenRef.current) return true;
      if (routeIdRef.current === id) return false;
      if (sessionEnded()) return true;
      // A revisit can finish later yet have read the name before a save.
      return (readCache<CachedPlaylist>(cacheKey(id))?.detailsRead ?? 0) > order;
    };
    editBase.current = undefined;
    foregroundRead.current = gen;
    try {
      // Fetch collaborators alongside when the row we already have says the
      // tab exists, so its count lands with everything else.
      const known = listedRef.current;
      const [p, t, early] = await Promise.all([
        api.getPlaylist(id),
        readTracks(id, seed),
        known && showsCollaborators(known)
          ? api.listCollaborators(id).catch(() => undefined)
          : null,
      ]);
      if (superseded()) return;
      // undefined: that request failed, so keep what's shown (a cached
      // list) rather than committing an empty one over it.
      const c = routeIdRef.current === id && showsCollaborators(p)
        ? early !== null
          ? early
          : await api.listCollaborators(id).catch(() => undefined)
        : [];
      if (superseded()) return;
      fullLoadDoneRef.current = true;
      detailsRead.current = order;
      setPlaylist(p);
      if (pendingTrackMutationsRef.current === 0) {
        setTrackState((previous) => applyRead(previous, t));
      }
      if (c) setCollabs(c);
      setError(null);
      // Keep the sidebar's row (name, cover) in step without refetching the
      // list. Only when it's out of date: update() drops list reads in flight.
      const row = listedRef.current;
      const cover = coverFor(t.tracks);
      if (row && !sameListing(row, p, cover)) {
        // Optional fields are named outright: the response omits cleared
        // ones, and spreading it would keep the row's stale values.
        const fresh: Playlist = {
          ...row,
          ...p,
          description: p.description,
          custom_cover: p.custom_cover,
          cover,
        };
        updatePlaylists((rows) => rows?.map((r) => (r.id === p.id ? fresh : r)) ?? rows);
      }
    } catch (err) {
      if (superseded()) return;
      if (err instanceof ApiError && err.status === 404) {
        dropCache(cacheKey(id));
        setGone(true);
        setPlaylist(null);
        setTrackState({ tracks: null });
        // Take it out of the sidebar too.
        void reloadPlaylists();
        setError("This playlist was deleted, or you no longer have access to it.");
        return;
      }
      setError(errorMessage(err, "Failed to load playlist."));
    } finally {
      if (foregroundRead.current === gen) foregroundRead.current = undefined;
    }
  }, [id, reloadPlaylists, updatePlaylists, sessionEnded]);

  useEffect(() => {
    // The route id selects an external playlist resource to load.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    void load(cached);
  }, [load, cached]);

  useEffect(() => {
    if (!loadedPlaylist) return;
    // A settings save can finish before the first track read. Update only
    // the details, preserving the cached rows and their exact validator.
    const seed = !download && tracks === cached?.tracks;
    if (seed && loadedPlaylist === cached.playlist && collabs === cached.collabs) return;
    // A previous visit may have failed while this one was checking quality
    // or saving details. Never put its discarded rows back into the cache.
    const discarded = trackState.optimistic && failedEdits.has(trackState.optimistic);
    const rows = seed || discarded ? readCache<CachedPlaylist>(cacheKey(id)) ?? { tracks: null } : trackState;
    cacheEntry.current = { ...rows, playlist: loadedPlaylist, collabs, detailsRead: detailsRead.current };
    writeCache(cacheKey(id), cacheEntry.current);
  }, [id, loadedPlaylist, trackState, tracks, download, collabs, cached]);

  const autoDownload = Boolean(playlist?.tidal_auto_download);
  const snapshot = useMemo(
    () => (download && tracks ? { ...download, tracks } : undefined),
    [download, tracks],
  );
  const queuedTidal = playlistTidalQueued(snapshot);
  useEffect(() => {
    if (!id || !autoDownload || playlistAutoDownloadRefetchMs(snapshot) === false) return;
    let controller: AbortController | null = null;
    let timer: number | undefined;
    // Set on cleanup: an aborted read still settles, and must not re-arm a
    // loop for a snapshot this effect no longer owns.
    let disposed = false;
    // Queued entries are looked at every 20 s; after a failed download, again
    // once its retry is due. A read that changes the snapshot restarts this.
    const schedule = () => {
      window.clearTimeout(timer);
      if (disposed) return;
      const delay = playlistAutoDownloadRefetchMs(snapshot);
      if (delay !== false) timer = window.setTimeout(refresh, delay);
    };
    const refresh = () => {
      if (disposed || controller) return;
      if (document.hidden || pendingTrackMutationsRef.current > 0 || foregroundRead.current === loadGenRef.current) {
        schedule();
        return;
      }
      const gen = loadGenRef.current;
      const request = new AbortController();
      controller = request;
      void readTracks(id, trackState, request.signal)
        .then((read) => {
          if (!request.signal.aborted && gen === loadGenRef.current) {
            if (read.download === trackState.download && read.etag === trackState.etag) {
              // A 304 also confirms the rows after a failed details reload.
              editBase.current = trackState;
              return;
            }
            // Keep the displayed ETag during a slow poll. Once a replacement
            // is queued, edits must wait for its render to use a tag again.
            editBase.current = undefined;
            setTrackState((previous) => previous === trackState ? applyRead(previous, read) : previous);
          }
        })
        .catch(() => {
          // A failed poll leaves the confirmed snapshot in place.
        })
        .finally(() => {
          if (controller !== request) return;
          controller = null;
          schedule();
        });
    };
    schedule();
    document.addEventListener("visibilitychange", refresh);
    return () => {
      disposed = true;
      window.clearTimeout(timer);
      document.removeEventListener("visibilitychange", refresh);
      controller?.abort();
    };
  }, [id, autoDownload, snapshot, trackState]);

  // All hooks must run unconditionally — keep them above every early return so
  // an error/loading state never changes the hook count between renders.
  // What the table shows; the play queue follows this order too.
  const q = searchQuery.trim().toLowerCase();
  const { titleKeys, searchKeys } = usePlaylistTrackKeys(tracks, sortKey, q);
  const sortedTracks = useMemo(() => {
    const titleKeyOf = (t: PlaylistTrackEntry) => titleKeys!.get(t)!;
    return sortForDisplay(tracks ?? [], sortKey, sortAsc, (a, b) =>
      compareSortableTracks(a, b, sortKey, titleKeyOf),
    );
  }, [tracks, sortKey, sortAsc, titleKeys]);
  const queue = useMemo(() => sortedTracks.map(toQueueItem), [sortedTracks]);
  const queueById = useMemo(() => {
    const map = new Map<string, TrackListItem>();
    for (const item of queue) map.set(item.id, item);
    return map;
  }, [queue]);
  // Header art follows the saved order so re-sorting doesn't swap the cover.
  const firstCoverTrack = useMemo(() => {
    const base = tracks ?? [];
    const entry = base.find((t) => t.album_id) ?? base[0];
    return entry ? toQueueItem(entry) : null;
  }, [tracks]);
  const filteredTracks = useMemo(
    () =>
      q
        ? sortedTracks.filter((t) => searchKeys!.get(t)!.includes(q))
        : sortedTracks,
    [sortedTracks, q, searchKeys],
  );

  // With nothing to show, the error is the page; otherwise (a cached or
  // listed playlist, a failed refresh or action) it sits under the header.
  if (error && (gone || !playlist)) {
    return (
      <div className="view">
        <ErrorBanner message={error} />
      </div>
    );
  }

  if (!playlist) {
    return (
      <div className="view">
        <LoadingState />
      </div>
    );
  }

  const permissions = playlistPermissions(playlist, me);
  const { role } = permissions;
  const canEdit = permissions.canEditTracks;
  const hasSettings =
    permissions.canEditDetails || permissions.canToggleTidalAutoDownload;
  // Rows name who added them on a shared playlist, or once anyone but the
  // owner has (a playlist made private keeps its collaborators' tracks).
  const showAddedBy =
    playlist.visibility === "collaborative" ||
    (tracks ?? []).some(
      (t) => t.added_by_id != null && t.added_by_id !== playlist.owner_id,
    );

  // After a failed action, reload anyway (the action may have superseded a
  // pending load), then report the action's error, which a successful reload
  // would otherwise clear.
  const failAction = async (err: unknown, fallback: string) => {
    await load();
    setError(errorMessage(err, fallback));
  };

  // Track mutations only reconcile rows; playlist details and collaborators
  // do not need another read. Later edits queue behind earlier ones instead
  // of being dropped. If one fails, the edits queued behind it were computed
  // from rows that no longer match the server, so they're discarded and the
  // page reloads once the queue drains.
  const commitTracks = (next: PlaylistTrackEntry[], mutate: () => Promise<string | void>, fallback: string) => {
    if (!id) return Promise.resolve();
    const epoch = trackMutationEpochRef.current;
    pendingTrackMutationsRef.current += 1;
    invalidateLoads();
    trackMutationGenRef.current = loadGenRef.current;
    const optimistic = trackState.optimistic ?? {};
    setTrackState((previous) => ({ tracks: next, download: previous.download, optimistic }));
    const run = async () => {
      let confirmedEtag: string | void = undefined;
      // Still sent after navigating away: the edit was the user's intent.
      if (epoch !== trackMutationEpochRef.current || trackMutationErrorRef.current !== null) {
        trackMutationErrorRef.current ??= fallback;
      } else {
        try {
          confirmedEtag = await mutate();
        } catch (err) {
          trackMutationEpochRef.current += 1;
          trackMutationErrorRef.current = errorMessage(err, fallback);
        }
      }
      pendingTrackMutationsRef.current -= 1;
      if (pendingTrackMutationsRef.current > 0) return;
      const failure = trackMutationErrorRef.current;
      trackMutationErrorRef.current = null;
      if (routeIdRef.current !== id) {
        // A revisit may have edited these rows again. Invalidate those
        // edits too, but keep any independent or verified snapshot.
        if (failure === null) return;
        failedEdits.add(optimistic);
        const current = readCache<CachedPlaylist>(cacheKey(id));
        if (current?.optimistic !== optimistic) return;
        if (current === cacheEntry.current) {
          dropCache(cacheKey(id));
        } else {
          // A second visit saved details without verifying the failed rows.
          const { playlist, collabs, detailsRead } = current;
          writeCache(cacheKey(id), { playlist, collabs, detailsRead, tracks: null });
        }
        return;
      }
      if (failure !== null) {
        await load();
        // Edits made while this reload was out still saw the failed rows.
        trackMutationEpochRef.current += 1;
        setError(failure);
        return;
      }
      // A details action reloaded while edits were pending (its load left
      // the rows alone), or an edit superseded the mount load: read
      // everything again after the last edit.
      if (loadGenRef.current !== trackMutationGenRef.current || !fullLoadDoneRef.current) {
        await load();
        return;
      }
      let rows = next;
      if (confirmedEtag) {
        const etag = confirmedEtag;
        setTrackState((previous) => previous.tracks === next ? { ...previous, etag, optimistic: undefined } : previous);
      } else {
        const gen = loadGenRef.current;
        foregroundRead.current = gen;
        try {
          const fresh = await readTracks(id);
          if (gen !== loadGenRef.current || pendingTrackMutationsRef.current > 0 || routeIdRef.current !== id) return;
          setTrackState((previous) => applyRead(previous, fresh));
          rows = fresh.tracks;
        } catch {
          // The edits went through. Keep the optimistic rows without an ETag.
          return;
        } finally {
          if (foregroundRead.current === gen) foregroundRead.current = undefined;
        }
      }
      updatePlaylists((listed) => listed?.map((row) => row.id === id ? { ...row, cover: coverFor(rows) } : row) ?? listed);
      setError(null);
    };
    const job = trackMutationsRef.current.then(run);
    trackMutationsRef.current = job.catch(() => {});
    return job;
  };
  const onRemove = async (position: number) => {
    if (!id || !tracks) return;
    const next = removePlaylistEntry(tracks, position);
    // Someone else's edit may have moved the entries since: say which is meant.
    const track = tracks.find((entry) => entry.position === position)?.db_track_id;
    // Capture before the optimistic edit clears the tag. A queued edit is
    // based on unconfirmed rows, so the queue still ends with one read.
    const base = track && editBase.current === trackState ? trackState.etag : undefined;
    await commitTracks(next, async () => {
      const receipt = await api.removePlaylistTrack(id, position, { base, track });
      if (base && typeof receipt?.etag === "string") return receipt.etag.trim();
    }, "Failed to remove track.");
  };
  const onReorder = async (from: number, to: number) => {
    if (!id || !tracks || from === to) return;
    const next = movePlaylistEntry(tracks, from, to);
    await commitTracks(next, () => api.reorderPlaylist(id, next.map((track) => track.track_id)), "Failed to reorder tracks.");
  };

  // Dragging only makes sense against the saved order with nothing filtered
  // out — otherwise row indices wouldn't map to server positions.
  const canReorder = canEdit && sortKey === "custom" && q.length === 0;

  const onToggleAutoDownload = async () => {
    if (!id || savingAutoDownload) return;
    const next = !autoDownload;
    invalidateLoads();
    setSavingAutoDownload(true);
    try {
      await api.setPlaylistTidalAutoDownload(id, next);
      setPlaylist((p) => (p ? { ...p, tidal_auto_download: next } : p));
      // The load this may have superseded still has to happen.
      void load();
    } catch (err) {
      await failAction(err, "Failed to update TIDAL auto-download.");
    } finally {
      setSavingAutoDownload(false);
    }
  };

  const onSaveDetails = async (details: PlaylistDetailsPayload) => {
    if (!id) return;
    invalidateLoads();
    try {
      await api.updatePlaylist(id, details);
    } catch (err) {
      // The load this superseded still has to happen.
      void load();
      throw err;
    }
    // Show the new details right away, then reload (which also updates the
    // sidebar row).
    setPlaylist((p) => (p ? { ...p, ...details } : p));
    await load();
  };

  const pickCover = () => coverInputRef.current?.click();

  // Cover changes apply at once (like the TIDAL switch), from Settings or by
  // clicking the header art.
  const changeCover = async (change: () => Promise<Playlist>, fallback: string) => {
    if (!id || savingCover) return;
    invalidateLoads();
    setSavingCover(true);
    try {
      const updated = await change();
      setPlaylist((p) => (p ? { ...p, custom_cover: updated.custom_cover } : p));
      // Also brings the sidebar row and cards up to date.
      void load();
    } catch (err) {
      await failAction(err, fallback);
    } finally {
      setSavingCover(false);
    }
  };

  const onCoverFile = (file: File) => {
    if (!id) return;
    const tooLarge = playlistCoverSizeError(file.size);
    if (tooLarge) {
      setError(tooLarge);
      return;
    }
    void changeCover(() => api.setPlaylistCover(id, file), "Couldn't use that image.");
  };

  const onRemoveCover = () => {
    if (!id) return;
    void changeCover(() => api.removePlaylistCover(id), "Failed to remove the cover.");
  };

  // The owner renames from the title: it opens Settings on the name field.
  const openSettingsOnName = () => {
    setTab("settings");
    requestAnimationFrame(() => {
      nameInputRef.current?.focus();
      nameInputRef.current?.select();
    });
  };

  // Gone from the sidebar, the Playlists page and the cache before we land
  // there, rather than whenever a refetch succeeds.
  const leavePlaylist = () => {
    invalidateLoads();
    dropCache(cacheKey(id));
    updatePlaylists((rows) => rows?.filter((p) => p.id !== id) ?? rows);
    navigate("/playlists", { replace: true });
  };

  // The playlist as the delete and leave confirmations show it.
  const subject = (): ConfirmSubject => ({
    art: {
      cover: playlist.custom_cover
        ? playlistCoverUrl(playlist.id, playlist.custom_cover, SUBJECT_ART_SIZE)
        : firstCoverTrack && trackCoverUrl(firstCoverTrack, SUBJECT_ART_SIZE),
      label: playlist.name,
    },
    name: playlist.name,
    detail: [tracks && pluralize(tracks.length, "track"), playlistSubtitle(playlist)]
      .filter(Boolean)
      .join(" · "),
  });

  const onDelete = async () => {
    if (
      !id ||
      !(await confirm({
        title: "Delete this playlist?",
        message:
          playlist.visibility === "collaborative"
            ? "Its collaborators lose it too. Its tracks stay in your library."
            : "Its tracks stay in your library.",
        subject: subject(),
        confirmLabel: "Delete",
        confirmIcon: TrashIcon,
      }))
    )
      return;
    try {
      await api.deletePlaylist(id);
      leavePlaylist();
    } catch (err) {
      setError(errorMessage(err, "Failed to delete."));
    }
  };

  return (
    <div className="view" style={{ display: "grid", gap: 18 }}>
      {permissions.canChangeCover && (
        <input
          ref={coverInputRef}
          type="file"
          accept="image/jpeg,image/png,image/webp"
          hidden
          onChange={(e) => {
            const file = e.target.files?.[0];
            // Cleared so picking the same file again still fires a change.
            e.target.value = "";
            if (file) onCoverFile(file);
          }}
        />
      )}
      <ListPageHeader
        kind={
          <>
            {playlist.visibility === "collaborative" ? (
              <span
                style={{ display: "inline-flex", alignItems: "center", gap: 4 }}
              >
                <UsersIcon className="size-3" /> Collaborative
              </span>
            ) : (
              <span
                style={{ display: "inline-flex", alignItems: "center", gap: 4 }}
              >
                <LockClosedIcon className="size-3" /> Private
              </span>
            )}
            {role && role !== "owner" && (
              <>
                <span style={{ margin: "0 8px" }}>·</span>
                <span>{role}</span>
              </>
            )}
          </>
        }
        title={
          permissions.canEditDetails ? (
            <button
              type="button"
              className="detail-title-edit"
              title="Edit details"
              onClick={openSettingsOnName}
            >
              {playlist.name}
            </button>
          ) : (
            playlist.name
          )
        }
        description={playlist.description || undefined}
        art={
          <PlaylistHeaderArt
            src={
              playlist.custom_cover
                ? playlistCoverUrl(playlist.id, playlist.custom_cover, HEADER_ART_SIZE)
                : firstCoverTrack
                  ? trackCoverUrl(firstCoverTrack, HEADER_ART_SIZE)
                  : null
            }
            // Plain art until the tracks say whether there's a cover, rather
            // than a note that gets swapped for one.
            showFallbackIcon={tracks !== null}
            onPick={permissions.canChangeCover ? pickCover : undefined}
            saving={savingCover}
          />
        }
        meta={
          <>
            <span>
              {tracks === null ? "—" : pluralize(tracks.length, "track")}
            </span>
            {tracks && tracks.length > 0 && (
              <>
                <span className="dot" />
                <span>
                  {fmtTotalMs(tracks.reduce((s, t) => s + t.duration_ms, 0))}
                </span>
              </>
            )}
            {autoDownload && queuedTidal > 0 && (
              <>
                <span className="dot" />
                <span>{queuedTidal} queued for download</span>
              </>
            )}
          </>
        }
        actions={
          <>
            <PlayListButton tracks={queue} disabled={!tracks || tracks.length === 0}>
              Play all
            </PlayListButton>
            {canEdit && (
              <Button
                // The dialog marks tracks already in the playlist; until they
                // load it would offer them again as duplicates.
                disabled={tracks === null}
                onClick={() => setShowAddDialog(true)}
                leadingIcon={<PlusIcon className="size-4" />}
              >
                Add tracks
              </Button>
            )}
          </>
        }
      />

      {error && <ErrorBanner message={error} />}

      <div className="playlist-toolbar">
        <SegmentedControl
          value={tab}
          onChange={setTab}
          options={[
            { value: "tracks", label: "Tracks" },
            ...(permissions.canSeeCollaborators
              ? [
                  {
                    value: "collaborators",
                    label: (
                      <>
                        Collaborators
                        {collabs.length > 0 && (
                          <span
                            className="mono"
                            style={{ color: "var(--muted-foreground)", marginLeft: 4 }}
                          >
                            {collabs.length}
                          </span>
                        )}
                      </>
                    ),
                  } satisfies SegmentedOption<Tab>,
                ]
              : []),
            ...(hasSettings
              ? [{ value: "settings", label: "Settings" } satisfies SegmentedOption<Tab>]
              : []),
          ]}
        />
        <div className="playlist-toolbar-spacer" />
        {tab === "tracks" && tracks && tracks.length > 1 && (
          <div
            className="toolbar-group playlist-sort-controls"
            role="group"
            aria-label="Track list options"
          >
            <div
              id={PLAYLIST_SELECTION_CONTROLS_ID}
              className="track-selectbar-host"
            />
            <span className="toolbar-group-sep" aria-hidden="true" />
            <Select
              value={sortKey}
              onChange={(next) => {
                if (next !== sortKey) setSortAsc(SORT_DEFAULT_ASC[next]);
                setSortKey(next);
              }}
              options={SORT_OPTIONS}
              variant="toolbar"
              aria-label="Sort playlist"
            />
            {sortKey !== "custom" && (
              <Button
                variant="ghost"
                onClick={() => setSortAsc((asc) => !asc)}
                aria-label={
                  sortAsc
                    ? "Sorted ascending, switch to descending"
                    : "Sorted descending, switch to ascending"
                }
              >
                {sortAsc ? (
                  <ArrowUpIcon className="size-3.5" />
                ) : (
                  <ArrowDownIcon className="size-3.5" />
                )}
              </Button>
            )}
          </div>
        )}
        {tab === "tracks" && (
          <SearchInput
            ref={searchInputRef}
            className="playlist-search"
            value={searchQuery}
            onChange={(e) => setSearchQuery(e.target.value)}
            onClear={() => setSearchQuery("")}
            placeholder="Search this playlist"
            aria-label="Search this playlist"
          />
        )}
      </div>

      {/* Collaborators land with the tracks, so both tabs wait on them. */}
      {tab !== "settings" && tracks === null && !error && <LoadingState />}
      {tab === "tracks" && tracks && (
        <PlaylistTracksPanel
          tracks={filteredTracks}
          totalCount={tracks.length}
          searchActive={q.length > 0}
          searchQuery={searchQuery}
          queue={queue}
          queueById={queueById}
          canEdit={canEdit}
          showAddedBy={showAddedBy}
          onRemove={onRemove}
          onReorder={canReorder ? onReorder : undefined}
          onPlay={(entry) => {
            const item = queueById.get(entry.track_id);
            if (item) play(item, queue);
          }}
          onToggleFav={(id) => void toggleFav(id)}
          isFav={isFavorite}
          selectionControlsHostId={PLAYLIST_SELECTION_CONTROLS_ID}
        />
      )}

      {tab === "collaborators" && tracks !== null && (
        <CollaboratorsPanel
          playlistId={id!}
          collaborators={collabs}
          permissions={permissions}
          me={me}
          onChanged={load}
          onLeft={leavePlaylist}
          subject={subject}
        />
      )}

      {hasSettings && (
        <PlaylistSettingsPanel
          hidden={tab !== "settings"}
          playlist={playlist}
          permissions={permissions}
          nameInputRef={nameInputRef}
          onSaveDetails={onSaveDetails}
          savingCover={savingCover}
          onPickCover={pickCover}
          onRemoveCover={onRemoveCover}
          autoDownload={autoDownload}
          savingAutoDownload={savingAutoDownload}
          queuedTidal={queuedTidal}
          qualityCheck={download?.tidal_quality_check}
          onCheckQuality={async () => {
            const check = await api.checkPlaylistTidalQuality(playlist.id);
            setTrackState((prior) => ({
              tracks: prior.tracks,
              optimistic: prior.optimistic,
              download: { ...prior.download, tidal_quality_check: check },
            }));
            void load();
            return check;
          }}
          onToggleAutoDownload={() => void onToggleAutoDownload()}
          onDelete={() => void onDelete()}
        />
      )}

      {id && (
        <AddTracksDialog
          open={showAddDialog}
          playlistId={id}
          existingIds={new Set((tracks ?? []).map((t) => t.track_id))}
          onClose={() => setShowAddDialog(false)}
          onAdded={async () => {
            setShowAddDialog(false);
            await load();
          }}
        />
      )}

    </div>
  );
}

/**
 * The playlist's header art. For the owner it's also a button that picks a
 * new cover image, with a hint over the art on hover.
 */
function PlaylistHeaderArt({
  src,
  showFallbackIcon,
  onPick,
  saving,
}: {
  src: string | null;
  showFallbackIcon: boolean;
  onPick?: () => void;
  saving: boolean;
}) {
  const style = src ? { backgroundImage: `url(${src})` } : undefined;
  const fallback = !src && showFallbackIcon && (
    <MusicalNoteIcon
      className="size-12"
      style={{ color: "var(--muted-foreground)" }}
    />
  );
  if (!onPick) {
    return (
      <div className="detail-art" style={style}>
        {fallback}
      </div>
    );
  }
  return (
    <button
      type="button"
      className="detail-art detail-art-edit"
      style={style}
      onClick={onPick}
      disabled={saving}
      aria-label="Choose cover image"
    >
      {fallback}
      <span className="detail-art-edit-hint" aria-hidden="true">
        <ImageUpIcon className="size-5" />
        {saving ? "Uploading…" : "Choose image"}
      </span>
    </button>
  );
}
