import { useCallback } from "react";
import { ScrollView, Text, View } from "react-native";
import { useRouter } from "expo-router";
import { useQuery } from "@tanstack/react-query";
import { api, useAuth, type DiscoveryMix, type TrackListItem } from "@music-library/core";
import { useUtcDay } from "@music-library/core/replay/use-local-day";
import { mixArtwork, radioOptions, useReleaseCheck } from "@music-library/core/player/discovery";
import { usePlayTrack } from "../../context/player";
import { subscribeAppActive } from "../../lib/app-resume";
import { useIsOffline } from "../../lib/offline-mode";
import { qk } from "../../lib/query-keys";
import { listPlaybackQueue } from "../../lib/use-play-queue";
import { useTheme } from "../../theme/theme";
import { PrimaryButton, SecondaryButton } from "../buttons";
import { CoverArt } from "../cover-art";
import { useBottomDockInset, useDockScrollHandler } from "../dock/dock-context";
import { HorizontalShelf } from "../horizontal-shelf";
import { ShelfTile } from "../shelf-tile";
import { TrackRow } from "../track-row";

export function useDiscovery() {
  const { me } = useAuth();
  const day = useUtcDay(subscribeAppActive);
  const offline = useIsOffline();
  return useQuery({
    queryKey: qk.discovery(me?.id, day),
    queryFn: ({ signal }) => api.getDiscovery({ signal }),
    staleTime: 5 * 60 * 1000,
    enabled: !!me && !offline,
  });
}

function MixArt({ mix, size }: { mix: DiscoveryMix; size: number }) {
  const theme = useTheme();
  const covers = mixArtwork(mix.tracks);
  return (
    <View style={{
      width: size, height: size, flexDirection: "row", flexWrap: "wrap",
      overflow: "hidden", borderRadius: theme.radius.md, borderCurve: "continuous",
      backgroundColor: theme.color.bgElev2, alignItems: "center", justifyContent: "center",
    }}>
      {covers.length ? covers.map((track) => (
        <CoverArt key={track.id} track={track} radius={0} size={covers.length === 4 ? size / 2 : size} />
      )) : <Text style={{ fontSize: 36, color: theme.color.fgMuted }}>♫</Text>}
    </View>
  );
}

const MIX_TILE_SIZE = 144;

export function MixShelf({ mixes }: { mixes: DiscoveryMix[] }) {
  const router = useRouter();
  return (
    <HorizontalShelf
      data={mixes}
      tileWidth={MIX_TILE_SIZE}
      renderTile={(mix) => (
        <ShelfTile
          key={mix.id}
          artwork={<MixArt mix={mix} size={MIX_TILE_SIZE} />}
          width={MIX_TILE_SIZE}
          title={mix.title}
          subtitle={mix.subtitle}
          accessibilityLabel={`${mix.title}, ${mix.subtitle}`}
          onPress={() => router.push({ pathname: "/(tabs)/mix", params: { id: mix.id } })}
        />
      )}
    />
  );
}

export function MixList({ mix: base, seed }: { mix: DiscoveryMix; seed?: string }) {
  const theme = useTheme();
  const dockInset = useBottomDockInset();
  const scroll = useDockScrollHandler();
  const play = usePlayTrack();
  const offline = useIsOffline();
  const { mix, info, warning, pending, check, radar } = useReleaseCheck(base);
  const start = useCallback((track?: TrackListItem) => {
    const queue = listPlaybackQueue(mix.tracks);
    const first = track ?? queue[0];
    if (first) play(first, queue, seed ? radioOptions(seed, mix) : undefined);
  }, [mix, play, seed]);
  return (
    <ScrollView
      {...scroll}
      contentInsetAdjustmentBehavior="automatic"
      style={{ flex: 1, backgroundColor: theme.color.bg }}
      contentContainerStyle={{ paddingBottom: dockInset + theme.space.xl }}
      scrollIndicatorInsets={{ bottom: dockInset }}
    >
      <View style={{ padding: theme.space.lg, gap: theme.space.md }}>
        <View style={{ alignItems: "center", gap: theme.space.sm }}>
          {seed && mix.tracks[0]
            ? <CoverArt track={mix.tracks[0]} size={200} />
            : <MixArt mix={mix} size={200} />}
          <Text style={{ color: theme.color.fg, fontSize: 24, fontWeight: "700", textAlign: "center" }}>
            {mix.title}
          </Text>
          <Text style={{ color: theme.color.fgMuted, fontSize: 15, textAlign: "center" }}>
            {mix.subtitle}
          </Text>
        </View>
        {radar && !offline && (
          <SecondaryButton label="Check TIDAL" disabled={pending} onPress={() => void check()} />
        )}
        {!!info && <Text accessibilityLiveRegion="polite" style={{ color: theme.color.fgMuted }}>{info}</Text>}
        {!!warning && <Text accessibilityRole="alert" style={{ color: theme.color.fg }}>{warning}</Text>}
        {mix.tracks.length ? (
          <PrimaryButton label={seed ? "Start radio" : "Play mix"} onPress={() => start()} />
        ) : (
          <Text style={{ color: theme.color.fgMuted, textAlign: "center" }}>
            No new releases yet. Play or favorite more music to shape your recommendations.
          </Text>
        )}
      </View>
      {mix.tracks.map((track) => <TrackRow key={track.id} track={track} onPress={start} />)}
    </ScrollView>
  );
}
