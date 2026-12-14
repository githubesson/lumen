import * as Haptics from "expo-haptics";
import { displayText, type TrackListItem } from "@music-library/core";
import { View, type StyleProp, type ViewStyle } from "react-native";
import { CoverArt } from "../cover-art";
import { ShelfTile } from "../shelf-tile";

export const SHELF_TILE_SIZE = 124;
const placeholder = { width: SHELF_TILE_SIZE, height: SHELF_TILE_SIZE };

/**
 * Track tile for horizontal home shelves. Fires a selection haptic, then
 * hands the track to the shelf's play-queue handler.
 */
export function TrackTile({
  track,
  onPress,
  showArtwork = true,
  style,
}: {
  track: TrackListItem;
  onPress: (t: TrackListItem) => void;
  showArtwork?: boolean;
  style?: StyleProp<ViewStyle>;
}) {
  const title = displayText(track.title);
  const artist = displayText(track.artist);
  return (
    <ShelfTile
      artwork={showArtwork
        ? <CoverArt track={track} size={SHELF_TILE_SIZE} priority="low" />
        : <View style={placeholder} />
      }
      title={title}
      subtitle={artist || undefined}
      width={SHELF_TILE_SIZE}
      accessibilityLabel={artist ? `${title} by ${artist}` : title}
      onPress={() => {
        void Haptics.selectionAsync();
        onPress(track);
      }}
      style={style}
    />
  );
}

/**
 * Album tile for horizontal home shelves. Haptics belong to the caller's
 * navigation handler, so pressing simply reports the album id.
 */
export function AlbumTile({
  id,
  hasCover,
  title: rawTitle,
  subtitle: rawSubtitle,
  onPress,
  showArtwork = true,
  style,
}: {
  id: string;
  hasCover?: boolean;
  title: string;
  subtitle?: string;
  onPress: (id: string) => void;
  showArtwork?: boolean;
  style?: StyleProp<ViewStyle>;
}) {
  const title = displayText(rawTitle);
  const subtitle = displayText(rawSubtitle) || undefined;
  return (
    <ShelfTile
      artwork={showArtwork
        ? <CoverArt album={{ id, has_cover: hasCover }} size={SHELF_TILE_SIZE} priority="low" />
        : <View style={placeholder} />
      }
      title={title}
      subtitle={subtitle}
      width={SHELF_TILE_SIZE}
      accessibilityLabel={subtitle ? `${title} by ${subtitle}` : title}
      onPress={() => onPress(id)}
      style={style}
    />
  );
}
