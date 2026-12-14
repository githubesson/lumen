import { useCallback, useMemo, useState } from "react";
import {
  Alert,
  RefreshControl,
  ScrollView,
  Share as NativeShare,
  View,
} from "react-native";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Directory, File, Paths } from "expo-file-system";
import { useRouter } from "expo-router";
import * as Haptics from "expo-haptics";
import { startListPlayback } from "@music-library/core/player/play-list";
import {
  ApiError,
  api,
  artistImageUrl,
  displayText,
  errorMessage,
  playsById as playsByIdFor,
  replayAlbumSubtitle,
  replayAlbumTarget,
  replayImageFilename,
  replayImageRequest,
  replayPlaylistRequest,
  replayRequest,
  topArtistAction,
  topArtistTracks,
  useAuth,
  useLocalDay,
  type ReplayAlbum,
  type ReplayData,
  type TrackListItem,
} from "@music-library/core";
import { EmptyState } from "../../../components/empty-state";
import {
  useBottomDockInset,
  useDockScrollHandler,
} from "../../../components/dock/dock-context";
import { ActivityChart } from "../../../components/replay/activity-chart";
import { pluralize } from "../../../components/replay/format";
import { GenreList } from "../../../components/replay/genre-list";
import { HorizontalShelf } from "../../../components/horizontal-shelf";
import { Section } from "../../../components/section";
import {
  buildPeriodOptions,
  periodTitle,
  type Period,
} from "../../../components/replay/period";
import { PeriodPicker } from "../../../components/replay/period-picker";
import { ReplayActionButton } from "../../../components/replay/replay-action-button";
import { ReplayEmptyState } from "../../../components/replay/replay-empty-state";
import { ReplayHero } from "../../../components/replay/replay-hero";
import { RankedShelfTile, RANKED_TILE_SIZE } from "../../../components/replay/ranked-shelf-tile";
import { SummaryGrid } from "../../../components/replay/summary-grid";
import { TopTrackList } from "../../../components/replay/top-track-list";
import { qk } from "../../../lib/query-keys";
import { QUERY_STALE_TIME } from "../../../lib/query-policy";
import { listPlaybackQueue, usePlayQueue } from "../../../lib/use-play-queue";
import { usePlayTrack } from "../../../context/player";
import { usePullToRefresh } from "../../../lib/use-pull-to-refresh";
import { useTheme } from "../../../theme/theme";
import { isShareDismissal } from "../../../lib/share-dismissal";
import { subscribeAppActive } from "../../../lib/app-resume";

export default function ReplayScreen() {
  const theme = useTheme();
  const dockInset = useBottomDockInset();
  const dockScroll = useDockScrollHandler();
  const router = useRouter();
  const queryClient = useQueryClient();
  const userId = useAuth().me?.id;
  const [period, setPeriod] = useState<Period>({ kind: "this-year" });
  const [generating, setGenerating] = useState(false);
  const [sharingImage, setSharingImage] = useState(false);

  // Rolling periods ("this month", "last 30 days") move with the date: the
  // range is recomputed when the local day changes, and the cache (persisted
  // to disk) keys on the days it covers, so a previous window's answer never
  // comes back under the current one.
  const today = useLocalDay(subscribeAppActive);
  const request = useMemo(
    () => ({ ...replayRequest(period), asOf: today }),
    [period, today],
  );
  const { range } = request;
  const replayQuery = useQuery<ReplayData, ApiError>({
    queryKey: qk.replay(request.cacheKey),
    queryFn: ({ signal }) => api.getReplay(range, { signal }),
    staleTime: QUERY_STALE_TIME.replay,
  });
  const { refreshing, onRefresh } = usePullToRefresh(replayQuery.refetch);

  const data = replayQuery.data;
  const periodOptions = useMemo(
    () => buildPeriodOptions(data?.available_years ?? []),
    [data?.available_years],
  );

  const topTracks = useMemo<TrackListItem[]>(
    () => (data?.top_tracks ?? []) as TrackListItem[],
    [data?.top_tracks],
  );
  const playsById = useMemo(() => playsByIdFor(data?.top_tracks), [data?.top_tracks]);
  const onTrackPress = usePlayQueue(topTracks);
  const play = usePlayTrack();
  // Their tracks among the top tracks: the artist tile's cover, and what it plays
  // when they have no library page to open.
  const artistTracks = useMemo(
    () => topArtistTracks(data?.top_artists ?? [], topTracks),
    [data?.top_artists, topTracks],
  );

  const onAlbumPress = useCallback(
    (album: ReplayAlbum) => {
      // Both open in the Settings stack, so back returns to Replay.
      const target = replayAlbumTarget(album);
      router.push({
        pathname:
          target.kind === "tidal"
            ? "/(tabs)/(settings)/tidal-albums/[id]"
            : "/(tabs)/(settings)/albums/[id]",
        params: { id: target.id },
      });
    },
    [router],
  );

  const onGenerate = useCallback(async () => {
    if (!data || data.summary.total_plays === 0) return;
    void Haptics.selectionAsync();
    setGenerating(true);
    try {
      const playlist = await api.generateReplayPlaylist(
        replayPlaylistRequest(period, range),
      );
      // The Playlists tab (and CarPlay and Siri) read this list; it stays
      // mounted and cached, so the new playlist wouldn't show there otherwise.
      void queryClient.invalidateQueries({ queryKey: qk.playlists(userId) });
      router.push({
        pathname: "/(tabs)/(playlists)/[id]",
        params: { id: playlist.id },
      });
    } catch (err) {
      Alert.alert(
        "Couldn't create playlist",
        errorMessage(err, "Try again in a moment."),
      );
    } finally {
      setGenerating(false);
    }
  }, [data, period, range, router, queryClient, userId]);

  const onShareImage = useCallback(async () => {
    if (!data || data.summary.total_plays === 0) return;
    void Haptics.selectionAsync();
    setSharingImage(true);
    try {
      const bytes = new Uint8Array(
        await api.getReplayImage(replayImageRequest(period, range)),
      );

      const dir = new Directory(Paths.cache, "replay-share");
      dir.create({ idempotent: true, intermediates: true });
      const file = new File(dir, replayImageFilename(period));
      file.create({ intermediates: true, overwrite: true });
      file.write(bytes);

      await NativeShare.share({ url: file.uri });
    } catch (err) {
      if (!isShareDismissal(err)) {
        Alert.alert(
          "Couldn't create share image",
          errorMessage(err, "Try again in a moment."),
        );
      }
    } finally {
      setSharingImage(false);
    }
  }, [data, period, range]);

  const summary = data?.summary;
  const hasData = !!summary && summary.total_plays > 0;

  return (
    <ScrollView
      {...dockScroll}
      style={{ flex: 1, backgroundColor: theme.color.bg }}
      contentInsetAdjustmentBehavior="automatic"
      scrollIndicatorInsets={{ bottom: dockInset }}
      contentContainerStyle={{
        paddingTop: theme.space.sm,
        paddingBottom: dockInset + theme.space.xl,
        gap: theme.space.lg,
      }}
      refreshControl={
        <RefreshControl
          refreshing={refreshing}
          onRefresh={onRefresh}
          tintColor={theme.color.fgMuted}
        />
      }
    >
      <PeriodPicker
        options={periodOptions}
        selected={period}
        onSelect={setPeriod}
      />

      {replayQuery.isLoading && !data ? (
        <EmptyState loading />
      ) : replayQuery.isError ? (
        <EmptyState message="Couldn't load Replay" />
      ) : !hasData ? (
        <ReplayEmptyState />
      ) : data && summary ? (
        <>
          <ReplayHero periodTitle={periodTitle(period)} summary={summary} />

          <SummaryGrid
            summary={summary}
            style={{ marginHorizontal: theme.space.lg }}
          />

          {topTracks.length > 0 && (
            <Section title="Top tracks">
              <TopTrackList
                tracks={topTracks.slice(0, 10)}
                playsById={playsById}
                onTrackPress={onTrackPress}
                style={{ marginHorizontal: theme.space.lg }}
              />
            </Section>
          )}

          {data.top_artists.length > 0 && (
            <Section title="Top artists">
              <HorizontalShelf
                data={data.top_artists}
                tileWidth={RANKED_TILE_SIZE}
                renderTile={(a, i) => {
                  const own = artistTracks.get(a.id) ?? [];
                  const action = topArtistAction(a, own);
                  const name = displayText(a.name);
                  return (
                    <RankedShelfTile
                      key={a.id}
                      rank={i + 1}
                      title={name}
                      subtitle={pluralize(a.plays, "play")}
                      subtitleTabular
                      accessibilityLabel={
                        action === "open"
                          ? `View artist ${name}`
                          : action === "play"
                            ? `Play ${name}`
                            : name
                      }
                      art={{
                        kind: "artist",
                        imageUrl: artistImageUrl({ name: a.name }, own, 256),
                      }}
                      onPress={
                        action === "open"
                          ? () =>
                              router.push({
                                pathname: "/(tabs)/(settings)/artists/[id]",
                                params: { id: a.id },
                              })
                          : action === "play"
                            ? () => startListPlayback(play, listPlaybackQueue(own), false)
                            : undefined
                      }
                    />
                  );
                }}
              />
            </Section>
          )}

          {data.top_albums.length > 0 && (
            <Section title="Top albums">
              <HorizontalShelf
                data={data.top_albums}
                tileWidth={RANKED_TILE_SIZE}
                renderTile={(a, i) => (
                  <RankedShelfTile
                    key={a.id}
                    rank={i + 1}
                    title={displayText(a.title)}
                    subtitle={replayAlbumSubtitle(a)}
                    accessibilityLabel={`View album ${displayText(a.title)}`}
                    art={{ kind: "album", albumId: a.id }}
                    onPress={() => onAlbumPress(a)}
                  />
                )}
              />
            </Section>
          )}

          {data.activity.length > 0 && (
            <Section title="Listening activity">
              <ActivityChart
                buckets={data.activity}
                bucket={data.bucket}
                style={{ marginHorizontal: theme.space.lg }}
              />
            </Section>
          )}

          {data.top_genres.length > 0 && (
            <Section title="Top genres">
              <GenreList
                genres={data.top_genres}
                style={{ marginHorizontal: theme.space.lg }}
              />
            </Section>
          )}

          <View
            style={{ paddingHorizontal: theme.space.lg, gap: theme.space.sm }}
          >
            <ReplayActionButton
              icon="music.note.list"
              label={generating ? "Creating playlist…" : "Generate playlist"}
              accessibilityLabel="Generate playlist from top tracks"
              busy={generating}
              onPress={onGenerate}
            />
            <ReplayActionButton
              icon="square.and.arrow.up"
              label={sharingImage ? "Creating image…" : "Share image"}
              accessibilityLabel="Share an image of your top songs"
              busy={sharingImage}
              onPress={() => void onShareImage()}
            />
          </View>
        </>
      ) : null}
    </ScrollView>
  );
}

// The native share sheet rejects with a "dismissed" error when the user
// simply closes it; that's not a failure worth an alert.
