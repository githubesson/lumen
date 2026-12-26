import { useAuth } from "../context/Auth";
import { memo, Suspense, useCallback, useState } from "react";
import { useSearchParams } from "react-router-dom";
import { Play as PlayIcon } from "lucide-react";
import {
  api,
  isSearchType,
  type SearchType,
  trackListArtUrl,
  type Album,
  type Artist,
  type Page,
  type TrackListItem,
} from "../api";
import { displayText } from "../lib/format";
import { withoutLibraryDrill } from "../lib/libraryDrill";
import type { EntityTarget } from "@music-library/core/entity-target";
import TrackList from "../components/TrackList";
import CoverArt from "../components/CoverArt";
import ErrorBanner from "../components/ErrorBanner";
import EmptyState from "../components/EmptyState";
import LoadingState from "../components/LoadingState";
import ListMeta from "../components/list/ListMeta";
import LoadMoreSentinel from "../components/list/LoadMoreSentinel";
import PageHeader from "../components/PageHeader";
import { useTrackContextMenu } from "../lib/useTrackContextMenu";
import BrowseToolbar from "../components/library/BrowseToolbar";
import { UploadDialog, uploadDialogChunk } from "../components/lazyDialogs";
import { openWhenLoaded } from "../lib/lazyChunk";
import { TrackSelectionToolbarPlaceholder } from "../components/TrackSelectionToolbar";
import { usePlayerControls } from "../context/Player";
import {
  usePaginatedList,
  type PageRequest,
} from "../lib/usePaginatedList";
import { AlbumCard, ArtistCard } from "./library/EntityCards";
import SearchResults from "./library/SearchResults";
import GridView from "./library/GridView";
import { useTrackGrid } from "./library/useTrackGrid";
import {
  ArtistDetailView,
  TidalArtistDetailView,
} from "./library/ArtistDetail";
import {
  AlbumDetailView,
  TidalAlbumDetailView,
} from "./library/LibraryDetail";


const POLL_INTERVAL_MS = 15 * 60 * 1000;
const LIBRARY_SELECTION_CONTROLS_ID = "library-track-selection-controls";

type View = "tracks" | "artists" | "albums";
type SortKey = "recent" | "title" | "artist" | "album" | "duration";

function isView(v: string | null): v is View {
  return v === "tracks" || v === "artists" || v === "albums";
}

const SEARCH_TYPE_FOR_VIEW: Record<View, SearchType> = {
  tracks: "track",
  albums: "album",
  artists: "artist",
};
const VIEW_FOR_SEARCH_TYPE: Record<Exclude<SearchType, "all">, View> = {
  track: "tracks",
  album: "albums",
  artist: "artists",
};

export default function Library() {
  const [params, setParams] = useSearchParams();
  const typeParam = params.get("type");
  // A link with a search type but no tab (the command palette's "all
  // results") opens on that type's tab.
  const view: View = isView(params.get("view"))
    ? (params.get("view") as View)
    : isSearchType(typeParam) && typeParam !== "all"
      ? VIEW_FOR_SEARCH_TYPE[typeParam]
      : "tracks";
  const albumID = params.get("album");
  const tidalAlbumID = params.get("tidalAlbum");
  const artistID = params.get("artist");
  const tidalArtistID = params.get("tidalArtist");
  // Search looks for what the open tab lists unless a type was picked.
  const searchType: SearchType = isSearchType(typeParam) ? typeParam : SEARCH_TYPE_FOR_VIEW[view];
  const query = params.get("q") ?? "";

  const applyView = (next: URLSearchParams, v: View) => {
    if (v === "tracks") next.delete("view");
    else next.set("view", v);
  };

  // Picking a type also moves to its tab, so clearing the search lands on
  // the list you were searching.
  const setSearchType = (type: SearchType) => {
    const next = new URLSearchParams(params);
    next.set("type", type);
    applyView(next, type === "all" ? view : VIEW_FOR_SEARCH_TYPE[type]);
    setParams(next, { replace: true });
  };

  const setView = (v: View) => {
    const next = new URLSearchParams(params);
    applyView(next, v);
    next.delete("type");
    next.delete("album");
    next.delete("artist");
    setParams(next, { replace: true });
  };

  const setQuery = (q: string) => {
    const next = new URLSearchParams(params);
    if (q) {
      next.set("q", q);
    } else {
      next.delete("q");
      // Stay on the tab (it may only have come from the type), and let the
      // next search start from it again.
      applyView(next, view);
      next.delete("type");
    }
    setParams(next, { replace: true });
  };

  const openAlbum = (target: EntityTarget) => {
    const next = new URLSearchParams(params);
    // Only one album param at a time: the library album view wins when both
    // are set, which would strand a jump from it to its TIDAL release. A
    // TIDAL album keeps the TIDAL artist it was opened from, whose releases
    // list its other versions.
    if (target.kind === "tidal") {
      next.delete("album");
      next.set("tidalAlbum", target.id);
    } else {
      next.delete("tidalArtist");
      next.delete("tidalAlbum");
      next.set("album", target.id);
    }
    setParams(next);
  };

  // A version swaps the page in place, like a tab. The artist listing the
  // versions goes into the URL, so the next version's page has them from
  // its first frame even when this one only learned the artist on load.
  const openVersion = (id: string, artistId: string) => {
    const next = new URLSearchParams(params);
    next.set("tidalAlbum", id);
    next.set("tidalArtist", artistId);
    setParams(next, { replace: true });
  };

  const openArtist = (target: EntityTarget, name?: string) => {
    const next = new URLSearchParams(params);
    if (target.kind === "tidal") {
      next.set("tidalArtist", target.id);
      if (name) next.set("artistName", name);
    }
    else next.set("artist", target.id);
    setParams(next);
  };

  const clearDrill = () => setParams(withoutLibraryDrill(params), { replace: true });

  if (albumID) {
    return <AlbumDetailView key={albumID} id={albumID} onBack={clearDrill} />;
  }
  if (tidalAlbumID) {
    return (
      <TidalAlbumDetailView
        key={tidalAlbumID}
        id={tidalAlbumID}
        artistId={tidalArtistID}
        onOpenAlbum={openAlbum}
        onOpenVersion={openVersion}
      />
    );
  }
  if (tidalArtistID) {
    return <TidalArtistDetailView key={tidalArtistID} id={tidalArtistID} name={params.get("artistName") ?? "TIDAL artist"} onOpenAlbum={openAlbum} />;
  }
  if (artistID) {
    return <ArtistDetailView key={artistID} id={artistID} onBack={clearDrill} onOpenAlbum={openAlbum} />;
  }

  return (
    <LibraryBrowse
      view={view}
      query={query}
      searchType={searchType}
      onSearchTypeChange={setSearchType}
      onViewChange={setView}
      onQueryChange={setQuery}
      onOpenAlbum={openAlbum}
      onOpenArtist={openArtist}
    />
  );
}

function LibraryBrowse({
  view,
  query,
  searchType,
  onSearchTypeChange,
  onViewChange,
  onQueryChange,
  onOpenAlbum,
  onOpenArtist,
}: {
  view: View;
  query: string;
  searchType: SearchType;
  onSearchTypeChange: (type: SearchType) => void;
  onViewChange: (v: View) => void;
  onQueryChange: (q: string) => void;
  onOpenAlbum: (target: EntityTarget) => void;
  onOpenArtist: (target: EntityTarget, name?: string) => void;
}) {
  const [displayMode, setDisplayMode] = useState<"grid" | "list">("list");
  const [sort, setSort] = useState<SortKey>("recent");

  return (
    <div className="view">
      <PageHeader title="Library" count={query.trim() ? "Search results" : labelFor(view)} />

      <BrowseToolbar
        view={view}
        query={query}
        searchType={searchType}
        onSearchTypeChange={onSearchTypeChange}
        onViewChange={onViewChange}
        onQueryChange={onQueryChange}
        displayMode={displayMode}
        onDisplayModeChange={setDisplayMode}
        sort={query.trim() ? undefined : sort}
        onSortChange={setSort}
        selectionControlsHostId={LIBRARY_SELECTION_CONTROLS_ID}
      />

      {query.trim() && (
        <SearchResults query={query} type={searchType} onOpenAlbum={onOpenAlbum} onOpenArtist={onOpenArtist} />
      )}
      {!query.trim() && view === "tracks" && (
        <TracksView sort={sort} displayMode={displayMode} />
      )}
      {!query.trim() && view === "albums" && (
        <AlbumsView onOpen={onOpenAlbum} />
      )}
      {!query.trim() && view === "artists" && (
        <ArtistsView onOpen={onOpenArtist} />
      )}
    </div>
  );
}

function labelFor(view: View) {
  switch (view) {
    case "tracks":
      return "Tracks";
    case "albums":
      return "Albums";
    case "artists":
      return "Artists";
  }
}

// Browsing only: a search shows SearchResults instead.
function TracksView({
  sort,
  displayMode,
}: {
  sort: SortKey;
  displayMode: "grid" | "list";
}) {
  const fetcher = useCallback(
    (p: PageRequest): Promise<Page<TrackListItem>> => api.listTracksPage({ ...p, sort }),
    [sort],
  );
  const { items, total, hasMore, loadingMore, error, stale, sentinelRef } = usePaginatedList(
    fetcher,
    "",
    { pageSize: 100, pollIntervalMs: POLL_INTERVAL_MS, resourceKey: sort, keepPrevious: true, cacheKey: "library:tracks" },
  );

  const sorted = items ?? [];
  const showList = items !== null && items.length > 0 && displayMode === "list";

  return (
    <>
      {displayMode === "list" && !showList && (
        <TrackSelectionToolbarPlaceholder hostId={LIBRARY_SELECTION_CONTROLS_ID} />
      )}
      <ListMeta loaded={items?.length ?? null} total={total} unit="track" />
      {error && <ErrorBanner message={error} />}
      <div className="refreshable" aria-busy={stale || undefined} style={{ marginTop: 14 }}>
        {items === null && <LoadingState label="Loading library…" />}
        {items && items.length === 0 && !error && <LibraryEmptyState />}
        {showList && (
          <TrackList
            tracks={sorted}
            queueSource={sorted}
            selectionControlsHostId={LIBRARY_SELECTION_CONTROLS_ID}
          />
        )}
        {items && items.length > 0 && displayMode === "grid" && (
          <TracksGrid tracks={sorted} error={error} />
        )}
        <LoadMoreSentinel
          innerRef={sentinelRef}
          hasMore={hasMore}
          items={items}
          total={total}
          loadingMore={loadingMore}
        />
      </div>
    </>
  );
}

function AlbumsView({
  onOpen,
}: {
  onOpen: (target: EntityTarget) => void;
}) {
  return (
    <GridView<Album>
      fetcher={api.listAlbumsPage}
      cacheKey="library:albums"
      pageSize={60}
      unit="album"
      emptyLabel="No albums found."
      renderCard={(a) => <AlbumCard key={a.id} album={a} onOpen={onOpen} />}
    />
  );
}

function ArtistsView({
  onOpen,
}: {
  onOpen: (target: EntityTarget, name?: string) => void;
}) {
  return (
    <GridView<Artist>
      fetcher={api.listArtistsPage}
      cacheKey="library:artists"
      pageSize={60}
      unit="artist"
      emptyLabel="No artists found."
      renderCard={(a) => <ArtistCard key={a.id} artist={a} onOpen={onOpen} />}
    />
  );
}

const TracksGrid = memo(function TracksGrid({
  tracks,
  error,
}: {
  tracks: TrackListItem[];
  error: string | null;
}) {
  const { bind, menu } = useTrackContextMenu();
  const { ref, cards, hold, measuring, windowed } = useTrackGrid(tracks, error);
  return (
    <div
      ref={ref}
      className="grid-cards track-grid"
      role="list"
      data-windowed={windowed || undefined}
      style={measuring ? { paddingBottom: `calc(${tracks.length} * (var(--row-h) + 1rem))` } : undefined}
    >
      {menu}
      {cards.map(({ index, skipped }) => (
        <TrackCard
          key={tracks[index].id}
          tracks={tracks}
          index={index}
          skipped={skipped}
          bind={bind}
          hold={hold}
        />
      ))}
    </div>
  );
});

// Scrolling a row only needs new covers and the cards whose margin changes.
const TrackCard = memo(function TrackCard({ tracks, index, skipped, bind, hold }: {
  tracks: TrackListItem[];
  index: number;
  skipped: number;
  bind: ReturnType<typeof useTrackContextMenu>["bind"];
  hold: (id: string) => void;
}) {
  const { play } = usePlayerControls();
  const t = tracks[index];
  return (
    <div
      className="card"
      role="listitem"
      aria-posinset={index + 1}
      aria-setsize={tracks.length}
      style={skipped ? { marginTop: skipped } : undefined}
      onFocus={() => hold(t.id)}
      onContextMenu={(event) => {
        hold(t.id);
        bind(t, { queue: tracks })(event);
      }}
    >
      <CoverArt
        className="card-art"
        src={trackListArtUrl(t, 384)}
        label={t.album_title || t.title}
      >
        <button
          type="button"
          className="card-play"
          onClick={() => play(t, tracks)}
          aria-label={`Play ${t.title}`}
        >
          <PlayIcon className="size-4" />
        </button>
      </CoverArt>
      <div>
        <div className="card-title">{displayText(t.title)}</div>
        <div className="card-sub">{displayText(t.artist, "Unknown artist")}</div>
        {t.source === "tidal" && (
          <div>
            <span className="badge" style={{ marginTop: 6 }}>
              TIDAL
            </span>
          </div>
        )}
      </div>
    </div>
  );
});

function LibraryEmptyState() {
  const [uploadOpen, setUploadOpen] = useState(false);
  const [uploadLoaded, setUploadLoaded] = useState(false);
  const { me } = useAuth();
  return (
    <>
      <EmptyState title="Your library is empty." hint={
        <>
          Drop audio files into a watched folder on the server, or{" "}
          <button type="button" className="section-link" style={{ color: "var(--primary)" }} onClick={() => openWhenLoaded(uploadDialogChunk, () => { setUploadLoaded(true); setUploadOpen(true); })}>
            upload them
          </button>. New files are ingested automatically.
        </>
      } />
      {uploadLoaded && <Suspense fallback={null}><UploadDialog open={uploadOpen} isAdmin={me?.role === "admin"} onClose={() => setUploadOpen(false)} /></Suspense>}
    </>
  );
}
