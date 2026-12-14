import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Alert, RefreshControl, ScrollView, View } from "react-native";
import { onlineManager, useQuery, useQueryClient } from "@tanstack/react-query";
import { Stack, useFocusEffect, useRouter } from "expo-router";
import * as Haptics from "expo-haptics";
import {
  api,
  errorMessage,
  playsById,
  replayAlbumTarget,
  replayRequest,
  startShuffledListPlayback,
  useAuth,
  useLocalDay,
  type Period,
  type ReplayData,
  type ReplayAlbum,
  type TrackListItem,
} from "@music-library/core";
import { usePlayFromList } from "@music-library/core/player/play-list";
import { EmptyState } from "../../../components/empty-state";
import {
  useBottomDockInset,
  useDockScrollHandler,
} from "../../../components/dock/dock-context";
import { BrowseLinksCard } from "../../../components/library/browse-links-card";
import { HorizontalShelf } from "../../../components/horizontal-shelf";
import { Section } from "../../../components/section";
import { RankedTrackRow } from "../../../components/library/ranked-track-row";
import { ResumeCard } from "../../../components/library/resume-card";
import { DeferredShelf, useShelfViewport } from "../../../components/library/deferred-shelf";
import { AlbumTile, TrackTile, SHELF_TILE_SIZE } from "../../../components/library/shelf-tiles";
import { WelcomeCard } from "../../../components/library/welcome-card";
import { MixShelf, useDiscovery } from "../../../components/library/discovery";
import { useIsOffline } from "../../../lib/offline-mode";
import { useRoom, usePlayTrack } from "../../../context/player";
import { downloadStore } from "../../../lib/downloads";
import { downloadedTracksSnapshot } from "../../../lib/downloads/downloaded-tracks";
import { knownFavorites, type FavoriteSummary } from "../../../lib/favorite-data";
import { rediscoverAlbums } from "../../../lib/home-rediscover";
import { favoritesQueryOptions, useFavoriteShelf } from "../../../context/favorites";
import { subscribeAppActive } from "../../../lib/app-resume";
import { qk } from "../../../lib/query-keys";
import { QUERY_STALE_TIME } from "../../../lib/query-policy";
import { listPlaybackQueue } from "../../../lib/use-play-queue";
import { usePullToRefresh } from "../../../lib/use-pull-to-refresh";
import { useTheme } from "../../../theme/theme";

function greetingForNow(): string {
  const h = new Date().getHours();
  if (h < 5) return "Up late?";
  if (h < 12) return "Good morning";
  if (h < 17) return "Good afternoon";
  return "Good evening";
}

const LAST_30_DAYS: Period = { kind: "last-30" };

// ── Screen ──────────────────────────────────────────────────────────────────

export default function HomeScreen() {
  const theme = useTheme();
  const router = useRouter();
  const dockInset = useBottomDockInset();
  const dockScroll = useDockScrollHandler();
  const { viewport, onScroll } = useShelfViewport(dockScroll.onScroll);
  const client = useQueryClient();
  const { me } = useAuth();
  const userId = me?.id;
  const play = usePlayTrack();
  const room = useRoom();
  const offline = useIsOffline();
  const { data: discovery, refetch: refetchDiscovery, isError: discoveryFailed } = useDiscovery();
  // Greeting is fixed for the lifetime of the screen so the large title
  // doesn't flip mid-session while the user is looking at it.
  const [greeting] = useState(greetingForNow);

  const recentQuery = useQuery({
    queryKey: qk.recent(userId),
    // Same limit as the Favorites tab's "Recent" mode so both screens share
    // one cache entry instead of clobbering each other.
    queryFn: ({ signal }) => api.listRecent(100, { signal }),
    enabled: !!userId,
  });

  const favoritesQuery = useFavoriteShelf();

  // The Replay screen's "Last 30 days" entry: the same key, recomputed when
  // the local day changes, so a persisted answer for an older window isn't
  // shown as the current one. Each fetch still asks for the 30 days up to
  // that moment.
  const today = useLocalDay(subscribeAppActive);
  const { refetch: refetchFavorites } = favoritesQuery;
  const shelfDay = favoritesQuery.data?.seed;
  useEffect(() => {
    if (shelfDay && shelfDay !== today && userId) {
      void refetchFavorites({ cancelRefetch: false });
    }
  }, [refetchFavorites, shelfDay, today, userId]);

  const replayLast30 = useMemo(
    () => ({ asOf: today, cacheKey: replayRequest(LAST_30_DAYS).cacheKey }),
    [today],
  );
  const replayQuery = useQuery<ReplayData>({
    queryKey: qk.replay(replayLast30.cacheKey),
    queryFn: ({ signal }) =>
      api.getReplay(replayRequest(LAST_30_DAYS).range, { signal }),
    staleTime: QUERY_STALE_TIME.replay,
  });

  const rediscoverQuery = useQuery({
    queryKey: qk.homeRediscover(today),
    staleTime: QUERY_STALE_TIME.rediscover,
    queryFn: ({ signal }) => rediscoverAlbums(client, today, signal),
  });

  // Recents come back one row per track, latest play first: the resume card
  // takes the first and the shelf the next twelve.
  const recents = useMemo<TrackListItem[]>(
    () => (recentQuery.data ?? []).slice(0, 13),
    [recentQuery.data],
  );

  const lastPlayed = recents[0];
  const recentShelf = useMemo(() => recents.slice(1), [recents]);

  const replay = replayQuery.data;
  const hasReplay = !!replay && replay.summary.total_plays > 0;
  const topTracks = useMemo<TrackListItem[]>(
    () => ((replay?.top_tracks ?? []) as TrackListItem[]).slice(0, 5),
    [replay?.top_tracks],
  );
  const topTrackPlays = useMemo(() => playsById(replay?.top_tracks), [replay?.top_tracks]);
  const topAlbums = useMemo(
    () => (replay?.top_albums ?? []).slice(0, 10),
    [replay?.top_albums],
  );

  const favoritesShelf = useMemo(
    () => favoritesQuery.data?.tracks ?? [],
    [favoritesQuery.data?.tracks],
  );

  // Leave the full list cold until Shuffle. Ignore a delayed result if the
  // listener has left Home, changed accounts or made another selection.
  const shuffleRequest = useRef(0);
  useFocusEffect(useCallback(() => {
    if (!userId) return;
    return () => { shuffleRequest.current++; };
  }, [userId]));
  const playSelection = useCallback((...args: Parameters<typeof play>) => {
    shuffleRequest.current++;
    return play(...args);
  }, [play]);
  const onRecentPress = usePlayFromList(playSelection, recents).playTrack;
  const onTopTrackPress = usePlayFromList(playSelection, topTracks).playTrack;
  const onFavoriteTilePress = usePlayFromList(playSelection, favoritesShelf).playTrack;
  const onShuffleFavorites = useCallback(async () => {
    if (!userId || !favoritesQuery.data) return;
    const request = ++shuffleRequest.current;
    void Haptics.selectionAsync();
    try {
      let favorites: TrackListItem[];
      if (onlineManager.isOnline()) {
        favorites = await client.fetchQuery(favoritesQueryOptions(userId));
      } else {
        const cached = client.getQueryData<TrackListItem[]>(qk.favorites(userId));
        const summary = client.getQueryData<FavoriteSummary>(qk.favoriteSummary(userId));
        favorites = cached ?? (summary
          ? knownFavorites(summary, downloadedTracksSnapshot(downloadStore).tracks)
          : favoritesQuery.data.tracks);
      }
      if (request !== shuffleRequest.current) return;
      const queue = listPlaybackQueue(favorites);
      if (queue.length) startShuffledListPlayback(play, queue);
    } catch (error) {
      if (request === shuffleRequest.current) {
        Alert.alert("Couldn't shuffle favorites", errorMessage(error, "Please try again."));
      }
    }
  }, [client, favoritesQuery.data, play, userId]);

  const onAlbumPress = useCallback(
    (id: string) => {
      void Haptics.selectionAsync();
      router.push({
        pathname: "/(tabs)/albums/[id]",
        params: { id },
      });
    },
    [router],
  );

  const onReplayAlbumPress = useCallback(
    (album: ReplayAlbum) => {
      void Haptics.selectionAsync();
      const target = replayAlbumTarget(album);
      if (target.kind === "tidal") {
        router.push({
          pathname: "/(tabs)/tidal-albums/[id]" as never,
          params: { id: target.id },
        });
        return;
      }
      router.push({
        pathname: "/(tabs)/albums/[id]",
        params: { id: target.id },
      });
    },
    [router],
  );

  const goBrowse = useCallback(
    (mode: "tracks" | "albums" | "artists") => {
      void Haptics.selectionAsync();
      router.push({
        pathname: "/(tabs)/browse",
        params: { mode },
      });
    },
    [router],
  );

  const onUploadPress = useCallback(() => {
    void Haptics.selectionAsync();
    router.push("/(tabs)/upload");
  }, [router]);

  const { refetch: refetchRecent } = recentQuery;
  const { refetch: refetchReplay } = replayQuery;
  const { refetch: refetchRediscover } = rediscoverQuery;
  const refetchAll = useCallback(
    () =>
      Promise.allSettled([
        offline ? undefined : refetchDiscovery(),
        refetchRecent(),
        refetchFavorites(),
        refetchReplay(),
        refetchRediscover(),
      ]),
    [refetchRecent, refetchFavorites, refetchReplay, refetchRediscover, offline, refetchDiscovery],
  );
  const { refreshing, onRefresh } = usePullToRefresh(refetchAll);

  const isInitialLoading =
    (recentQuery.isLoading || !userId) &&
    replayQuery.isLoading &&
    rediscoverQuery.isLoading;

  // A brand-new account has nothing personal to show yet: no plays, no
  // favorites. Welcome them in instead of rendering a page of empty shelves.
  const isNewHere =
    !recentQuery.isLoading &&
    !replayQuery.isLoading &&
    !favoritesQuery.isLoading &&
    recents.length === 0 &&
    !hasReplay &&
    !favoritesQuery.data?.hasFavorites;

  return (
    <>
      <Stack.Screen options={{ title: greeting }} />
      <ScrollView
        {...dockScroll}
        onScroll={onScroll}
        onLayout={viewport.onLayout}
        style={{ flex: 1, backgroundColor: theme.color.bg }}
        contentInsetAdjustmentBehavior="automatic"
        scrollIndicatorInsets={{ bottom: dockInset }}
        contentContainerStyle={{
          paddingTop: theme.space.sm,
          paddingBottom: dockInset + theme.space.xl,
          gap: theme.space.xl,
        }}
        refreshControl={
          <RefreshControl
            refreshing={refreshing}
            onRefresh={onRefresh}
            tintColor={theme.color.fgMuted}
          />
        }
      >
        {isInitialLoading ? (
          <EmptyState loading />
        ) : (
          <>
            {isNewHere && (
              <WelcomeCard
                onBrowse={() => goBrowse("tracks")}
                onUpload={onUploadPress}
                style={{ marginHorizontal: theme.space.lg }}
              />
            )}

            {lastPlayed && <ResumeCard track={lastPlayed} onPress={onRecentPress} />}

            {(!offline || room.role) && (
              <Section
                title="Made for you"
                actionLabel={room.role ? "Return to room" : "Listen together"}
                onAction={() => router.push("/(tabs)/room")}
              >
                {discovery ? (
                  <MixShelf mixes={[...discovery.mixes, discovery.release_radar]} />
                ) : discoveryFailed ? (
                  <EmptyState
                    style={{ paddingVertical: theme.space.sm }}
                    message="Could not load your mixes."
                    action={{ label: "Retry", onPress: () => void refetchDiscovery() }}
                  />
                ) : !offline ? <EmptyState loading style={{ paddingVertical: theme.space.sm }} /> : null}
              </Section>
            )}

            {recentShelf.length > 0 && (
              <DeferredShelf viewport={viewport}>
                {(visible) => (
                  <Section
                    title="Recently played"
                    actionLabel={lastPlayed && !offline ? "Song radio" : undefined}
                    onAction={() => router.push({ pathname: "/(tabs)/radio/[id]", params: { id: lastPlayed.id } })}
                  >
                    <HorizontalShelf
                      data={recentShelf}
                      tileWidth={SHELF_TILE_SIZE}
                      renderTile={(t) => (
                        <TrackTile track={t} onPress={onRecentPress} showArtwork={visible} />
                      )}
                    />
                  </Section>
                )}
              </DeferredShelf>
            )}

            {hasReplay && topTracks.length > 0 && (
              <Section
                eyebrow="Last 30 days"
                title="On repeat"
                actionLabel="See all"
                onAction={() => {
                  void Haptics.selectionAsync();
                  router.push("/(tabs)/(settings)/replay");
                }}
              >
                <View>
                  {topTracks.map((t, i) => (
                    <RankedTrackRow
                      key={t.id}
                      rank={i + 1}
                      track={t}
                      plays={topTrackPlays.get(t.id) ?? 0}
                      onPress={onTopTrackPress}
                    />
                  ))}
                </View>
              </Section>
            )}

            {hasReplay && topAlbums.length > 0 && (
              <DeferredShelf viewport={viewport}>
                {(visible) => (
                  <Section title="Your albums">
                    <HorizontalShelf
                      data={topAlbums}
                      tileWidth={SHELF_TILE_SIZE}
                      renderTile={(a) => (
                        <AlbumTile
                          showArtwork={visible}
                          id={a.id}
                          title={a.title}
                          subtitle={a.artist}
                          onPress={() => onReplayAlbumPress(a)}
                        />
                      )}
                    />
                  </Section>
                )}
              </DeferredShelf>
            )}

            {favoritesShelf.length > 0 && (
              <DeferredShelf viewport={viewport}>
                {(visible) => (
                  <Section
                    eyebrow="From your favorites"
                    title="Loved by you"
                    actionLabel="Shuffle"
                    actionIcon="shuffle"
                    onAction={onShuffleFavorites}
                  >
                    <HorizontalShelf
                      data={favoritesShelf}
                      tileWidth={SHELF_TILE_SIZE}
                      renderTile={(t) => (
                        <TrackTile
                          showArtwork={visible}
                          track={t}
                          onPress={onFavoriteTilePress}
                        />
                      )}
                    />
                  </Section>
                )}
              </DeferredShelf>
            )}

            {(rediscoverQuery.data?.items.length ?? 0) > 0 && (
              <DeferredShelf viewport={viewport}>
                {(visible) => (
                  <Section
                    eyebrow="Changes daily"
                    title="Rediscover"
                  >
                    <HorizontalShelf
                      data={rediscoverQuery.data!.items}
                      tileWidth={SHELF_TILE_SIZE}
                      renderTile={(a) => (
                        <AlbumTile
                          showArtwork={visible}
                          id={a.id}
                          hasCover={a.has_cover}
                          title={a.title}
                          subtitle={a.artist_name ?? undefined}
                          onPress={onAlbumPress}
                        />
                      )}
                    />
                  </Section>
                )}
              </DeferredShelf>
            )}

            <Section title="Your library">
              <BrowseLinksCard
                onBrowse={goBrowse}
                style={{ marginHorizontal: theme.space.lg }}
              />
            </Section>
          </>
        )}
      </ScrollView>
    </>
  );
}
