import { memo, useCallback, useEffect, useMemo, useState } from "react";
import {
  Alert,
  Pressable,
  StyleSheet,
  Text,
  View,
} from "react-native";
import { FlashList, type ListRenderItemInfo } from "@shopify/flash-list";
import {
  useIsActive,
  useReorderableDrag,
  type ReorderableListReorderEvent,
} from "react-native-reorderable-list";
import { Stack, useLocalSearchParams, useRouter } from "expo-router";
import { useHeaderHeight } from "expo-router/react-navigation";
import { SymbolView } from "expo-symbols";
import * as Haptics from "expo-haptics";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import {
  api,
  errorMessage,
  playlistEntryToTrack as entryToTrack,
  playlistAutoDownloadRefetchMs,
  playlistPermissions,
  playlistTidalQueued,
  tidalQualitySummary,
  pluralize,
  removePlaylistEntry,
  useAuth,
  type Playlist,
  type PlaylistTrackEntry,
  type PlaylistTracks,
  type TrackListItem,
} from "@music-library/core";
import { CoverArt } from "../../../components/cover-art";
import { EmptyState } from "../../../components/empty-state";
import {
  PlaylistHero,
  PlaylistMoreMenu,
  PlaylistStatusGlyphs,
  PLAYLIST_CONTROL_SIZE as CONTROL_SIZE,
  SortMenuButton,
} from "../../../components/playlists/playlist-detail-header";
import {
  TRACK_FLASH_LIST_PERFORMANCE_PROPS,
  TRACK_LIST_PERFORMANCE_PROPS,
} from "../../../components/list-performance";
import {
  usePlayerPlayback,
  usePlayTrack,
} from "../../../context/player";
import {
  startListPlayback,
  startShuffledListPlayback,
} from "@music-library/core/player/play-list";
import {
  useBottomDockInset,
  useDockControls,
  useDockScrollHandler,
} from "../../../components/dock/dock-context";
import {
  SwipeableTrackRow,
  type SwipeRowProps,
} from "../../../components/swipe/swipeable-track-row";
import { SteadyReorderableList } from "../../../components/steady-reorderable-list";
import { qk } from "../../../lib/query-keys";
import {
  playlistTracksOptions,
  removeFromPlaylist,
  reorderPlaylist,
  usePlaylistPreview,
  type PlaylistSnapshot,
} from "../../../lib/playlist-tracks-query";
import { useScreenPoll } from "../../../lib/use-screen-poll";
import { sortTrackRows } from "../../../lib/sort-track-rows";
import {
  numberRepeatedKeys,
  playlistAfterDrop,
  rowKeyOrIndex,
} from "../../../lib/reorder-drop";
import { listPlaybackQueue, usePlayQueue } from "../../../lib/use-play-queue";
import { useTrackSort } from "../../../lib/use-track-sort";
import {
  autoDownloadStore,
  downloadStore,
  useDownloadedPlaylistTracks,
} from "../../../lib/downloads";
import { formatDurationMs } from "../../../lib/format";
import { useIsOffline } from "../../../lib/offline-mode";
import { useTrackRowPresentation } from "../../../lib/use-track-row-presentation";
import { useTheme, type ThemeTokens } from "../../../theme/theme";

const TRACK_ART_SIZE = 40;
const noop = () => {};

type TracksOverride = {
  /** The server snapshot the edit was made against. */
  base: PlaylistTracks;
  tracks: PlaylistTrackEntry[];
};

type PlaylistTrackRowModel = {
  key: string;
  entry: PlaylistTrackEntry;
  track: TrackListItem;
};

// ── Local sorting ────────────────────────────────────────────────────────────
// Display-only: never touches the saved playlist order on the server.
//
// The comparator, the emoji-stripped collation key and the default directions
// live in `core/src/track-sort.ts` — the web playlist screen had an identical
// copy. Only the option list stays here: it is menu-shaped and worded for a
// phone context menu ("Custom" rather than the desktop's "Custom order").

export default function PlaylistDetailScreen() {
  const theme = useTheme();
  const router = useRouter();
  const { id } = useLocalSearchParams<{ id: string }>();
  const play = usePlayTrack();
  const { shuffle } = usePlayerPlayback();
  const headerHeight = useHeaderHeight();
  const dockInset = useBottomDockInset();
  const dockScroll = useDockScrollHandler();
  const { expand: expandDock } = useDockControls();
  const queryClient = useQueryClient();
  const { me } = useAuth();
  const userId = me?.id;
  const playlistQueryKey = qk.playlist(userId, id);
  const playlistTracksQueryKey = useMemo(
    () => qk.playlistTracks(userId, id),
    [userId, id],
  );
  const playlistsQueryKey = qk.playlists(userId);

  const playlistQuery = useQuery({
    queryKey: playlistQueryKey,
    queryFn: ({ signal }) => api.getPlaylist(id!, { signal }),
    enabled: !!userId && !!id,
  });

  const [reorderMode, setReorderMode] = useState(false);
  const poll = useScreenPoll(playlistTracksQueryKey);
  const tracksQuery = useQuery({
    ...playlistTracksOptions(userId, id),
    enabled: !!userId && !!id,
    // While auto-download saves tracks, refetch so rows flip to their
    // library copies; after a failure, look again when its retry is due.
    // Not while reordering: rows swapped under a drag move the wrong one.
    refetchInterval: (query) =>
      playlistQuery.data?.tidal_auto_download && !reorderMode
        ? poll(playlistAutoDownloadRefetchMs(query.state.data), query.state.data?.tidal_queued)
        : false,
  });

  const offline = useIsOffline();
  // The playlists list is persisted and is where navigation comes from, so
  // its cache almost always knows this playlist's name/visibility even when
  // the detail query has never resolved (offline with no cached detail).
  const playlistFromList = useMemo(
    () =>
      queryClient
        .getQueryData<Playlist[]>(qk.playlists(userId))
        ?.find((p) => p.id === id),
    [queryClient, userId, id],
  );
  const playlist = playlistQuery.data ?? playlistFromList;

  // Optimistic reorders and removals show up instantly as an override of the
  // server list. The override is tied to the snapshot it was made from, so the
  // next fetched snapshot replaces it without an effect having to reset it.
  const [override, setOverride] = useState<TracksOverride | null>(null);
  const { sortKey, sortAsc, onSelectSort, onToggleSortDirection, resetSort } =
    useTrackSort();
  // An interrupted read can be played while it is being checked. Keep it
  // out of position-based edits, download actions and automatic sync.
  const preview = usePlaylistPreview(queryClient, playlistTracksQueryKey);
  const serverData = preview ? undefined : tracksQuery.data;
  const activeOverride =
    override && override.base === serverData ? override : null;
  const downloadedTracks = useDownloadedPlaylistTracks(
    id ?? "",
    offline && !preview && !serverData && !activeOverride,
  );
  const localTracks = useMemo<PlaylistTrackEntry[]>(() => {
    if (activeOverride) return activeOverride.tracks;
    if (preview) return preview.tracks;
    if (serverData) return serverData.tracks;
    // No cached track list (evicted or never fetched while online): fall
    // back to the downloaded subset so stored tracks stay browsable and
    // playable offline — a partially downloaded playlist shows its parts.
    return offline ? downloadedTracks.map(trackToEntry) : [];
  }, [activeOverride, preview, serverData, offline, downloadedTracks]);

  const serverTracks = useMemo(() => serverData?.tracks.map(entryToTrack), [serverData]);
  useEffect(() => {
    if (serverTracks) downloadStore.noteTracks(serverTracks);
  }, [serverTracks]);

  // Both edits resolve only once fresh server data is in the cache, so that
  // is when their per-call onSuccess runs. They also bump the
  // playlist's updated_at, which orders the playlists list, and can change
  // the first track its tile takes a cover from.
  const onTracksEdited = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: qk.playlists(userId) });
    return queryClient.invalidateQueries({ queryKey: playlistTracksQueryKey });
  }, [queryClient, userId, playlistTracksQueryKey]);

  const reorderMutation = useMutation({
    mutationFn: (trackIds: string[]) => reorderPlaylist(queryClient, userId, id!, trackIds),
    onSuccess: onTracksEdited,
  });

  const removeMutation = useMutation({
    mutationFn: ({ shown, position }: { shown: PlaylistSnapshot; position: number }) =>
      removeFromPlaylist(queryClient, userId, id!, shown, position),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: qk.playlists(userId) });
    },
  });

  // A changed snapshot retires an override on its own, but an edit the server
  // can't tell apart (swapping two copies of one track) refetches identical
  // data, which structural sharing keeps as the same object. Drop the edit's
  // override once a refetch has succeeded; after a failed one, keep showing it.
  const retireOverride = useCallback(
    (edit: TracksOverride) => {
      if (queryClient.getQueryState(playlistTracksQueryKey)?.status !== "success") {
        return;
      }
      setOverride((current) => (current === edit ? null : current));
    },
    [queryClient, playlistTracksQueryKey],
  );

  const deleteMutation = useMutation({
    mutationFn: () => api.deletePlaylist(id!),
    onSuccess: async () => {
      await autoDownloadStore.removePlaylist(id!);
      void queryClient.invalidateQueries({ queryKey: playlistsQueryKey });
      router.back();
    },
    onError: (error) =>
      Alert.alert("Couldn't delete playlist", errorMessage(error, "Please try again.")),
  });

  const serverSaveMutation = useMutation({
    mutationFn: (enabled: boolean) =>
      api.setPlaylistTidalAutoDownload(id!, enabled),
    onSuccess: (_data, enabled) => {
      queryClient.setQueryData<Playlist>(playlistQueryKey, (p) =>
        p ? { ...p, tidal_auto_download: enabled } : p,
      );
      if (enabled) {
        void queryClient.invalidateQueries({ queryKey: playlistTracksQueryKey });
      }
    },
    onError: (error) =>
      Alert.alert(
        "Couldn't update server saving",
        errorMessage(error, "Please try again."),
      ),
  });
  const qualityMutation = useMutation({
    mutationFn: () => api.checkPlaylistTidalQuality(id!),
    onSuccess: (check) => {
      queryClient.setQueryData<PlaylistSnapshot>(playlistTracksQueryKey, (data) =>
        data ? { ...data, tidal_quality_check: check, etag: undefined } : data,
      );
      void queryClient.invalidateQueries({ queryKey: playlistTracksQueryKey });
      if (!check.total) Alert.alert(tidalQualitySummary(check));
    },
    onError: (error) =>
      Alert.alert("Couldn't check TIDAL quality", errorMessage(error, "Please try again.")),
  });
  const serverSaveEnabled = !!playlistQuery.data?.tidal_auto_download;
  const { mutate: setServerSave } = serverSaveMutation;
  const onToggleServerSave = useCallback(() => {
    void Haptics.selectionAsync();
    if (serverSaveEnabled) {
      setServerSave(false);
      return;
    }
    Alert.alert(
      "Save TIDAL tracks to the server?",
      "This playlist's TIDAL tracks are downloaded into the shared library, now and whenever more are added. The playlist then plays the library copies.",
      [
        { text: "Cancel", style: "cancel" },
        { text: "Save", onPress: () => setServerSave(true) },
      ],
    );
  }, [serverSaveEnabled, setServerSave]);

  const permissions = playlistPermissions(playlist, me);
  // Editing and deleting need the server's own data: reorder positions must
  // match the backend's list, and the offline fallback is a downloaded
  // subset in local order.
  const canEdit = permissions.canEditTracks && !!serverData;
  const canEditDetails = permissions.canEditDetails && !!playlistQuery.data;
  const canDelete = permissions.canDelete && !!playlistQuery.data;
  const showReorderMode = canEdit && reorderMode;
  // Removal is addressed by position, and the server renumbers positions after
  // every remove and reorder. The local edit predicts that renumbering, but
  // edits here aren't queued (two removes can reach the server in either
  // order) and a reorder also prunes rows the list never showed, so until the
  // refetch after an edit lands, the positions on screen may point at a
  // different track.
  const canRemove = canEdit && !activeOverride;

  useEffect(() => {
    // Permission changes from the external playlist snapshot terminate a local
    // reorder session that is no longer authorized.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    if (!canEdit && reorderMode) setReorderMode(false);
  }, [canEdit, reorderMode]);

  const rowModels = useMemo<PlaylistTrackRowModel[]>(() => {
    // One add can save a track twice with the same timestamp and adder, and
    // a drop is matched to its row by key.
    const keys = numberRepeatedKeys(localTracks.map(playlistTrackKey));
    return localTracks.map((entry, i) => ({
      key: keys[i],
      entry,
      track: localTracks === serverData?.tracks && serverTracks ? serverTracks[i] : entryToTrack(entry),
    }));
  }, [localTracks, serverData, serverTracks]);
  // What the list actually shows; the play queue follows this order too.
  const displayModels = useMemo<PlaylistTrackRowModel[]>(
    () =>
      sortTrackRows(rowModels, sortKey, sortAsc, (row) => row.entry),
    [rowModels, sortKey, sortAsc],
  );
  const tracks = useMemo<TrackListItem[]>(
    () => displayModels.map((model) => model.track),
    [displayModels],
  );
  const onTrackPress = usePlayQueue(tracks);
  const queuedForServer = playlistTidalQueued(serverData);
  const qualityCheck = permissions.canToggleTidalAutoDownload && serverSaveEnabled
    ? serverData?.tidal_quality_check
    : undefined;

  // Fresh query data is the earliest signal that entries were added, so catch
  // up here too rather than waiting for the next foreground or reconnect.
  // No-ops unless this playlist is opted in and something is actually missing.
  useEffect(() => {
    if (!id || !serverTracks?.length) return;
    void autoDownloadStore.syncWithTracks(id, serverTracks, {
      playlistName: playlist?.name, entries: serverData?.tracks,
    });
  }, [id, serverTracks, serverData?.tracks, playlist?.name]);

  // Shuffle is queue-level: start the visible tracks from a random one with
  // shuffle mode on, like CarPlay's and Siri's shuffle play, leaving the saved
  // playlist order untouched. A refused start (offline, say) changes nothing.
  const onShuffle = useCallback(() => {
    const queue = listPlaybackQueue(tracks);
    if (queue.length === 0) return;
    void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Medium);
    startShuffledListPlayback(play, queue);
  }, [tracks, play]);

  const onToggleReorder = useCallback(() => {
    void Haptics.selectionAsync();
    // The drag list isn't wired to the dock, so pin it to the predictable
    // expanded state while reordering.
    expandDock();
    // Drag indices map to the saved order, so a local sort can't stay active
    // while reordering.
    resetSort();
    setReorderMode((value) => !value);
  }, [expandDock, resetSort]);

  const { mutate: reorderTracks } = reorderMutation;
  const { mutate: removeTrack } = removeMutation;

  const onReorder = useCallback(
    ({ from, to }: ReorderableListReorderEvent) => {
      // The list replays a drop onto `rowModels`, which mirror `localTracks`;
      // an index outside them is ignored rather than saved.
      const next = playlistAfterDrop(localTracks, from, to);
      if (!serverData || !next) return;
      void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Medium);
      const edit = { base: serverData, tracks: next };
      setOverride(edit);
      reorderTracks(
        next.map((t) => t.track_id),
        {
          onSuccess: () => retireOverride(edit),
          // Restore the pre-drag order on failure. Only a refused reorder
          // refetches, so without this the UI could keep an order the server
          // never saved.
          onError: (error) => {
            setOverride(activeOverride);
            Alert.alert(
              "Couldn't reorder tracks",
              errorMessage(error, "Please try again."),
            );
          },
        },
      );
    },
    [activeOverride, localTracks, reorderTracks, retireOverride, serverData],
  );

  const onRemove = useCallback(
    (position: number) => {
      if (!serverData) return;
      void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Light);
      const edit = {
        base: serverData,
        tracks: removePlaylistEntry(localTracks, position),
      };
      setOverride(edit);
      removeTrack({ shown: serverData, position }, {
        onSuccess: () => retireOverride(edit),
        onError: (error) => {
          setOverride(activeOverride);
          Alert.alert(
            "Couldn't remove track",
            errorMessage(error, "Please try again."),
          );
        },
      });
    },
    [activeOverride, localTracks, removeTrack, retireOverride, serverData],
  );

  const onDelete = () => {
    Alert.alert(
      "Delete playlist?",
      "This can't be undone. Your library tracks won't be affected.",
      [
        { text: "Cancel", style: "cancel" },
        {
          text: "Delete",
          style: "destructive",
          onPress: () => deleteMutation.mutate(),
        },
      ],
    );
  };

  const header = useMemo(() => {
    const p = playlist;
    if (!p) return null;
    return (
      <View
        style={{
          paddingHorizontal: theme.space.lg,
          paddingTop: theme.space.sm,
          paddingBottom: theme.space.lg,
          gap: theme.space.md,
        }}
      >
        <PlaylistHero
          theme={theme}
          tracks={tracks}
          customCover={
            p.custom_cover ? { playlistId: p.id, version: p.custom_cover } : undefined
          }
        />
        <View style={{ gap: 4, alignItems: "center" }}>
          <Text
            selectable
            style={{
              color: theme.color.fg,
              fontSize: 24,
              fontWeight: "600",
              letterSpacing: -0.2,
              textAlign: "center",
            }}
          >
            {p.name}
          </Text>
          {p.description ? (
            <Text
              selectable
              style={{
                color: theme.color.fgMuted,
                fontSize: 15,
                textAlign: "center",
              }}
            >
              {p.description}
            </Text>
          ) : null}
          <View
            style={{
              flexDirection: "row",
              alignItems: "center",
              justifyContent: "center",
              gap: 6,
            }}
          >
            <Text style={{ color: theme.color.fgMuted, fontSize: 13 }}>
              {pluralize(tracks.length, "track")}
              {p.visibility === "collaborative" ? " · Collaborative" : ""}
              {p.tidal_auto_download && queuedForServer > 0
                ? ` · ${queuedForServer} saving to server`
                : ""}
            </Text>
            <PlaylistStatusGlyphs
              theme={theme}
              playlistId={p.id}
              tracks={tracks}
            />
          </View>
          {qualityCheck ? (
            <Text accessibilityLiveRegion="polite" style={{ color: theme.color.fgMuted, fontSize: 13, textAlign: "center" }}>
              {tidalQualitySummary(qualityCheck)}
            </Text>
          ) : null}
        </View>
        <View
          style={{
            flexDirection: "row",
            alignItems: "center",
            justifyContent: "center",
            gap: 12,
          }}
        >
          {tracks.length > 1 ? (
            <Pressable
              accessibilityRole="button"
              accessibilityLabel="Shuffle play"
              onPress={onShuffle}
              style={({ pressed }) => ({
                height: CONTROL_SIZE,
                width: CONTROL_SIZE,
                alignItems: "center",
                justifyContent: "center",
                backgroundColor: theme.color.bgElev1,
                borderRadius: CONTROL_SIZE / 2,
                opacity: pressed ? 0.8 : 1,
                borderCurve: "continuous",
              })}
            >
              <SymbolView name="shuffle" size={16} tintColor={theme.color.fg} />
            </Pressable>
          ) : null}
          {tracks.length > 0 ? (
            <Pressable
              accessibilityRole="button"
              accessibilityLabel="Play playlist"
              onPress={() => {
                void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Medium);
                // With shuffle mode on, start somewhere random like the artist
                // page does; from the top, every shuffled play would open on
                // the same song.
                startListPlayback(play, listPlaybackQueue(tracks), shuffle);
              }}
              style={({ pressed }) => ({
                flex: 1,
                flexDirection: "row",
                alignItems: "center",
                justifyContent: "center",
                gap: 8,
                height: CONTROL_SIZE,
                backgroundColor: theme.color.accent,
                borderRadius: CONTROL_SIZE / 2,
                opacity: pressed ? 0.85 : 1,
                borderCurve: "continuous",
              })}
            >
              <SymbolView
                name="play.fill"
                size={15}
                tintColor={theme.color.onAccent}
              />
              <Text
                style={{
                  color: theme.color.onAccent,
                  fontWeight: "600",
                  fontSize: 16,
                }}
              >
                Play
              </Text>
            </Pressable>
          ) : null}
          {tracks.length > 1 ? (
            <SortMenuButton
              theme={theme}
              sortKey={sortKey}
              sortAsc={sortAsc}
              onSelect={onSelectSort}
              onToggleDirection={onToggleSortDirection}
            />
          ) : null}
        </View>
      </View>
    );
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [
    playlist,
    tracks,
    theme,
    deleteMutation.isPending,
    canDelete,
    play,
    shuffle,
    onShuffle,
    router,
    sortKey,
    sortAsc,
    onSelectSort,
    onToggleSortDirection,
    queuedForServer,
    qualityCheck,
  ]);

  const renderDraggableItem = useCallback(
    ({ item }: { item: PlaylistTrackRowModel }) => (
      <DraggablePlaylistRow
        model={item}
        canEdit={canEdit}
        canRemove={canRemove}
        theme={theme}
        onPress={onTrackPress}
        onRemove={onRemove}
      />
    ),
    [canEdit, canRemove, theme, onTrackPress, onRemove],
  );

  const renderReadOnlyItem = useCallback(
    ({ item }: ListRenderItemInfo<PlaylistTrackRowModel>) => (
      <PlaylistTrackRow
        entry={item.entry}
        track={item.track}
        canEdit={false}
        canRemove={false}
        theme={theme}
        onPress={onTrackPress}
        onRemove={noop}
      />
    ),
    [theme, onTrackPress],
  );

  if (playlistQuery.isLoading || (!preview && tracksQuery.isLoading)) {
    return <EmptyState fill loading />;
  }
  if (playlistQuery.isError || (!preview && tracksQuery.isError) || !playlist) {
    return <EmptyState fill selectable message="Couldn't load playlist"
      action={{ label: playlistQuery.isFetching || tracksQuery.isFetching ? "Retrying…" : "Try again", disabled: playlistQuery.isFetching || tracksQuery.isFetching,
        onPress: () => { void playlistQuery.refetch(); void tracksQuery.refetch(); } }} />;
  }

  return (
    <>
      <Stack.Screen
        options={{
          title: playlist.name,
          headerLargeTitle: false,
          headerRight: () => (
            <PlaylistMoreMenu
              theme={theme}
              playlistId={playlist.id}
              playlistName={playlist.name}
              tracks={preview ? [] : tracks}
              canSeeCollaborators={permissions.canSeeCollaborators}
              canEditDetails={canEditDetails}
              canEdit={canEdit}
              reorderActive={showReorderMode}
              onEdit={() =>
                router.push({
                  pathname: "/(tabs)/(playlists)/edit/[id]",
                  params: { id: playlist.id },
                })
              }
              onToggleReorder={onToggleReorder}
              canDelete={canDelete}
              deletePending={deleteMutation.isPending}
              onOpenCollaborators={() =>
                router.push({
                  pathname: "/(tabs)/(playlists)/collaborators/[id]",
                  params: { id: playlist.id },
                })
              }
              onDelete={onDelete}
              serverSave={
                permissions.canToggleTidalAutoDownload && playlistQuery.data
                  ? {
                      enabled: serverSaveEnabled,
                      pending: serverSaveMutation.isPending,
                      onToggle: onToggleServerSave,
                      checking: qualityMutation.isPending || !!qualityCheck?.pending,
                      onCheck: () => qualityMutation.mutate(),
                    }
                  : undefined
              }
              trigger={
                <View style={{ padding: 4 }}>
                  <SymbolView
                    name="ellipsis"
                    size={17}
                    weight="semibold"
                    tintColor={theme.color.fg}
                  />
                </View>
              }
            />
          ),
        }}
      />
      {showReorderMode ? (
        <SteadyReorderableList<PlaylistTrackRowModel>
          {...TRACK_LIST_PERFORMANCE_PROPS}
          data={rowModels}
          onReorder={onReorder}
          keyExtractor={rowKeyOrIndex}
          renderItem={renderDraggableItem}
          ListHeaderComponent={header}
          // No automatic inset here: the drag math reads the raw scroll
          // offset, and the nav-bar inset adjustment skews it — grabbing a
          // row then jump-scrolled it to the top and dragged with an offset.
          // Pad the transparent header's height in by hand instead.
          style={{ flex: 1, backgroundColor: theme.color.bg }}
          contentContainerStyle={{
            paddingTop: headerHeight,
            paddingBottom: dockInset + 24,
          }}
          scrollIndicatorInsets={{ top: headerHeight, bottom: dockInset }}
          ListEmptyComponent={<PlaylistEmptyState />}
        />
      ) : (
        <FlashList
          {...TRACK_FLASH_LIST_PERFORMANCE_PROPS}
          {...dockScroll}
          data={displayModels}
          renderItem={renderReadOnlyItem}
          keyExtractor={rowKeyOrIndex}
          ListHeaderComponent={header}
          contentInsetAdjustmentBehavior="automatic"
          style={{ backgroundColor: theme.color.bg }}
          contentContainerStyle={{ paddingBottom: dockInset + 24 }}
          ListEmptyComponent={<PlaylistEmptyState />}
        />
      )}
    </>
  );
}

/**
 * Reorder-mode cell. `useReorderableDrag`/`useIsActive` read the cell context
 * that ReorderableList provides per item, so they have to live in a component
 * rendered by `renderItem` rather than in the screen.
 */
function DraggablePlaylistRow({
  model,
  canEdit,
  canRemove,
  theme,
  onPress,
  onRemove,
}: {
  model: PlaylistTrackRowModel;
  canEdit: boolean;
  canRemove: boolean;
  theme: ThemeTokens;
  onPress: (track: TrackListItem) => void;
  onRemove: (position: number) => void;
}) {
  const drag = useReorderableDrag();
  const isActive = useIsActive();
  return (
    <PlaylistTrackRow
      entry={model.entry}
      track={model.track}
      drag={drag}
      isActive={isActive}
      canEdit={canEdit}
      canRemove={canRemove}
      theme={theme}
      onPress={onPress}
      onRemove={onRemove}
    />
  );
}

const PlaylistTrackRow = memo(function PlaylistTrackRow({
  entry,
  track,
  drag,
  isActive,
  canEdit,
  canRemove,
  theme,
  onPress,
  onRemove,
}: {
  entry: PlaylistTrackEntry;
  track: TrackListItem;
  drag?: () => void;
  isActive?: boolean;
  canEdit: boolean;
  canRemove: boolean;
  theme: ThemeTokens;
  onPress: (track: TrackListItem) => void;
  onRemove: (position: number) => void;
}) {
  const canReorder = canEdit && !!drag;
  // Reordering rows go without the track menu (see the end).
  const presentation = useTrackRowPresentation(track, { menu: !canReorder });
  const { removed } = presentation;
  // A removed track stays pressable, like ListRow's disabled rows, so the
  // menu and the remove and drag buttons still work; the tap does nothing.
  const handlePress = useCallback(() => {
    if (removed) return;
    void Haptics.selectionAsync();
    onPress(track);
  }, [onPress, removed, track]);
  const handleRemove = useCallback(
    () => onRemove(entry.position),
    [entry.position, onRemove],
  );

  const row = (swipe?: SwipeRowProps) => (
    <Pressable
      onPress={handlePress}
      accessibilityRole="button"
      accessibilityLabel={presentation.accessibilityLabel}
      accessibilityHint={presentation.accessibilityHint}
      accessibilityValue={swipe?.accessibilityValue}
      accessibilityActions={swipe?.accessibilityActions}
      onAccessibilityAction={swipe?.onAccessibilityAction}
      accessibilityState={removed ? { disabled: true } : undefined}
      style={({ pressed }) => [
        styles.row,
        {
          height: theme.row.height,
          paddingLeft: theme.space.lg,
          // The edit buttons bring their own padding.
          paddingRight: canEdit ? theme.space.sm : theme.space.lg,
          gap: theme.space.md,
          backgroundColor:
            pressed || isActive ? theme.color.bgElev1 : "transparent",
        },
        presentation.dimmed ? { opacity: 0.4 } : null,
      ]}
    >
      <CoverArt
        track={track}
        size={TRACK_ART_SIZE}
        transitionMs={0}
        priority="low"
      />
      <View style={{ flex: 1, minWidth: 0 }}>
        <Text
          numberOfLines={1}
          style={{
            fontSize: 16,
            fontWeight: "500",
            color: theme.color.fg,
          }}
        >
          {presentation.title}
        </Text>
        {presentation.subtitle ? (
          <Text
            numberOfLines={1}
            style={{ fontSize: 13, color: theme.color.fgMuted }}
          >
            {presentation.subtitle}
          </Text>
        ) : null}
      </View>
      {canEdit ? (
        <>
          <Pressable
            onPress={handleRemove}
            disabled={!canRemove}
            hitSlop={8}
            style={{ padding: 8, opacity: canRemove ? 1 : 0.4 }}
            accessibilityRole="button"
            accessibilityLabel={`Remove ${presentation.title}`}
            accessibilityState={{ disabled: !canRemove }}
          >
            <SymbolView
              name="minus.circle.fill"
              size={20}
              tintColor={theme.color.danger}
            />
          </Pressable>
          {canReorder ? (
            <Pressable
              onPressIn={drag}
              hitSlop={8}
              style={{ padding: 8 }}
              accessibilityRole="button"
              accessibilityLabel={`Drag to reorder ${presentation.title}`}
            >
              <SymbolView
                name="line.3.horizontal"
                size={18}
                tintColor={theme.color.fgMuted}
              />
            </Pressable>
          ) : null}
        </>
      ) : (
        <View style={styles.detail}>
          {swipe?.favoriteMark()}
          <Text style={{ fontSize: 13, color: theme.color.fgMuted }}>
            {formatDurationMs(track.duration_ms)}
          </Text>
        </View>
      )}
    </Pressable>
  );

  // No context menu or swipes while reordering: the row has its own remove
  // and drag controls, long-press fights the drag gesture, and the SwiftUI
  // hosting view the menu wraps rows in corrupts (stale solid-color layers,
  // dropped artwork) when Fabric moves cells around during a reorder.
  if (canReorder) return row();
  return <SwipeableTrackRow track={track} presentation={presentation}>{row}</SwipeableTrackRow>;
});

function PlaylistEmptyState() {
  return (
    <EmptyState
      message="No tracks yet. Add some from the library."
      style={{ paddingVertical: 48 }}
    />
  );
}

/** Inverse of {@link entryToTrack} for offline fallback rows built from
 *  download snapshots; `position` is just the render index. */
function trackToEntry(t: TrackListItem, position: number): PlaylistTrackEntry {
  return {
    position,
    track_id: t.id,
    db_track_id: t.db_track_id,
    source: t.source,
    source_id: t.source_id,
    source_album_id: t.source_album_id,
    title: t.title,
    album_id: t.album_id,
    album_title: t.album_title,
    track_no: t.track_no,
    duration_ms: t.duration_ms,
    artist: t.artist,
    has_cover: t.has_cover,
    cover_url: t.cover_url,
    added_at: "",
  };
}

function playlistTrackKey(e: PlaylistTrackEntry): string {
  return [
    e.track_id,
    e.added_at,
    e.added_by_id ?? "",
    e.added_by ?? "",
  ].join(":");
}

const styles = StyleSheet.create({
  row: {
    flexDirection: "row",
    alignItems: "center",
  },
  detail: {
    flexDirection: "row",
    alignItems: "center",
  },
});
