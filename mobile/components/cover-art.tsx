import { memo, useSyncExternalStore, type ReactNode } from "react";
import { PixelRatio, StyleSheet, View } from "react-native";
import { Image, type ImageProps } from "expo-image";
import { albumArtUrl, trackArtUrl, type TrackSource } from "@music-library/core";
import { useTheme } from "../theme/theme";
import { downloadStore } from "../lib/downloads";

interface Props {
  /** Track source; cover URL comes from the shared `trackArtUrl` helper. */
  track?: { id: string; album_id?: string | null; has_cover?: boolean; cover_url?: string | null };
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
  const localCover = useSyncExternalStore(
    downloadStore.subscribe,
    () => downloadStore.coverUriFor(track?.id),
    () => downloadStore.coverUriFor(track?.id),
  );
  const uri =
    localCover ??
    (track
      ? trackArtUrl(track, requestSize)
      : album
        ? albumArtUrl(album, requestSize)
        : null);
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
        <Image
          source={{ uri }}
          style={frameSize}
          contentFit="cover"
          transition={transitionMs}
          cachePolicy="memory-disk"
          priority={priority}
          allowDownscaling
          decodeFormat="rgb"
          blurRadius={blurRadius}
          recyclingKey={
            recyclingKey ??
            `${track ? (track.album_id ?? track.id) : album?.id}:${requestSize}${localCover ? ":local" : ""}`
          }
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
