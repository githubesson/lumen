import { Pressable, StyleSheet, Text, View, useWindowDimensions } from "react-native";
import * as Haptics from "expo-haptics";
import { Image } from "expo-image";
import { SymbolView } from "expo-symbols";
import type { TrackListItem } from "@music-library/core";
import vinylRecord from "../../assets/images/vinyl-record.webp";
import { useTrackRowPresentation } from "../../lib/use-track-row-presentation";
import { useTheme } from "../../theme/theme";
import { CoverArt } from "../cover-art";

// Keep the cover URL stable during split-view resizing. At 2x and 3x this
// matches the server's 512px and 768px thumbnails.
const MAX_SLEEVE = 256;

/** The sleeve and the backdrop share a cover, including when downloaded. */
export function ResumeCard({
  track,
  onPress,
}: {
  track: TrackListItem;
  onPress: (track: TrackListItem) => void;
}) {
  const { color, space, radius } = useTheme();
  const { width } = useWindowDimensions();
  const song = useTrackRowPresentation(track, { menu: false });
  const sleeve = Math.min(Math.round((width - 2 * space.lg) * 0.53), MAX_SLEEVE);
  const record = sleeve - 4;
  const textTop = sleeve + 2 * space.xl;

  return (
    <Pressable
      accessibilityRole="button"
      accessibilityLabel={`Resume ${song.accessibilityLabel}`}
      accessibilityHint={song.accessibilityHint}
      accessibilityState={{ disabled: song.removed }}
      disabled={song.removed}
      onPress={() => {
        void Haptics.selectionAsync();
        onPress(track);
      }}
      style={({ pressed }) => ({
        marginHorizontal: space.lg,
        borderRadius: radius.lg + space.xs,
        borderCurve: "continuous",
        backgroundColor: "#25252B",
        overflow: "hidden",
        padding: space.lg + space.xs,
        paddingTop: space.xl,
        gap: space.xl,
        opacity: (song.dimmed ? 0.5 : 1) * (pressed ? 0.8 : 1),
      })}
    >
      <CoverArt track={track} size={MAX_SLEEVE} radius={0} fill blurRadius={44} />
      {/* The fade reaches the same contrast when the title grows to two lines. */}
      <View
        style={[
          StyleSheet.absoluteFill,
          {
            experimental_backgroundImage:
              `linear-gradient(to bottom, rgba(0,0,0,0.12) 0%, rgba(0,0,0,0.34) ${sleeve * 0.8}px, rgba(0,0,0,0.65) ${textTop}px, rgba(0,0,0,0.85) 100%)`,
          },
        ]}
      />
      <View style={{ alignSelf: "center", width: Math.round(sleeve * 1.56) }}>
        <Image
          source={vinylRecord}
          style={{
            position: "absolute",
            alignSelf: "flex-end",
            top: 2,
            width: record,
            height: record,
          }}
        />
        <View
          style={{
            width: sleeve,
            height: sleeve,
            borderRadius: radius.sm,
            boxShadow: "0 6px 16px rgba(0,0,0,0.44)",
          }}
        >
          <CoverArt
            track={track}
            size={MAX_SLEEVE}
            fill
            priority="high"
            fallback={
              <SymbolView
                name={{ ios: "music.note", android: "music_note", web: "music_note" }}
                size={Math.round(sleeve * 0.22)}
                tintColor={color.fgMuted}
              />
            }
          />
        </View>
      </View>
      <View style={{ flexDirection: "row", alignItems: "center", gap: space.md }}>
        <View style={{ flex: 1, gap: 2 }}>
          <Text
            style={{ color: "#FFFFFFCC", fontSize: 11, fontWeight: "700", letterSpacing: 1.2 }}
          >
            JUMP BACK IN
          </Text>
          <Text
            numberOfLines={2}
            style={{ color: "#FFFFFF", fontSize: 24, fontWeight: "700", letterSpacing: -0.5 }}
          >
            {song.title}
          </Text>
          {song.subtitle ? (
            <Text numberOfLines={1} style={{ color: "#FFFFFFD9", fontSize: 15 }}>
              {song.subtitle}
            </Text>
          ) : null}
        </View>
        <View
          style={{
            backgroundColor: "#FFFFFF",
            width: 50,
            height: 50,
            borderRadius: 25,
            justifyContent: "center",
            alignItems: "center",
            paddingLeft: 3,
          }}
        >
          <SymbolView
            name={{ ios: "play.fill", android: "play_arrow", web: "play_arrow" }}
            size={23}
            tintColor="#111111"
          />
        </View>
      </View>
    </Pressable>
  );
}
