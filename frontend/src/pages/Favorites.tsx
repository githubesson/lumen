import { useEffect, useMemo } from "react";
import { Heart as HeartIcon, Play as PlayIcon } from "lucide-react";
import { Button } from "../components/Button";
import TrackList from "../components/TrackList";
import ListPageHeader from "../components/ListPageHeader";
import ErrorBanner from "../components/ErrorBanner";
import EmptyState from "../components/EmptyState";
import LoadingState from "../components/LoadingState";
import { useFavorites } from "../context/Favorites";
import { usePlayerControls } from "../context/Player";
import { usePlayFromList } from "@music-library/core/player/play-list";
import { pluralize } from "../lib/format";

export default function Favorites() {
  const { play } = usePlayerControls();
  // The favorites context loaded the start of this list at sign-in: show it at
  // once and refresh it behind. The rest loads as it's scrolled to, played or
  // selected. Empty while loading, or after a failed load, means not known yet
  // -- not "no favorites".
  const favorites = useFavorites();
  const { error, hasMore, loadAll, loadTo, refresh, total } = favorites;
  const tracks =
    (favorites.loading || favorites.error) && favorites.tracks.length === 0
      ? null
      : favorites.tracks;
  const rest = hasMore ? loadAll : undefined;
  const partial = useMemo(() => ({ total, loadTo, loadAll: rest }), [total, loadTo, rest]);
  const { playTrack } = usePlayFromList(play, favorites.tracks, rest);
  const first = tracks?.find((track) => !track.unavailable);
  useEffect(() => {
    void refresh();
  }, [refresh]);

  const hero = useMemo(() => tracks?.[0] ?? null, [tracks]);

  return (
    <div className="view" style={{ display: "grid", gap: 18 }}>
      <ListPageHeader
        kind="Collection"
        title="Favorites"
        heroTrack={hero}
        fallbackIcon={
          <HeartIcon className="size-12" style={{ color: "var(--muted-foreground)" }} />
        }
        meta={
          <>
            <span>{total !== null ? pluralize(total, "track") : "—"}</span>
            <span className="dot" />
            <span>most recently favorited first</span>
          </>
        }
        actions={
          <Button
            variant="primary"
            disabled={!first}
            onClick={() => first && playTrack(first)}
            leadingIcon={<PlayIcon className="size-4" />}
          >
            Play all
          </Button>
        }
      />

      {error && <ErrorBanner message={error} />}
      {tracks && (
        <TrackList
          tracks={tracks}
          partial={partial}
          emptyState={
            <EmptyState
              title="No favorites yet."
              hint="Click the heart next to any track to add it here."
            />
          }
        />
      )}
      {favorites.loadingMore && <LoadingState label="Loading more…" />}
      {error && hasMore && (
        <Button style={{ justifySelf: "center" }} onClick={() => void refresh()}>
          Retry
        </Button>
      )}
    </div>
  );
}
