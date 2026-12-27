import {
  cloneElement,
  memo,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactElement,
} from "react";
import {
  Alert,
  Pressable,
  StyleSheet,
  View,
  type GestureResponderEvent,
  type PressableProps,
} from "react-native";
import { useNavigationContainerRef, useRouter } from "expo-router";
import { Directory } from "expo-file-system";
import * as Haptics from "expo-haptics";
import { SymbolView } from "expo-symbols";
import {
  api,
  deleteOwnUploadMessage,
  errorMessage,
  libraryChanged,
  downloadStreamUrl,
  prepareTrackDownload,
  resolveTrackAlbumTarget,
  trackActions,
  useAuth,
  type TrackListItem,
} from "@music-library/core";
import { useFavorite, useFavoriteActions } from "../context/favorites";
import { useCanPlayNext, usePlayNext, usePlayTrack } from "../context/player";
import { offlineStore, useTrackUnavailableOffline } from "../lib/offline-mode";
import { AdaptiveGlass } from "./adaptive-glass";
import { setPlaylistPickerTrack } from "./playlist-picker/subject";
import { useTheme, type ThemeTokens } from "../theme/theme";
import { showActionMenu, type ActionMenuItem } from "../lib/action-menu";
import { downloadStreamToFile } from "../lib/track-download";
import { trackMenuTab } from "../lib/track-info";
import {
  getOptionalSwiftUI,
  swiftAccessibilityLabel,
  swiftButtonStyle,
  swiftControlSize,
  swiftDisabled,
  swiftFrame,
  swiftLabelStyle,
  swiftOnAppear,
  swiftOnDisappear,
  type SwiftUIComponents,
} from "./optional-swift-ui";
import type { TrackRowPresentation } from "../lib/use-track-row-presentation";
import { TrackMenuPreview } from "./track-menu-preview";

type TrackActionModel = ReturnType<typeof useTrackActionModel>;

interface RowActions {
  favorite: boolean;
  showPlayNext: boolean;
  toggleFav: ReturnType<typeof useFavoriteActions>["toggle"];
  onPlayNext: () => void;
}

interface ContextMenuHostOptions extends RowActions {
  presentation: TrackRowPresentation;
  height: number;
  /** What the row sits on, behind its press morph; the list background by default. */
  backgroundColor?: string;
}

/** Rows render a Pressable or a ListRow, both of which accept a long press. */
export type TrackRowTrigger = ReactElement<Pick<PressableProps, "onLongPress">>;

export function TrackActionsContextMenu({
  track,
  children,
  ...options
}: {
  track: TrackListItem;
  children: TrackRowTrigger;
} & ContextMenuHostOptions) {
  const swiftUI = getOptionalSwiftUI();

  if (!swiftUI) {
    return (
      <FallbackRowMenu track={track} {...options}>
        {children}
      </FallbackRowMenu>
    );
  }

  return (
    <TrackActionsContextMenuHost track={track} swiftUI={swiftUI} {...options}>
      {children}
    </TrackActionsContextMenuHost>
  );
}

function FallbackRowMenu({
  track,
  children,
  presentation,
  ...state
}: { track: TrackListItem; children: TrackRowTrigger } & ContextMenuHostOptions) {
  const theme = useTheme();
  const actions = useResolvedTrackActionModel(track, { ...state, dimmed: presentation.dimmed });
  return cloneElement(children, {
    onLongPress: (event) => {
      void Haptics.selectionAsync();
      showTrackActionMenu(track, actions, theme, Number(event.nativeEvent.target) || undefined);
    },
  });
}

function TrackActionsContextMenuHost({
  track,
  swiftUI,
  children,
  height,
  backgroundColor,
  presentation,
  ...rowActions
}: {
  track: TrackListItem;
  swiftUI: SwiftUIComponents;
  children: ReactElement;
} & ContextMenuHostOptions) {
  const theme = useTheme();
  const preview = useHeldMenuPreview(track.id);
  const { ContextMenu, Group, Host, RNHostView } = swiftUI;

  return (
    <Host
      // The list already positions the row. A host scrolled under the bar
      // can otherwise keep the navigation inset when its cell is reused.
      ignoreSafeArea="container"
      colorScheme={theme.scheme}
      style={[styles.contextHost, { height }]}
    >
      <ContextMenu>
        <ContextMenu.Items>
          <RowActionItems
            track={track}
            swiftUI={swiftUI}
            dimmed={presentation.dimmed}
            {...rowActions}
          />
        </ContextMenu.Items>
        <ContextMenu.Trigger>
          <RNHostView>
            {/* iOS shrinks the row in place on press, then morphs it into the
                preview. Rows are transparent, so without a backing the
                morphing row showed the rows behind it. Lists sit on the theme
                background, so it can't be seen in place. It wraps the row so a
                dimmed row's opacity doesn't thin it. */}
            <View
              collapsable={false}
              style={[
                styles.rowBacking,
                { backgroundColor: backgroundColor ?? theme.color.bg },
              ]}
              {...preview.touchHandlers}
            >
              {children}
            </View>
          </RNHostView>
        </ContextMenu.Trigger>
        <ContextMenu.Preview>
          <Group modifiers={preview.modifiers}>
            <RNHostView matchContents>
              <TrackMenuPreview track={track} presentation={presentation} active={preview.active} />
            </RNHostView>
          </Group>
        </ContextMenu.Preview>
      </ContextMenu>
    </Host>
  );
}

// SwiftUI needs actual menu items even before a touch (including VoiceOver
// activation). Keep the native menu intact while the row animates, the preview
// opens, or the swipe changes state. All availability comes from the row.
const RowActionItems = memo(function RowActionItems({
  track,
  swiftUI,
  ...state
}: RowActions & { track: TrackListItem; swiftUI: SwiftUIComponents; dimmed: boolean }) {
  const actions = useResolvedTrackActionModel(track, state);
  return <TrackActionItems actions={actions} swiftUI={swiftUI} />;
});

/**
 * Hold time before the preview mounts: longer than a tap, and well short of
 * the ~0.5 s iOS takes to open the menu.
 */
const PREVIEW_MOUNT_DELAY_MS = 150;
/** Finger travel that makes a touch a scroll rather than a press-and-hold. */
const PREVIEW_TOUCH_SLOP = 10;
/** Keeps the preview mounted through the menu's closing animation. */
const PREVIEW_UNMOUNT_DELAY_MS = 600;

/**
 * Mounts a row's menu preview (glass and artwork) only while a press is held
 * or the menu is open, so long lists don't build one per row. The menu taking
 * over cancels the row's touch where it started; a scroll cancels it after
 * moving. The preview's own appear/disappear marks the menu open and closed.
 */
function useHeldMenuPreview(trackId: string) {
  const [held, setHeld] = useState(false);
  const [menuOpen, setMenuOpen] = useState(false);
  const [closing, setClosing] = useState(false);
  const [previewFor, setPreviewFor] = useState(trackId);
  if (previewFor !== trackId) {
    setPreviewFor(trackId);
    setHeld(false);
    setMenuOpen(false);
    setClosing(false);
  }
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const origin = useRef({ x: 0, y: 0 });

  useEffect(
    () => () => {
      if (timer.current) clearTimeout(timer.current);
    },
    [trackId],
  );

  useEffect(() => {
    if (!closing) return;
    const t = setTimeout(() => setClosing(false), PREVIEW_UNMOUNT_DELAY_MS);
    return () => clearTimeout(t);
  }, [closing]);

  const touchHandlers = useMemo(() => {
    const clearTimer = () => {
      if (timer.current) clearTimeout(timer.current);
      timer.current = null;
    };
    const release = () => {
      clearTimer();
      setHeld(false);
    };
    const moved = (e: GestureResponderEvent) =>
      Math.hypot(
        e.nativeEvent.pageX - origin.current.x,
        e.nativeEvent.pageY - origin.current.y,
      ) > PREVIEW_TOUCH_SLOP;

    return {
      onTouchStart: (e: GestureResponderEvent) => {
        origin.current = { x: e.nativeEvent.pageX, y: e.nativeEvent.pageY };
        clearTimer();
        timer.current = setTimeout(() => {
          timer.current = null;
          setHeld(true);
        }, PREVIEW_MOUNT_DELAY_MS);
      },
      onTouchMove: (e: GestureResponderEvent) => {
        if (moved(e)) release();
      },
      onTouchEnd: release,
      onTouchCancel: (e: GestureResponderEvent) => {
        if (moved(e)) {
          release();
          return;
        }
        clearTimer();
        setHeld(true);
        // If a non-menu gesture cancelled the touch, no disappear event
        // follows. Once the menu appears, menuOpen keeps the preview alive.
        timer.current = setTimeout(release, PREVIEW_UNMOUNT_DELAY_MS);
      },
    };
  }, []);

  const modifiers = useMemo(
    () => [
      swiftOnAppear(() => setMenuOpen(true)),
      swiftOnDisappear(() => {
        setMenuOpen(false);
        setHeld(false);
        setClosing(true);
      }),
    ],
    [],
  );

  return { active: held || menuOpen || closing, touchHandlers, modifiers };
}

export function TrackActionsMenuButton({
  track,
  accessibilityLabel,
  size = 36,
}: {
  track: TrackListItem;
  accessibilityLabel: string;
  size?: number;
}) {
  const theme = useTheme();
  const actions = useTrackActionModel(track);
  const swiftUI = getOptionalSwiftUI();

  if (!swiftUI) {
    return (
      <Pressable
        onPress={(event) => {
          void Haptics.selectionAsync();
          showTrackActionMenu(track, actions, theme, Number(event.nativeEvent.target) || undefined);
        }}
        accessibilityRole="button"
        accessibilityLabel={accessibilityLabel}
        style={({ pressed }) => ({
          width: size,
          height: size,
          alignItems: "center",
          justifyContent: "center",
          opacity: pressed ? 0.55 : 1,
        })}
      >
        <CircleMenuLabel size={size} tintColor={theme.color.fg} />
      </Pressable>
    );
  }

  const { Host, Menu, RNHostView } = swiftUI;

  return (
    <Host
      colorScheme={theme.scheme}
      style={{ width: size, height: size }}
    >
      <Menu
        label={
          <RNHostView matchContents>
            <CircleMenuLabel
              size={size}
              tintColor={theme.color.fg}
            />
          </RNHostView>
        }
        modifiers={[
          swiftAccessibilityLabel(accessibilityLabel),
          swiftButtonStyle("plain"),
          swiftControlSize("small"),
          swiftLabelStyle("iconOnly"),
          swiftFrame({ width: size, height: size }),
        ]}
      >
        <TrackActionItems actions={actions} swiftUI={swiftUI} />
      </Menu>
    </Host>
  );
}

function CircleMenuLabel({
  size,
  tintColor,
}: {
  size: number;
  tintColor: string;
}) {
  return (
    <AdaptiveGlass
      interactive
      style={{
        width: size,
        height: size,
        borderRadius: size / 2,
        overflow: "hidden",
      }}
    >
      <View
        style={{
          width: size,
          height: size,
          alignItems: "center",
          justifyContent: "center",
        }}
      >
        <SymbolView
          name="ellipsis"
          size={18}
          weight="semibold"
          tintColor={tintColor}
        />
      </View>
    </AdaptiveGlass>
  );
}

function TrackActionItems({
  actions,
  swiftUI,
}: {
  actions: TrackActionModel;
  swiftUI: SwiftUIComponents;
}) {
  const { Button, ControlGroup, Divider, Section } = swiftUI;

  return (
    <>
      <ControlGroup>
        <Button
          label="Play"
          systemImage="play.fill"
          modifiers={[swiftDisabled(!actions.available)]}
          onPress={actions.play}
        />
        <Button
          label={
            actions.favorite ? "Remove from favorites" : "Add to favorites"
          }
          systemImage={actions.favorite ? "heart.slash" : "heart"}
          onPress={actions.toggleFavorite}
        />
        <Button
          label="Track info"
          systemImage="info.circle"
          onPress={actions.openInfo}
        />
        {actions.canShare ? (
          <Button
            label="Share…"
            systemImage="square.and.arrow.up"
            onPress={actions.openShare}
          />
        ) : null}
      </ControlGroup>
      <Divider />
      <Section title="Actions">
        {actions.available && (
          <Button label="Go to song radio" systemImage="dot.radiowaves.left.and.right" onPress={actions.openRadio} />
        )}
        {actions.showPlayNext ? (
          <Button
            label="Play next"
            systemImage="text.line.first.and.arrowtriangle.forward"
            modifiers={[swiftDisabled(!actions.canPlayNext)]}
            onPress={actions.playNext}
          />
        ) : null}
        <Button
          label="Add to playlist…"
          systemImage="plus.rectangle.on.folder"
          onPress={actions.openPlaylistPicker}
        />
        <Button
          label={actions.downloading ? "Downloading…" : "Download file…"}
          systemImage="arrow.down.doc"
          modifiers={[swiftDisabled(actions.downloading || !actions.available)]}
          onPress={actions.download}
        />
      </Section>
      {actions.hasAlbum ? (
        <>
          <Divider />
          <Section title="Library">
            <Button
              label="View album"
              systemImage="square.stack"
              onPress={actions.openAlbum}
            />
          </Section>
        </>
      ) : null}
      {actions.canEditMetadata || actions.hasEditableAlbum ? (
        <>
          <Divider />
          <Section title="Edit">
            {actions.canEditMetadata ? (
              <Button
                label="Edit metadata"
                systemImage="pencil"
                onPress={actions.openEditMetadata}
              />
            ) : null}
            {actions.hasEditableAlbum ? (
              <Button
                label="Edit album & cover"
                systemImage="photo"
                onPress={actions.openEditAlbum}
              />
            ) : null}
          </Section>
        </>
      ) : null}
      {actions.owned ? (
        <>
          <Divider />
          <Button
            label={actions.deleting ? "Deleting…" : "Delete from my library"}
            systemImage="trash"
            role="destructive"
            modifiers={[swiftDisabled(actions.deleting)]}
            onPress={actions.deleteTrack}
          />
        </>
      ) : null}
    </>
  );
}

/** Standalone menu buttons resolve their own state. Rows already have it. */
export function useTrackActionModel(track: TrackListItem) {
  const playNextTrack = usePlayNext();
  const onPlayNext = useCallback(() => {
    if (playNextTrack([track])) {
      void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Light);
    }
  }, [playNextTrack, track]);
  const showPlayNext = useCanPlayNext(track.id);
  const dimmed = useTrackUnavailableOffline(track.id);
  const favorite = useFavorite(track.id);
  const { toggle: toggleFav } = useFavoriteActions();
  return useResolvedTrackActionModel(track, {
    onPlayNext, showPlayNext, dimmed, favorite, toggleFav,
  });
}

function useResolvedTrackActionModel(
  track: TrackListItem,
  { onPlayNext, showPlayNext, dimmed, favorite, toggleFav }: RowActions & { dimmed: boolean },
) {
  const router = useRouter();
  const navigation = useNavigationContainerRef();
  const playTrack = usePlayTrack();
  const { me } = useAuth();
  const actions = trackActions(track, { isAdmin: me?.role === "admin" });
  const [downloading, setDownloading] = useState(false);
  const [deleting, setDeleting] = useState(false);

  const play = useCallback(() => {
    // Dropped from TIDAL with no library copy: nothing to stream.
    if (track.unavailable) return;
    playTrack(track);
  }, [playTrack, track]);

  const toggleFavorite = useCallback(() => {
    void Haptics.impactAsync(Haptics.ImpactFeedbackStyle.Light);
    void toggleFav(track);
  }, [toggleFav, track]);

  // Track Info, the album and the editors open in the current tab's stack,
  // which carries them all, so the tab never changes; over the tabs (Now
  // Playing) they open in the tab underneath, once the sheet closes.
  const openInTab = useCallback(
    (
      screen:
        | "radio/[id]"
        | "track/[id]"
        | "track/edit"
        | "albums/[id]"
        | "tidal-albums/[id]"
        | "albums/edit",
      id: string,
    ) => {
      const place = trackMenuTab(
        navigation.isReady() ? navigation.getRootState() : undefined,
      );
      if (place?.cover) router.dismiss(place.cover);
      // Already on top there (the menu on Track Info itself).
      if (place?.top?.name === screen && place.top.params?.id === id) return;
      router.push({
        pathname: `/(tabs)/${place?.tab ?? "(library)"}/${screen}`,
        params: { id },
      });
    },
    [navigation, router],
  );

  const openAlbum = useCallback(() => {
    void (async () => {
      try {
        const target = await resolveTrackAlbumTarget(track);
        if (target) {
          openInTab(target.kind === "tidal" ? "tidal-albums/[id]" : "albums/[id]", target.id);
          return;
        }

        Alert.alert("Album unavailable", "No album was found for this track.");
      } catch (error) {
        Alert.alert(
          "Album unavailable",
          errorMessage(error, "Please try again."),
        );
      }
    })();
  }, [openInTab, track]);

  const openInfo = useCallback(() => {
    openInTab("track/[id]", track.id);
  }, [openInTab, track.id]);

  // Admin-only: jump to the metadata editor for this track.
  const openEditMetadata = useCallback(() => {
    openInTab("track/edit", track.id);
  }, [openInTab, track.id]);

  // Admin-only: edit the album this track belongs to — that's where cover
  // art lives, since artwork is shared across an album.
  const openEditAlbum = useCallback(() => {
    if (!track.album_id) return;
    openInTab("albums/edit", track.album_id);
  }, [openInTab, track.album_id]);

  const openPlaylistPicker = useCallback(() => {
    setPlaylistPickerTrack(track);
    router.push({
      pathname: "/playlist-picker",
      params: { trackId: track.id },
    });
  }, [router, track]);

  const openShare = useCallback(() => {
    router.push({
      pathname: "/share-track",
      params: { trackId: track.id },
    });
  }, [router, track.id]);

  const download = useCallback(async () => {
    if (downloading || track.unavailable) return;
    if (offlineStore.playbackSyncSuspended()) {
      Alert.alert("Download unavailable", "Connect to the server to save a tagged copy.");
      return;
    }
    // Ask for the folder before any network work, so the picker opens at once
    // and backing out of it costs nothing.
    let selectedDir: Directory;
    try {
      selectedDir = await Directory.pickDirectoryAsync();
    } catch (error) {
      if (isPickerCancellation(error)) return;
      Alert.alert(
        "Download failed",
        error instanceof Error ? error.message : "Please try again.",
      );
      return;
    }
    if (offlineStore.playbackSyncSuspended()) return;
    setDownloading(true);
    try {
      const { filename, ext } = await prepareTrackDownload(track);
      if (offlineStore.playbackSyncSuspended()) return;
      const file = await downloadStreamToFile(downloadStreamUrl(track.id), selectedDir, filename, ext);

      void Haptics.notificationAsync(Haptics.NotificationFeedbackType.Success);
      Alert.alert("Downloaded", file.uri.startsWith("content://") ? "Saved to the selected folder." : `Saved ${file.name}.`);
    } catch (error) {
      Alert.alert(
        "Download failed",
        error instanceof Error ? error.message : "Please try again.",
      );
    } finally {
      setDownloading(false);
    }
  }, [downloading, track]);

  // Personal uploads only (track.owned). Hard delete: the server removes the
  // DB row and the uploaded file, so confirm before firing.
  const deleteTrack = useCallback(() => {
    Alert.alert(
      "Delete track",
      deleteOwnUploadMessage(track),
      [
        { text: "Cancel", style: "cancel" },
        {
          text: "Delete",
          style: "destructive",
          onPress: () => {
            void (async () => {
              setDeleting(true);
              try {
                await api.deleteTrack(track.id);
                void Haptics.notificationAsync(
                  Haptics.NotificationFeedbackType.Success,
                );
                libraryChanged.emit();
              } catch (error) {
                void Haptics.notificationAsync(
                  Haptics.NotificationFeedbackType.Error,
                );
                Alert.alert(
                  "Delete failed",
                  errorMessage(error, "Please try again."),
                );
              } finally {
                setDeleting(false);
              }
            })();
          },
        },
      ],
    );
  }, [track]);

  return {
    canEditMetadata: actions.editMetadata,
    canShare: actions.share,
    deleteTrack,
    deleting,
    download,
    downloading,
    favorite,
    hasAlbum: actions.viewAlbum,
    // Edit Album & Cover is mobile-only; web edits albums from the album page.
    hasEditableAlbum: actions.editAlbum,
    openAlbum,
    openEditAlbum,
    openEditMetadata,
    openInfo,
    openRadio: () => openInTab("radio/[id]", track.id),
    openPlaylistPicker,
    openShare,
    owned: actions.deleteOwnUpload,
    // Dropped from TIDAL with no library copy: no stream to play or save.
    available: actions.play,
    play,
    // A track that can't play here can't be queued either.
    canPlayNext: actions.play && !dimmed,
    playNext: onPlayNext,
    showPlayNext,
    toggleFavorite,
  };
}

/** The iPad dock and devices without SwiftUI share the same native sheet. */
export function showTrackActionMenu(
  track: TrackListItem,
  actions: TrackActionModel,
  theme: ThemeTokens,
  anchor?: number,
) {
  const items: ActionMenuItem[] = [
    { label: "Play", onPress: actions.play, disabled: !actions.available },
    {
      label: actions.favorite
        ? "Remove from favorites"
        : "Add to favorites",
      onPress: actions.toggleFavorite,
    },
    { label: "Track info", onPress: actions.openInfo },
    ...(actions.canShare ? [{ label: "Share…", onPress: actions.openShare }] : []),
    ...(actions.available ? [{ label: "Go to song radio", onPress: actions.openRadio }] : []),
    ...(actions.showPlayNext
      ? [{ label: "Play next", onPress: actions.playNext, disabled: !actions.canPlayNext }]
      : []),
    { label: "Add to playlist…", onPress: actions.openPlaylistPicker },
    {
      label: actions.downloading ? "Downloading…" : "Download file…",
      onPress: actions.download,
      disabled: actions.downloading || !actions.available,
    },
  ];

  if (actions.hasAlbum) {
    items.push({ label: "View album", onPress: actions.openAlbum });
  }
  if (actions.canEditMetadata) {
    items.push({
      label: "Edit metadata",
      onPress: actions.openEditMetadata,
    });
  }
  if (actions.hasEditableAlbum) {
    items.push({
      label: "Edit album & cover",
      onPress: actions.openEditAlbum,
    });
  }
  if (actions.owned) {
    items.push({
      label: actions.deleting ? "Deleting…" : "Delete from my library",
      onPress: actions.deleteTrack,
      destructive: true,
      disabled: actions.deleting,
    });
  }

  showActionMenu({
    title: track.title,
    message: track.artist ?? undefined,
    items,
    tintColor: theme.color.accent,
    userInterfaceStyle: theme.scheme,
    anchor,
  });
}

const styles = StyleSheet.create({
  contextHost: {
    width: "100%",
  },
  rowBacking: {
    flex: 1,
  },
});

/** expo-file-system rejects with this when the user dismisses the picker. */
function isPickerCancellation(error: unknown): boolean {
  return (
    typeof error === "object" &&
    error !== null &&
    (error as { code?: unknown }).code === "ERR_FILE_PICKING_CANCELLED"
  );
}
