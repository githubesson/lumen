import { SearchResults } from "../../../components/library/search-results";
import {
  useCallback,
  useDeferredValue,
  useEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  ActivityIndicator,
  Alert,
  Platform,
  RefreshControl,
  StyleSheet,
  View,
} from "react-native";
import type { SearchBarCommands } from "react-native-screens";
import { FlashList, type ListRenderItemInfo } from "@shopify/flash-list";
import { useHeaderHeight } from "expo-router/react-navigation";
import { useInfiniteQuery, type InfiniteData, type QueryKey } from "@tanstack/react-query";
import { Stack, useLocalSearchParams, useRouter } from "expo-router";
import * as Haptics from "expo-haptics";
import {
  api,
  nextPageParam,
  SEARCH_DEBOUNCE_MS,
  searchTyped,
  type Page,
  type SearchOffsets,
  type Album,
  type Artist,
  type TrackListItem,
} from "@music-library/core";
import { useDebouncedValue } from "@music-library/core/use-debounced-value";
import { EmptyState } from "../../../components/empty-state";
import { GlassSegmentedControl } from "../../../components/glass-segmented-control";
import { TRACK_FLASH_LIST_PERFORMANCE_PROPS } from "../../../components/list-performance";
import { TrackRow } from "../../../components/track-row";
import { AlbumRow } from "../../../components/album-row";
import { ArtistRow } from "../../../components/artist-row";
import {
  useBottomDockInset,
  useDockScrollHandler,
} from "../../../components/dock/dock-context";
import { qk } from "../../../lib/query-keys";
import { QUERY_STALE_TIME } from "../../../lib/query-policy";
import { useIsOffline } from "../../../lib/offline-mode";
import { usePlayQueue } from "../../../lib/use-play-queue";
import { usePullToRefresh } from "../../../lib/use-pull-to-refresh";
import { useTheme } from "../../../theme/theme";

type Mode = "tracks" | "albums" | "artists";
const PAGE_SIZE = 50;

/**
 * One paged, searchable library list. The three tabs are byte-identical apart
 * from the query key and API page fetcher, so the paging recipe lives here
 * once.
 */
function useLibraryListQuery<T>({
  queryKey,
  enabled,
  fetchPage,
}: {
  queryKey: QueryKey;
  enabled: boolean;
  fetchPage: (args: {
    searchOffsets?: SearchOffsets;
    q: string;
    limit: number;
    offset: number;
    signal: AbortSignal;
  }) => Promise<Page<T>>;
}) {
  return useInfiniteQuery<Page<T>, Error, InfiniteData<Page<T>>, QueryKey, { offset: number; searchOffsets?: SearchOffsets }>({
    queryKey,
    enabled,
    staleTime: QUERY_STALE_TIME.libraryList,
    // Refresh shallow lists normally. Replaying a deep cursor chain is
    // reserved for explicit refresh and actual library changes.
    refetchOnWindowFocus: (query) => (query.state.data?.pages.length ?? 0) <= 1,
    refetchOnReconnect: (query) => (query.state.data?.pages.length ?? 0) <= 1,
    refetchOnMount: (query) => query.state.isInvalidated || (query.state.data?.pages.length ?? 0) <= 1,
    queryFn: ({ pageParam, signal }) =>
      fetchPage({ q: "", limit: PAGE_SIZE, ...pageParam, signal }),
    initialPageParam: { offset: 0 } as { offset: number; searchOffsets?: SearchOffsets },
    getNextPageParam: (last, pages) =>
      nextPageParam(last, pages.reduce((s, p) => s + p.items.length, 0)),
  });
}

export default function BrowseScreen() {
  const theme = useTheme();
  const router = useRouter();
  const params = useLocalSearchParams<{ mode?: string }>();
  const headerHeight = useHeaderHeight();
  const dockInset = useBottomDockInset();
  const dockScroll = useDockScrollHandler();
  const [mode, setMode] = useState<Mode>(
    params.mode === "albums" || params.mode === "artists"
      ? params.mode
      : "tracks",
  );
  const [search, setSearch] = useState("");
  const offline = useIsOffline();
  const searchBarRef = useRef<SearchBarCommands>(null);
  const debouncedSearch = useDebouncedValue(search.trim(), SEARCH_DEBOUNCE_MS);
  const deferredSearch = useDeferredValue(debouncedSearch);
  // The browse list stays on screen until there is something to search for;
  // an empty field is just browse with the keyboard up.
  const searching = deferredSearch.length > 0;

  const tracksQuery = useLibraryListQuery({
    queryKey: qk.tracksList(""),
    enabled: !searching && mode === "tracks",
    fetchPage: (args) => api.listTracksPage(args),
  });

  const albumsQuery = useLibraryListQuery({
    queryKey: qk.albumsList(""),
    enabled: !searching && mode === "albums",
    fetchPage: (args) => api.listAlbumsPage(args),
  });

  const artistsQuery = useLibraryListQuery({
    queryKey: qk.artistsList(""),
    enabled: !searching && mode === "artists",
    fetchPage: (args) => api.listArtistsPage(args),
  });

  const tracks = useMemo<TrackListItem[]>(
    () => tracksQuery.data?.pages.flatMap((p) => p.items) ?? [],
    [tracksQuery.data],
  );
  const albums = useMemo<Album[]>(
    () => albumsQuery.data?.pages.flatMap((p) => p.items) ?? [],
    [albumsQuery.data],
  );
  const artists = useMemo<Artist[]>(
    () => artistsQuery.data?.pages.flatMap((p) => p.items) ?? [],
    [artistsQuery.data],
  );

  const activeQuery =
    mode === "tracks"
      ? tracksQuery
      : mode === "albums"
        ? albumsQuery
        : artistsQuery;
  const activeHasNextPage = activeQuery.hasNextPage;
  const activeIsFetchingNextPage = activeQuery.isFetchingNextPage;
  const activeFetchNextPage = activeQuery.fetchNextPage;
  const { refreshing, onRefresh } = usePullToRefresh(activeQuery.refetch);

  const onTrackPress = usePlayQueue(tracks);

  const onAlbumPress = useCallback(
    (album: Album) => router.push({ pathname: "/(tabs)/albums/[id]", params: { id: album.id } }),
    [router],
  );

  const onArtistPress = useCallback(
    (artist: Artist) =>
      router.push({ pathname: "/(tabs)/artists/[id]", params: { id: artist.id } }),
    [router],
  );

  const renderTrack = useCallback(
    ({ item }: ListRenderItemInfo<TrackListItem>) => (
      <TrackRow track={item} onPress={onTrackPress} />
    ),
    [onTrackPress],
  );
  const renderAlbum = useCallback(
    ({ item }: ListRenderItemInfo<Album>) => (
      <AlbumRow album={item} onPress={onAlbumPress} />
    ),
    [onAlbumPress],
  );
  const renderArtist = useCallback(
    ({ item }: ListRenderItemInfo<Artist>) => (
      <ArtistRow artist={item} onPress={onArtistPress} />
    ),
    [onArtistPress],
  );

  const keyExtractor = useCallback(
    (item: TrackListItem | Album | Artist) => item.id,
    [],
  );

  const onEndReached = useCallback(() => {
    if (activeHasNextPage && !activeIsFetchingNextPage) {
      void activeFetchNextPage();
    }
  }, [activeFetchNextPage, activeHasNextPage, activeIsFetchingNextPage]);

  const closeSearch = useCallback(() => {
    searchBarRef.current?.cancelSearch();
    setSearch("");
  }, []);

  // Connectivity dropping mid-search would strand a spinner on paused
  // queries — close the search UI instead.
  useEffect(() => {
    // Connectivity is an external subscription; offline mode closes the
    // server-backed search surface.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    if (offline && search.length > 0) closeSearch();
  }, [offline, search, closeSearch]);

  const onSearchFocus = useCallback(() => {
    // Searched lists are never persisted, so offline search could only hang
    // on paused queries — refuse up front instead.
    if (!offline) return;
    void Haptics.notificationAsync(Haptics.NotificationFeedbackType.Warning);
    Alert.alert(
      "Search unavailable offline",
      "Reconnect to search your library.",
    );
    searchBarRef.current?.cancelSearch();
  }, [offline]);

  const onUploadPress = useCallback(() => {
    void Haptics.selectionAsync();
    router.push("/(tabs)/upload");
  }, [router]);

  const header = useMemo(
    () => (
      <View
        style={{
          paddingHorizontal: theme.space.lg,
          paddingTop: theme.space.sm,
          paddingBottom: theme.space.md,
        }}
      >
        <GlassSegmentedControl<Mode>
          options={[
            { label: "Songs", value: "tracks" },
            { label: "Albums", value: "albums" },
            { label: "Artists", value: "artists" },
          ]}
          value={mode}
          onChange={setMode}
        />
      </View>
    ),
    [mode, theme.space.lg, theme.space.md, theme.space.sm],
  );

  const emptyOrFooter = useCallback(
    (q: typeof activeQuery, label: string) => ({
      ListEmptyComponent: q.isLoading ? (
        <EmptyState loading />
      ) : q.isError ? (
        <EmptyState message={`Couldn't load ${label}.`} />
      ) : (
        <EmptyState message={`No ${label}.`} />
      ),
      ListFooterComponent: q.isFetchingNextPage ? (
        <View style={styles.footer}>
          <ActivityIndicator color={theme.color.fgMuted} />
        </View>
      ) : null,
    }),
    [theme.color.fgMuted],
  );

  const commonProps = {
    ...TRACK_FLASH_LIST_PERFORMANCE_PROPS,
    ...dockScroll,
    ListHeaderComponent: header,
    keyExtractor,
    contentInsetAdjustmentBehavior: "automatic" as const,
    // FlashList v2 wraps its ScrollView in a recycler container. On iOS that
    // can leave the initial offset at zero after the native large-title inset
    // is applied, visually adding the header height twice. Seed the same
    // negative offset that a root FlatList receives automatically.
    contentOffset:
      Platform.OS === "ios" ? { x: 0, y: -headerHeight } : undefined,
    contentContainerStyle: { paddingBottom: dockInset + 24 },
    style: { backgroundColor: theme.color.bg },
    refreshControl: (
      <RefreshControl
        refreshing={refreshing}
        onRefresh={onRefresh}
        tintColor={theme.color.fgMuted}
      />
    ),
    onEndReached,
    onEndReachedThreshold: 0.6,
  };

  const stackBits = (
    <>
      <Stack.SearchBar
        ref={searchBarRef}
        placeholder="Songs, albums, and artists"
        // Lives in the navigation bar itself (iOS 26 collapses it to a glass
        // button beside the add action; earlier iOS shows it inline). Kept
        // out of the bottom toolbar, which would fight the floating dock.
        placement="integratedCentered"
        allowToolbarIntegration={false}
        autoCapitalize="none"
        tintColor={theme.color.accent}
        onChangeText={(e) => {
          searchTyped();
          setSearch(e.nativeEvent.text);
        }}
        onCancelButtonPress={() => setSearch("")}
        onFocus={onSearchFocus}
      />
      <Stack.Toolbar placement="right">
        <Stack.Toolbar.Button
          icon="plus"
          accessibilityLabel="Upload music"
          onPress={onUploadPress}
        />
      </Stack.Toolbar>
    </>
  );

  if (searching) return <>{stackBits}<SearchResults search={deferredSearch} /></>;

  if (mode === "tracks") {
    const fx = emptyOrFooter(tracksQuery, "tracks");
    return (
      <>
        {stackBits}
        <FlashList
          {...commonProps}
          data={tracks}
          renderItem={renderTrack}
          {...fx}
        />
      </>
    );
  }
  if (mode === "albums") {
    const fx = emptyOrFooter(albumsQuery, "albums");
    return (
      <>
        {stackBits}
        <FlashList
          {...commonProps}
          data={albums}
          renderItem={renderAlbum}
          {...fx}
        />
      </>
    );
  }
  const fx = emptyOrFooter(artistsQuery, "artists");
  return (
    <>
      {stackBits}
      <FlashList
        {...commonProps}
        data={artists}
        renderItem={renderArtist}
        {...fx}
      />
    </>
  );
}

const styles = StyleSheet.create({
  footer: {
    paddingVertical: 24,
    alignItems: "center",
  },
});
