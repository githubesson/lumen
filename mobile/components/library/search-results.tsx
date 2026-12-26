import { useCallback, useMemo, useState } from "react";
import { ActivityIndicator, Pressable, Text, View } from "react-native";
import { FlashList } from "@shopify/flash-list";
import { useInfiniteQuery, type InfiniteData } from "@tanstack/react-query";
import { useRouter } from "expo-router";
import { useHeaderHeight } from "expo-router/react-navigation";
import {
  api,
  mergeSearchWarnings,
  nextPageParam,
  searchEntityTarget,
  SEARCH_TYPE_OPTIONS,
  useAuth,
  type SearchAlbum,
  type SearchArtist,
  type SearchOffsets,
  type SearchPage,
  type SearchResult,
  type SearchType,
} from "@music-library/core";
import { GlassSegmentedControl } from "../glass-segmented-control";
import { EmptyState } from "../empty-state";
import { TrackRow } from "../track-row";
import { AlbumRow } from "../album-row";
import { ArtistRow } from "../artist-row";
import { useBottomDockInset, useDockScrollHandler } from "../dock/dock-context";
import { usePlayQueue } from "../../lib/use-play-queue";
import { qk } from "../../lib/query-keys";
import { QUERY_STALE_TIME } from "../../lib/query-policy";
import { useTheme } from "../../theme/theme";

export function SearchResults({ search }: { search: string }) {
  const [type, setType] = useState<SearchType>("all");
  const { me } = useAuth();
  const router = useRouter();
  const theme = useTheme();
  const headerHeight = useHeaderHeight();
  const dockInset = useBottomDockInset();
  const dockScroll = useDockScrollHandler();
  const query = useInfiniteQuery({
    queryKey: qk.search(me?.id, search, type),
    enabled: !!search && !!me,
    // A page TIDAL's results are missing from is shown, but asked for again
    // the next time the search is opened or the connection returns.
    staleTime: (query: { state: { data?: { pages: SearchPage[] } } }) =>
      query.state.data?.pages[0]?.partial ? 0 : QUERY_STALE_TIME.libraryList,
    // Preserve the full result set while viewing or briefly navigating back.
    gcTime: 2 * 60_000,
    refetchOnWindowFocus: false,
    initialPageParam: { offset: 0 } as {
      offset: number;
      searchOffsets?: SearchOffsets;
    },
    queryFn: ({ pageParam, signal, client, queryKey }) => {
      const shown = client.getQueryData<InfiniteData<SearchPage>>(queryKey);
      return api.searchPage({
        q: search,
        type,
        limit: 25,
        ...pageParam,
        signal,
        // The library's results are shown while the query keeps fetching,
        // unless they already are. A whole list is refreshed in one request,
        // so that losing the connection leaves it as it was.
        onLocal: shown && !shown.pages[0]?.partial
          ? undefined
          : (page) => {
              if (!shown) client.setQueryData(queryKey, { pages: [page], pageParams: [pageParam] });
            },
      });
    },
    getNextPageParam: (last, pages) =>
      nextPageParam(last, pages.reduce((sum, page) => sum + page.items.length, 0)),
  });
  // TIDAL's results are still on their way in among the library's. Once the
  // list has been scrolled its rows stay put as they land; until then it
  // shows from the top.
  const partial = query.isFetching && !!query.data?.pages[0]?.partial;
  const listKey = `${type}:${search}`;
  const [scrolledList, setScrolledList] = useState("");
  const results = useMemo(
    () => query.data?.pages.flatMap((page) => page.items) ?? [],
    [query.data],
  );
  const tracks = useMemo(
    () =>
      results.flatMap((result) =>
        result.type === "track" ? [result.item] : [],
      ),
    [results],
  );
  const onTrackPress = usePlayQueue(tracks);
  const warnings = (query.data?.pages ?? []).reduce<string[]>(
    (shown, page) => mergeSearchWarnings(shown, page.warnings),
    [],
  );
  // Stable handlers and render callback: rows are memoized, and new closures
  // every render re-rendered every visible row on each query or state change.
  const openAlbum = useCallback((album: SearchAlbum) => {
    const target = searchEntityTarget(album);
    router.push({
      pathname:
        target.kind === "tidal"
          ? "/(tabs)/tidal-albums/[id]"
          : "/(tabs)/albums/[id]",
      params: { id: target.id },
    });
  }, [router]);
  const openArtist = useCallback((artist: SearchArtist) => {
    const target = searchEntityTarget(artist);
    router.push({
      pathname:
        target.kind === "tidal"
          ? "/(tabs)/tidal-artists/[id]"
          : "/(tabs)/artists/[id]",
      params: { id: target.id, name: artist.name },
    });
  }, [router]);
  const renderItem = useCallback(
    ({ item: result }: { item: SearchResult }) => {
      switch (result.type) {
        case "track":
          return <TrackRow track={result.item} onPress={onTrackPress} />;
        case "album":
          return <AlbumRow album={result.item} onPress={openAlbum} />;
        case "artist":
          return <ArtistRow artist={result.item} onPress={openArtist} />;
      }
    },
    [onTrackPress, openAlbum, openArtist],
  );
  return (
    <FlashList
      {...dockScroll}
      key={listKey}
      onScrollBeginDrag={() => setScrolledList(listKey)}
      maintainVisibleContentPosition={{ disabled: scrolledList !== listKey }}
      data={results}
      renderItem={renderItem}
      keyExtractor={searchResultKey}
      getItemType={searchResultType}
      keyboardShouldPersistTaps="handled"
      contentInsetAdjustmentBehavior="automatic"
      contentOffset={
        process.env.EXPO_OS === "ios" ? { x: 0, y: -headerHeight } : undefined
      }
      contentContainerStyle={{ paddingBottom: dockInset + 24 }}
      style={{ backgroundColor: theme.color.bg }}
      ListHeaderComponent={
        <View style={{ padding: theme.space.lg, gap: theme.space.md }}>
          <GlassSegmentedControl
            options={SEARCH_TYPE_OPTIONS}
            value={type}
            onChange={setType}
          />
          {(query.isError || warnings.length > 0) && (
            <Pressable
              onPress={() => void query.refetch()}
              accessibilityRole="button"
              style={{ minHeight: 44, justifyContent: "center" }}
            >
              <Text style={{ color: theme.color.fgMuted }}>Retry search</Text>
            </Pressable>
          )}
          {warnings.map((warning) => (
            <Text
              selectable
              key={warning}
              style={{ color: theme.color.fgMuted }}
            >
              {warning}
            </Text>
          ))}
          {query.isFetchNextPageError && (
            <Text
              selectable
              style={{ color: theme.color.fgMuted }}
              onPress={() => void query.fetchNextPage()}
              accessibilityRole="button"
            >
              Couldn&apos;t load more results. Tap to retry.
            </Text>
          )}
        </View>
      }
      ListEmptyComponent={
        !search ? (
          <EmptyState message="Search for songs, albums, and artists" />
        ) : query.isLoading ? (
          <EmptyState loading />
        ) : query.isError || warnings.length === 0 ? (
          <EmptyState
            message={
              query.isError
                ? "Couldn't search. Try again."
                : "No matching results."
            }
          />
        ) : null
      }
      ListFooterComponent={
        query.isFetchingNextPage || partial ? (
          <ActivityIndicator color={theme.color.fgMuted} />
        ) : null
      }
      onEndReached={() => {
        if (query.hasNextPage && !query.isFetchingNextPage && !query.isError)
          void query.fetchNextPage();
      }}
      onEndReachedThreshold={0.6}
    />
  );
}

function searchResultKey(result: SearchResult): string {
  return `${result.type}:${result.item.id}`;
}

function searchResultType(result: SearchResult): SearchResult["type"] {
  return result.type;
}
