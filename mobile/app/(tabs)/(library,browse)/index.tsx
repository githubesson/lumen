import { useCallback, useMemo, useState } from "react";
import { RefreshControl, ScrollView, View } from "react-native";
import { useQuery } from "@tanstack/react-query";
import { Stack, useRouter } from "expo-router";
import * as Haptics from "expo-haptics";
import {
  api,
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
import { AlbumTile, TrackTile } from "../../../components/library/shelf-tiles";
import { WelcomeCard } from "../../../components/library/welcome-card";
import { useFavoritesQuery } from "../../../context/favorites";
import { MixShelf, useDiscovery } from "../../../components/library/discovery";
import { useIsOffline } from "../../../lib/offline-mode";
import { useRoom, usePlayTrack } from "../../../context/player";
import { subscribeAppActive } from "../../../lib/app-resume";
import { qk } from "../../../lib/query-keys";
import { QUERY_STALE_TIME } from "../../../lib/query-policy";
import { listPlaybackQueue, usePlayQueue } from "../../../lib/use-play-queue";
import { usePullToRefresh } from "../../../lib/use-pull-to-refresh";
import { useTheme } from "../../../theme/theme";

const REDISCOVER_COUNT = 10;

// ── Small deterministic helpers ─────────────────────────────────────────────
// The home page reshuffles once per day, not once per render, so it feels
// curated rather than jittery. Everything seeds off the local date.

function daySeed(): string {
  const d = new Date();
  return `${d.getFullYear()}-${d.getMonth() + 1}-${d.getDate()}`;
}

function hashString(seed: string): number {
  let hash = 0;
  for (let i = 0; i < seed.length; i++)
    hash = (hash * 31 + seed.charCodeAt(i)) | 0;
  return Math.abs(hash);
}

function mulberry32(seed: number): () => number {
  let a = seed | 0;
  return () => {
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function seededShuffle<T>(items: readonly T[], seed: string): T[] {
  const rand = mulberry32(hashString(seed));
  const out = [...items];
  for (let i = out.length - 1; i > 0; i--) {
    const j = Math.floor(rand() * (i + 1));
    [out[i], out[j]] = [out[j], out[i]];
  }
  return out;
}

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
  const { me } = useAuth();
  const userId = me?.id;
  const play = usePlayTrack();
  const room = useRoom();
  const offline = useIsOffline();
  const { data: discovery, refetch: refetchDiscovery, isError: discoveryFailed } = useDiscovery();
  // Greeting is fixed for the lifetime of the screen so the large title
  // doesn't flip mid-session while the user is looking at it.
  const [greeting] = useState(greetingForNow);
  const [seed] = useState(daySeed);

  const recentQuery = useQuery({
    queryKey: qk.recent(userId),
    // Same limit as the Favorites tab's "Recent" mode so both screens share
    // one cache entry instead of clobbering each other.
    queryFn: ({ signal }) => api.listRecent(100, { signal }),
    enabled: !!userId,
  });

  const favoritesQuery = useFavoritesQuery();

  // The Replay screen's "Last 30 days" entry: the same key, recomputed when
  // the local day changes, so a persisted answer for an older window isn't
  // shown as the current one. Each fetch still asks for the 30 days up to
  // that moment.
  const today = useLocalDay(subscribeAppActive);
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
    queryKey: qk.homeRediscover(seed),
    staleTime: QUERY_STALE_TIME.rediscover,
    queryFn: async ({ signal }) => {
      const probe = await api.listAlbumsPage({
        q: "",
        limit: 1,
        offset: 0,
        signal,
      });
      const total = probe.total;
      if (total === 0) return { items: [], total: 0 };
      const maxOffset = Math.max(0, total - REDISCOVER_COUNT);
      const offset = maxOffset > 0 ? hashString(seed) % (maxOffset + 1) : 0;
      const page = await api.listAlbumsPage({
        q: "",
        limit: REDISCOVER_COUNT,
        offset,
        signal,
      });
      return { items: page.items, total };
    },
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

  const favorites = useMemo<TrackListItem[]>(
    () => favoritesQuery.data ?? [],
    [favoritesQuery.data],
  );
  const favoritesShelf = useMemo(
    () => seededShuffle(favorites, seed).slice(0, 12),
    [favorites, seed],
  );

  const onRecentPress = usePlayQueue(recents);
  const onTopTrackPress = usePlayQueue(topTracks);
  const onFavoriteTilePress = usePlayQueue(favoritesShelf);

  // Offline it starts from a downloaded favorite; a refused start (nothing
  // downloaded) leaves shuffle mode and the queue playing now alone.
  const onShuffleFavorites = useCallback(() => {
    const queue = listPlaybackQueue(favorites);
    if (queue.length === 0) return;
    void Haptics.selectionAsync();
    startShuffledListPlayback(play, queue);
  }, [favorites, play]);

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
  const { refetch: refetchFavorites } = favoritesQuery;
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
    favorites.length === 0;

  return (
    <>
      <Stack.Screen options={{ title: greeting }} />
      <ScrollView
        {...dockScroll}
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
              <Section
                title="Recently played"
                actionLabel={lastPlayed && !offline ? "Song radio" : undefined}
                onAction={() => router.push({ pathname: "/(tabs)/radio/[id]", params: { id: lastPlayed.id } })}
              >
                <HorizontalShelf>
                  {recentShelf.map((t) => (
                    <TrackTile key={t.id} track={t} onPress={onRecentPress} />
                  ))}
                </HorizontalShelf>
              </Section>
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
              <Section title="Your albums">
                <HorizontalShelf>
                  {topAlbums.map((a) => (
                    <AlbumTile
                      key={a.id}
                      id={a.id}
                      title={a.title}
                      subtitle={a.artist}
                      onPress={() => onReplayAlbumPress(a)}
                    />
                  ))}
                </HorizontalShelf>
              </Section>
            )}

            {favoritesShelf.length > 0 && (
              <Section
                eyebrow="From your favorites"
                title="Loved by you"
                actionLabel="Shuffle"
                actionIcon="shuffle"
                onAction={onShuffleFavorites}
              >
                <HorizontalShelf>
                  {favoritesShelf.map((t) => (
                    <TrackTile
                      key={t.id}
                      track={t}
                      onPress={onFavoriteTilePress}
                    />
                  ))}
                </HorizontalShelf>
              </Section>
            )}

            {(rediscoverQuery.data?.items.length ?? 0) > 0 && (
              <Section
                eyebrow="Changes daily"
                title="Rediscover"
              >
                <HorizontalShelf>
                  {rediscoverQuery.data!.items.map((a) => (
                    <AlbumTile
                      key={a.id}
                      id={a.id}
                      title={a.title}
                      subtitle={a.artist_name ?? undefined}
                      onPress={onAlbumPress}
                    />
                  ))}
                </HorizontalShelf>
              </Section>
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
