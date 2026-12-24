import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  mergeSearchWarnings,
  SEARCH_DEBOUNCE_MS,
  TIDAL_SEARCH_DEBOUNCE_MS,
  type Page,
  type SearchResult,
  type SearchType,
} from "../../api";
import type { EntityTarget } from "@music-library/core/entity-target";
import { usePaginatedList, type PageRequest } from "../../lib/usePaginatedList";
import TrackList from "../../components/TrackList";
import HoldRow from "../../components/HoldRow";
import ErrorBanner from "../../components/ErrorBanner";
import EmptyState from "../../components/EmptyState";
import LoadingState from "../../components/LoadingState";
import LoadMoreSentinel from "../../components/list/LoadMoreSentinel";
import { Button } from "../../components/Button";
import { AlbumCard, ArtistCard } from "./EntityCards";

export default function SearchResults({
  query,
  type,
  onOpenAlbum,
  onOpenArtist,
}: {
  query: string;
  type: SearchType;
  onOpenAlbum: (target: EntityTarget) => void;
  onOpenArtist: (target: EntityTarget, name?: string) => void;
}) {
  // Tagged with the search it came from: results stay mounted across
  // queries, and an old warning mustn't read as the new search's.
  const [taggedWarnings, setWarnings] = useState<{ search: string; warnings: string[] }>({
    search: "",
    warnings: [],
  });
  const fetcher = useCallback(
    async ({ onPartial, ...params }: PageRequest<SearchResult>): Promise<Page<SearchResult>> => {
      if (!params.q) return { items: [], total: 0, nextOffsets: {} };
      const result = await api.searchPage({
        ...params,
        type,
        onLocal: onPartial,
        tidalDelayMs: TIDAL_SEARCH_DEBOUNCE_MS - SEARCH_DEBOUNCE_MS,
      });
      const search = `${type}\u0000${params.q}`;
      if (!params.signal.aborted)
        setWarnings((previous) => ({
          search,
          warnings: mergeSearchWarnings(
            params.offset === 0 || previous.search !== search ? null : previous.warnings,
            result.warnings,
          ),
        }));
      return result;
    },
    [type],
  );
  const warning =
    taggedWarnings.search === `${type}\u0000${query.trim()}`
      ? taggedWarnings.warnings.join(" ") || null
      : null;
  const { items, total, hasMore, loadingMore, partial, error, stale, sentinelRef, reload } =
    usePaginatedList(fetcher, query, { pageSize: 25, resourceKey: type, keepPrevious: true });
  const tracks = useMemo(() =>
    items?.flatMap((result) =>
      result.type === "track" ? [result.item] : [],
    ) ?? [], [items]);
  const albums = useMemo(() =>
    items?.flatMap((result) =>
      result.type === "album" ? [result.item] : [],
    ) ?? [], [items]);
  const artists = useMemo(() =>
    items?.flatMap((result) =>
      result.type === "artist" ? [result.item] : [],
    ) ?? [], [items]);
  // The debounced query is still blank for a beat after the first keystroke,
  // and a stale empty page (a type with no hits) says nothing about the next
  // query, so both show as loading rather than "No matching results".
  const searching =
    items === null || !query.trim() || (stale && items.length === 0);
  // TIDAL's results land among the library's. What the pointer has moved to,
  // or has keyboard focus, stays put meanwhile.
  const rootRef = useRef<HTMLDivElement>(null);
  const aimed = useRef(false);
  useEffect(() => { aimed.current = false; }, [type, query]);
  const heldRow = () => {
    const root = rootRef.current;
    const hovered = aimed.current ? [...(root?.querySelectorAll<HTMLElement>(":hover") ?? [])].pop() : undefined;
    const focused = document.activeElement;
    return hovered ?? (focused instanceof HTMLElement && root?.contains(focused) ? focused : null);
  };
  return (
    <HoldRow search={`${type} ${query}`} settling={partial} row={heldRow} scroller=".content">
      <div
        ref={rootRef}
        onPointerMove={() => { aimed.current = true; }}
        className="refreshable"
        aria-busy={(stale && !searching) || undefined}
        style={{ display: "grid", gridTemplateColumns: "minmax(0, 1fr)", gap: 18, marginTop: 18 }}
      >
        {error && <ErrorBanner message={error} />}
        {warning && <ErrorBanner message={warning} />}
        {(error || warning) && (
          <div>
            <Button onClick={() => void reload()}>Retry search</Button>
          </div>
        )}
        {searching && <LoadingState label="Searching…" />}
        {!searching && items.length === 0 && !error && !warning && (
          <EmptyState
            title="No matching results."
            hint="Try another search or type."
          />
        )}
        {artists.length > 0 && (
          <section aria-label="Artists">
            <h2>Artists</h2>
            <div className="grid-cards">
              {artists.map((artist) => (
                <ArtistCard
                  key={artist.id}
                  artist={artist}
                  onOpen={onOpenArtist}
                />
              ))}
            </div>
          </section>
        )}
        {albums.length > 0 && (
          <section aria-label="Albums">
            <h2>Albums</h2>
            <div className="grid-cards">
              {albums.map((album) => (
                <AlbumCard key={album.id} album={album} onOpen={onOpenAlbum} />
              ))}
            </div>
          </section>
        )}
        {tracks.length > 0 && (
          <section aria-label="Songs">
            <h2>Songs</h2>
            <TrackList tracks={tracks} queueSource={tracks} />
          </section>
        )}
        <LoadMoreSentinel
          innerRef={sentinelRef}
          hasMore={hasMore}
          items={items}
          total={total}
          loadingMore={loadingMore || partial}
        />
      </div>
    </HoldRow>
  );
}
