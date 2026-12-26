import { memo, useSyncExternalStore, type ReactNode } from "react";
import { PixelRatio, StyleSheet, View } from "react-native";
import type { ImageProps } from "expo-image";
import { CachedArtwork } from "./cached-artwork";
import { useAlbumCoverRevision } from "../lib/album-cover-revisions";
import { albumArtUrl, trackArtUrl, trackListArtUrl, type TrackArtSource, type TrackSource } from "@music-library/core";
import { useTheme } from "../theme/theme";
import { downloadStore } from "../lib/downloads";

interface Props {
  track?: TrackArtSource;
  /** Honor the browse response's thumbnail hint only in the track list. */
  listRow?: boolean;
  /** Album source; cover URL comes from `albumArtUrl`. */
  album?: { id: string; has_cover?: boolean; cover_url?: string; source?: TrackSource };
  size: number;
  transitionMs?: number;
  priority?: ImageProps["priority"];
  recyclingKey?: string;
  /** Fill the parent while requesting the same resolution as a square cover. */
  fill?: boolean;
  /** Corner radius override; defaults to the theme's small radius. Use 0 when a parent surface does the clipping. */
  radius?: number;
  /** Blur a backdrop over the parent's colour, leaving it visible while the cover is missing. */
  blurRadius?: number;
  /** Shown in the centre of the frame when the item has no artwork. */
  fallback?: ReactNode;
}

/**
 * Square cover artwork for a track or an album, reusing the shared URL
 * helpers so every row pointing at the same album hits the same URL and
 * benefits from the HTTP cache. Placeholder is a subtle background so
 * empty-state isn't jarring.
 */
function CoverArtImpl({
  track,
  listRow,
  album,
  size,
  transitionMs = 120,
  priority,
  recyclingKey,
  fill,
  radius,
  blurRadius,
  fallback,
}: Props) {
  const theme = useTheme();
  const requestSize = Math.max(1, Math.round(size * PixelRatio.get()));
  // A downloaded track keeps its cover on disk; prefer it so offline pages and
  // the now-playing hero render artwork with no network. Per-track selector →
  // only the affected cover re-renders when a download lands.
  const albumId = track?.album_id ?? album?.id;
  const revision = useAlbumCoverRevision(albumId);
  const localArtwork = () =>
    downloadStore.coverUriFor(track?.id) ?? downloadStore.albumCoverUriFor(albumId);
  const localCover = useSyncExternalStore(
    downloadStore.subscribe,
    localArtwork,
    localArtwork,
  );
  const resolveTrackArt = listRow ? trackListArtUrl : trackArtUrl;
  // An album edit supersedes an older downloaded image. Keep the local
  // copy available offline until its replacement has been downloaded.
  const uri = localCover && !revision
    ? localCover
    : (track
        ? resolveTrackArt(track, requestSize, revision)
        : album
          ? albumArtUrl(album, requestSize, revision)
          : null) ?? localCover;
  const frameSize = fill ? StyleSheet.absoluteFill : { width: size, height: size };
  return (
    <View
      style={[
        styles.frame,
        frameSize,
        {
          borderRadius: radius ?? theme.radius.sm,
          backgroundColor: blurRadius ? "transparent" : theme.color.bgElev2,
        },
      ]}
    >
      {uri ? (
        <CachedArtwork
          source={{ uri }}
          offlineUri={localCover}
          style={frameSize}
          contentFit="cover"
          transition={transitionMs}
          cachePolicy="memory-disk"
          priority={priority}
          allowDownscaling
          decodeFormat="rgb"
          blurRadius={blurRadius}
          recyclingKey={recyclingKey ?? uri}
        />
      ) : fallback ? (
        <View style={styles.fallback}>{fallback}</View>
      ) : null}
    </View>
  );
}

const styles = StyleSheet.create({
  frame: {
    overflow: "hidden",
    borderCurve: "continuous",
  },
  fallback: {
    flex: 1,
    alignItems: "center",
    justifyContent: "center",
  },
});

export const CoverArt = memo(CoverArtImpl);
