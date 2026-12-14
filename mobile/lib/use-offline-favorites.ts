import { useMemo, useSyncExternalStore } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import type { TrackListItem } from "@music-library/core";
import { favoriteSummaryOptions } from "../context/favorites";
import { downloadStore } from "./downloads/download-store";
import { downloadedTracksSnapshot } from "./downloads/downloaded-tracks";
import { knownFavorites } from "./favorite-data";
import { useIsOffline } from "./offline-mode";

const noSubscription = () => () => {};

/** A user who has only visited Home still has playable favorites offline.
 * Keep this partial list out of the full metadata cache. */
export function useOfflineFavorites(
  userId: string | undefined,
  full: TrackListItem[] | undefined,
  enabled = true,
): TrackListItem[] | undefined {
  const offline = useIsOffline();
  const client = useQueryClient();
  const fallback = !!userId && enabled && offline && !full;
  const summary = useQuery({
    ...favoriteSummaryOptions(client, userId),
    enabled: false,
    subscribed: fallback,
  });
  const read = () => fallback ? downloadedTracksSnapshot(downloadStore).tracks : undefined;
  const downloaded = useSyncExternalStore(fallback ? downloadStore.subscribe : noSubscription, read, read);
  return useMemo(
    () => downloaded && summary.data ? knownFavorites(summary.data, downloaded) : full,
    [downloaded, full, summary.data],
  );
}
