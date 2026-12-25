import {
  LYRICS_NOT_FOUND_MESSAGE,
  PROVISIONAL_LYRICS_RETRY_MS,
  lyricsContent,
  lyricsErrorMessage,
  lyricsRequest,
  lyricsTimingDuration,
  type SyncedLine,
} from "@music-library/core/lyrics";
import { useActiveLyric } from "@music-library/core/player/use-active-lyric";
import {
  createContext,
  forwardRef,
  memo,
  useCallback,
  useContext,
  useEffect,
  useImperativeHandle,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  ActivityIndicator,
  ScrollView,
  Text,
  View,
  type TextStyle,
} from "react-native";
import { FlashList, type FlashListRef, type ListRenderItemInfo } from "@shopify/flash-list";
import { useQuery } from "@tanstack/react-query";
import { ApiError, api, type LyricsResult, type TrackListItem } from "@music-library/core";
import Animated, {
  Easing,
  FadeIn,
  FadeOut,
  interpolateColor,
  useAnimatedStyle,
  useSharedValue,
  withTiming,
} from "react-native-reanimated";
import { usePlayerTime } from "../../context/player";
import { qk } from "../../lib/query-keys";
import { useTheme, withAlpha } from "../../theme/theme";

interface LyricsTranslation extends LyricsTranslationState {
  trackId: TrackListItem["id"];
  /** The lyrics it was made from. `lines` is keyed by their line numbers. */
  source: string;
  lines: Record<number, string>;
}

export interface LyricsTranslationRequest {
  sourceLanguage: string | null;
  targetLanguage: string;
}

export interface LyricsTranslationState extends LyricsTranslationRequest {
  visible: boolean;
}

type LyricsTranslationResult =
  | { success: true; detectedSourceLanguage: string | null }
  | { success: false; message: string };

export interface LyricsSectionHandle {
  translate: (
    request: LyricsTranslationRequest,
  ) => Promise<LyricsTranslationResult>;
  setTranslationVisible: (visible: boolean) => void;
}

interface LyricsSectionProps {
  track: TrackListItem;
  onAvailabilityChange?: (
    trackId: TrackListItem["id"],
    available: boolean,
  ) => void;
  onTranslationChange?: (
    trackId: TrackListItem["id"],
    translation: LyricsTranslationState | null,
  ) => void;
}

/** How long lyrics without word timings are kept before asking for better ones. */
const LINE_TIMED_STALE_MS = 24 * 60 * 60_000;

/** How much a result has to show: word timings beat line timings, which beat plain text. */
function lyricsDetail(result: LyricsResult): number {
  const content = lyricsContent(result);
  if (content.kind === "synced") return content.lines.some((line) => line.wordTimes) ? 3 : 2;
  return content.kind === "plain" ? 1 : 0;
}

/**
 * Ask for lyrics, keeping the saved ones unless the answer is as good. While a
 * provider is down the server answers with lesser lyrics, or 404 for none, and
 * neither should cost a downloaded track the lyrics it already has.
 */
async function fetchLyrics(
  request: ReturnType<typeof lyricsRequest>,
  saved: LyricsResult | undefined,
): Promise<LyricsResult> {
  try {
    const found = await api.getLyrics(request);
    return saved && lyricsDetail(found) < lyricsDetail(saved) ? saved : found;
  } catch (error) {
    if (saved && error instanceof ApiError && error.status === 404) return saved;
    throw error;
  }
}

const MAX_CACHED_TRANSLATIONS = 24;
const translationCache = new Map<string, LyricsTranslation>();
const latestTranslationKeyByTrack = new Map<TrackListItem["id"], string>();

function translationCacheKey(
  trackId: TrackListItem["id"],
  sourceLanguage: string | null,
  targetLanguage: string,
): string {
  return JSON.stringify([trackId, sourceLanguage, targetLanguage]);
}

function cachedTranslation(
  trackId: TrackListItem["id"],
  sourceLanguage: string | null,
  targetLanguage: string,
): LyricsTranslation | null {
  return (
    translationCache.get(
      translationCacheKey(trackId, sourceLanguage, targetLanguage),
    ) ?? null
  );
}

function latestCachedTranslation(
  trackId: TrackListItem["id"],
): LyricsTranslation | null {
  const key = latestTranslationKeyByTrack.get(trackId);
  return key ? (translationCache.get(key) ?? null) : null;
}

function cacheTranslation(translation: LyricsTranslation): void {
  const key = translationCacheKey(
    translation.trackId,
    translation.sourceLanguage,
    translation.targetLanguage,
  );
  translationCache.delete(key);
  translationCache.set(key, translation);
  latestTranslationKeyByTrack.set(translation.trackId, key);

  while (translationCache.size > MAX_CACHED_TRANSLATIONS) {
    const oldestKey = translationCache.keys().next().value;
    if (typeof oldestKey !== "string") break;
    const oldest = translationCache.get(oldestKey);
    translationCache.delete(oldestKey);
    if (
      oldest &&
      latestTranslationKeyByTrack.get(oldest.trackId) === oldestKey
    ) {
      latestTranslationKeyByTrack.delete(oldest.trackId);
    }
  }
}

/** Mirrors frontend `.player-lyrics-scroll-line` / `.player-lyric-word` timings. */
const LINE_TRANSITION = {
  duration: 320,
  easing: Easing.bezier(0.22, 1, 0.36, 1),
};

const WORD_TRANSITION = {
  duration: 220,
  easing: Easing.bezier(0.22, 1, 0.36, 1),
};

/** Frontend active-word glow: `text-shadow: 0 0 20px fg@16%`. */
const WORD_GLOW_RADIUS = 20;
const WORD_GLOW_ALPHA = 0.16;

export const LyricsSection = forwardRef<
  LyricsSectionHandle,
  LyricsSectionProps
>(function LyricsSection(
  { track, onAvailabilityChange, onTranslationChange },
  ref,
) {
  const theme = useTheme();
  const [translation, setTranslation] = useState<LyricsTranslation | null>(() =>
    latestCachedTranslation(track.id),
  );
  const [translatingTrackId, setTranslatingTrackId] = useState<
    TrackListItem["id"] | null
  >(null);
  const request = lyricsRequest(track);
  const lyricsQuery = useQuery({
    queryKey: qk.lyrics(
      track.id,
      request.track_name,
      request.artist_name,
      request.album_name,
      request.duration,
    ),
    queryFn: ({ client, queryKey }) =>
      fetchLyrics(request, client.getQueryData<LyricsResult>(queryKey)),
    // Saved lyrics stay on screen while newer ones load, and offline.
    staleTime: ({ state: { data } }) => {
      if (data?.provisional) return 0;
      return data && lyricsDetail(data) === 3 ? Number.POSITIVE_INFINITY : LINE_TIMED_STALE_MS;
    },
  });

  const provisional = lyricsQuery.data?.provisional === true;
  const { refetch } = lyricsQuery;
  // Once each time they are opened: if they are still provisional after that,
  // or asking failed, nothing here changes and there is no third try.
  useEffect(() => {
    if (!provisional) return;
    const retry = setTimeout(() => void refetch({ cancelRefetch: false }), PROVISIONAL_LYRICS_RETRY_MS);
    return () => clearTimeout(retry);
  }, [provisional, refetch, track.id]);

  const content = useMemo(
    () => lyricsContent(lyricsQuery.data),
    [lyricsQuery.data],
  );
  const syncedLines = useMemo(
    () => (content.kind === "synced" ? content.lines : []),
    [content],
  );
  const displayedLines = useMemo(
    () =>
      content.kind === "synced" || content.kind === "plain" ? content.lines : [],
    [content],
  );
  const lyricsAvailable = displayedLines.length > 0;
  const lyricsSource = useMemo(
    () => displayedLines.map((line) => line.text).join("\n"),
    [displayedLines],
  );
  // Newer lyrics can replace saved ones and break their lines differently, so
  // a translation only fits the text it was made from.
  const activeTranslation =
    translation?.trackId === track.id && translation.source === lyricsSource
      ? translation
      : null;
  const translationBusy = translatingTrackId !== null;
  // What is on screen by the time a translation comes back.
  const shown = useRef({ trackId: track.id, source: lyricsSource });
  useEffect(() => {
    shown.current = { trackId: track.id, source: lyricsSource };
  }, [lyricsSource, track.id]);

  useEffect(() => {
    onAvailabilityChange?.(track.id, lyricsAvailable);
    return () => onAvailabilityChange?.(track.id, false);
  }, [lyricsAvailable, onAvailabilityChange, track.id]);

  useEffect(() => {
    onTranslationChange?.(
      track.id,
      activeTranslation
        ? {
            sourceLanguage: activeTranslation.sourceLanguage,
            targetLanguage: activeTranslation.targetLanguage,
            visible: activeTranslation.visible,
          }
        : null,
    );
  }, [activeTranslation, onTranslationChange, track.id]);

  const translate = useCallback(
    async ({
      sourceLanguage,
      targetLanguage,
    }: LyricsTranslationRequest): Promise<LyricsTranslationResult> => {
      if (translationBusy) {
        return {
          success: false,
          message: "Translation is already in progress.",
        };
      }
      if (!lyricsAvailable) {
        return {
          success: false,
          message: "Lyrics aren’t available to translate.",
        };
      }

      const cached = cachedTranslation(
        track.id,
        sourceLanguage,
        targetLanguage,
      );
      if (cached?.source === lyricsSource) {
        const restored = cached.visible ? cached : { ...cached, visible: true };
        cacheTranslation(restored);
        setTranslation(restored);
        return { success: true, detectedSourceLanguage: sourceLanguage };
      }

      const translatableLines = displayedLines
        .map((line, index) => ({ index, line }))
        .filter(({ line }) => !line.section && line.text.trim().length > 0);
      if (!translatableLines.length) {
        return {
          success: false,
          message: "Lyrics aren’t available to translate.",
        };
      }

      const requestedTrackId = track.id;
      setTranslatingTrackId(requestedTrackId);
      try {
        const { onTranslateTask } = await import("expo-translate-text");
        const result = await onTranslateTask({
          input: translatableLines.map(({ line }) => line.text),
          sourceLangCode: sourceLanguage ?? undefined,
          targetLangCode: targetLanguage,
        });
        if (
          shown.current.trackId === requestedTrackId &&
          shown.current.source !== lyricsSource
        ) {
          return {
            success: false,
            message: "The lyrics were updated. Translate them again.",
          };
        }
        const translatedTexts = result.translatedTexts;
        if (!Array.isArray(translatedTexts)) {
          throw new Error("Apple returned an unexpected translation response.");
        }

        const translatedLines: Record<number, string> = {};
        translatableLines.forEach(({ index }, translatedIndex) => {
          const translatedText = translatedTexts[translatedIndex];
          if (typeof translatedText === "string" && translatedText.trim()) {
            translatedLines[index] = translatedText.trim();
          }
        });
        if (!Object.keys(translatedLines).length) {
          throw new Error("Apple returned no translated lyrics.");
        }

        const completedTranslation: LyricsTranslation = {
          trackId: requestedTrackId,
          source: lyricsSource,
          lines: translatedLines,
          sourceLanguage,
          targetLanguage,
          visible: true,
        };
        cacheTranslation(completedTranslation);
        setTranslation(completedTranslation);
        return {
          success: true,
          detectedSourceLanguage: result.sourceLanguage,
        };
      } catch (error) {
        if (__DEV__) console.warn("Unable to translate lyrics", error);
        return {
          success: false,
          message:
            "Translation isn’t available for these lyrics or this language pair.",
        };
      } finally {
        setTranslatingTrackId(null);
      }
    },
    [displayedLines, lyricsAvailable, lyricsSource, track.id, translationBusy],
  );

  const setTranslationVisible = useCallback(
    (visible: boolean) => {
      if (!activeTranslation || activeTranslation.visible === visible) return;
      const updated = { ...activeTranslation, visible };
      cacheTranslation(updated);
      setTranslation(updated);
    },
    [activeTranslation],
  );

  useImperativeHandle(ref, () => ({ translate, setTranslationVisible }), [
    setTranslationVisible,
    translate,
  ]);

  if (lyricsQuery.isPending) {
    return (
      <View style={{ flex: 1, alignItems: "center", justifyContent: "center" }}>
        <ActivityIndicator color={theme.color.fgMuted} />
      </View>
    );
  }

  if (lyricsQuery.isLoadingError) {
    return (
      <View
        style={{
          flex: 1,
          alignItems: "center",
          justifyContent: "center",
          padding: 20,
        }}
      >
        <Text
          selectable
          style={{ color: theme.color.fgMuted, textAlign: "center" }}
        >
          {lyricsErrorMessage(lyricsQuery.error)}
        </Text>
      </View>
    );
  }

  if (content.kind === "instrumental") {
    return <LyricsMessage text="Instrumental" />;
  }

  if (content.kind === "none") {
    return <LyricsMessage text={LYRICS_NOT_FOUND_MESSAGE} />;
  }

  if (syncedLines.length) {
    return (
      <SyncedLyricLines
        key={track.id}
        track={track}
        lines={syncedLines}
        translatedLines={activeTranslation?.visible ? activeTranslation.lines : null}
      />
    );
  }

  return (
    <View style={{ flex: 1 }}>
      <ScrollView
        key={track.id}
        contentInsetAdjustmentBehavior="automatic"
        showsVerticalScrollIndicator={false}
        contentContainerStyle={{ gap: 10, paddingTop: 10, paddingHorizontal: 4, paddingBottom: 40 }}
      >
        {displayedLines.map((line, index) => (
          <Animated.View
            key={`${index}-${line.text}`}
            entering={FadeIn.duration(180)}
            exiting={FadeOut.duration(120)}
          >
            <Text
              selectable
              style={
                line.section
                  ? {
                      color: theme.color.accent,
                      fontSize: 13,
                      fontWeight: "600",
                      lineHeight: 18,
                    }
                  : {
                      color: theme.color.fgSubtle,
                      fontSize: 17,
                      lineHeight: 25,
                    }
              }
            >
              {line.text}
            </Text>
            {activeTranslation?.visible &&
            activeTranslation.lines[index] ? (
              <Animated.Text
                selectable
                entering={FadeIn.duration(160)}
                exiting={FadeOut.duration(120)}
                style={{
                  color: theme.color.fgMuted,
                  fontSize: 14,
                  lineHeight: 20,
                  paddingTop: 4,
                }}
              >
                {activeTranslation.lines[index]}
              </Animated.Text>
            ) : null}
          </Animated.View>
        ))}
      </ScrollView>
    </View>
  );
});

function LyricsMessage({ text }: { text: string }) {
  const theme = useTheme();
  return (
    <View style={{ flex: 1, alignItems: "center", justifyContent: "center" }}>
      <Text selectable style={{ color: theme.color.fgMuted }}>
        {text}
      </Text>
    </View>
  );
}

const ActiveWord = createContext<number | null>(null);
type SyncedLyricsProps = {
  lines: SyncedLine[];
  translatedLines: Record<number, string> | null;
};

/** Only changes of line reach the list. The active row alone observes word changes. */
function SyncedLyricLines({
  track,
  lines,
  translatedLines,
}: SyncedLyricsProps & { track: TrackListItem }) {
  const clock = usePlayerTime();
  const { line: activeIndex, word } = useActiveLyric(
    lines, clock, lyricsTimingDuration(track, clock.duration),
  );
  return (
    <ActiveWord.Provider value={word}>
      <SyncedLyricsList lines={lines} translatedLines={translatedLines} activeIndex={activeIndex} />
    </ActiveWord.Provider>
  );
}

const SyncedLyricsList = memo(function SyncedLyricsList({
  lines,
  translatedLines,
  activeIndex,
}: SyncedLyricsProps & { activeIndex: number }) {
  const list = useRef<FlashListRef<SyncedLine>>(null);
  const [ready, setReady] = useState(false);
  const [height, setHeight] = useState(0);
  useEffect(() => {
    if (!ready || activeIndex < 0) return;
    // Allow variable-height rows to lay out after a translation or resize.
    const frame = requestAnimationFrame(() => {
      void list.current?.scrollToIndex({ index: activeIndex, viewPosition: 0.5, animated: true });
    });
    return () => cancelAnimationFrame(frame);
  }, [activeIndex, height, ready, translatedLines]);

  const extraData = useMemo(() => ({ activeIndex, translatedLines }), [activeIndex, translatedLines]);
  const renderItem = useCallback(({ item, index }: ListRenderItemInfo<SyncedLine>) => (
    <SyncedLyricLine
      line={item}
      translatedText={translatedLines?.[index]}
      state={index === activeIndex ? "active" : index < activeIndex ? "past" : "upcoming"}
    />
  ), [activeIndex, translatedLines]);

  return (
    <View style={{ flex: 1 }} onLayout={(event) => setHeight(event.nativeEvent.layout.height)}>
      <FlashList
        ref={list}
        data={lines}
        extraData={extraData}
        keyExtractor={(item, index) => `${item.time}-${index}`}
        renderItem={renderItem}
        onLoad={() => setReady(true)}
        drawDistance={Math.max(300, height)}
        maintainVisibleContentPosition={{ disabled: true }}
        contentInsetAdjustmentBehavior="automatic"
        showsVerticalScrollIndicator={false}
        contentContainerStyle={{ paddingTop: 48, paddingHorizontal: 4, paddingBottom: 78 }}
      />
    </View>
  );
});

const SyncedLyricLine = memo(function SyncedLyricLine({
  line,
  translatedText,
  state,
}: {
  line: SyncedLine;
  translatedText?: string;
  state: "active" | "past" | "upcoming";
}) {
  const theme = useTheme();
  const active = useSharedValue(state === "active" ? 1 : 0);
  const past = useSharedValue(state === "past" ? 1 : 0);

  useEffect(() => {
    active.value = withTiming(state === "active" ? 1 : 0, LINE_TRANSITION);
    past.value = withTiming(state === "past" ? 1 : 0, LINE_TRANSITION);
  }, [active, past, state]);

  const animatedStyle = useAnimatedStyle(() => {
    // Frontend: upcoming opacity 0.42 / scale 0.985 / blur 0.2px
    //           past     opacity 0.28 / scale 0.97  / blur 0.35px
    const inactiveOpacity = past.value * 0.28 + (1 - past.value) * 0.42;
    const inactiveScale = past.value * 0.97 + (1 - past.value) * 0.985;
    const inactiveBlur = past.value * 0.35 + (1 - past.value) * 0.2;
    const blurAmount = (1 - active.value) * inactiveBlur;

    return {
      opacity: active.value + (1 - active.value) * inactiveOpacity,
      transform: [{ scale: active.value + (1 - active.value) * inactiveScale }],
      // RN New Architecture filter blur — mirrors CSS `filter: blur(...)`.
      filter: [{ blur: blurAmount }],
    };
  });
  const inactiveTextColor = withAlpha(theme.color.fgMuted, 0.75);
  const textStyle = useAnimatedStyle(() => ({
    color: line.section
      ? theme.color.accent
      : interpolateColor(
          active.value,
          [0, 1],
          [inactiveTextColor, theme.color.fg],
        ),
  }));

  const isActiveBody = state === "active" && !line.section;
  const words = useMemo(
    () => (isActiveBody ? line.text.trim().split(/\s+/).filter(Boolean) : null),
    [isActiveBody, line.text],
  );
  const baseLineText: TextStyle = {
    fontSize: line.section ? 13 : state === "active" ? 19 : 18,
    fontWeight: line.section ? "600" : state === "active" ? "500" : "400",
    lineHeight: line.section ? 18 : 27,
    // Body lines keep the frontend's -0.01em; section labels stay untracked.
    letterSpacing: line.section ? 0 : -0.19,
  };

  return (
    <Animated.View
      style={[{ transformOrigin: "left center", paddingBottom: 18 }, animatedStyle]}
    >
      {words ? (
        <ActiveLyricWords words={words} />
      ) : (
        <Animated.Text selectable style={[baseLineText, textStyle]}>
          {line.text}
        </Animated.Text>
      )}
      {translatedText ? (
        <Animated.Text
          selectable
          entering={FadeIn.duration(160)}
          exiting={FadeOut.duration(120)}
          style={{
            color: theme.color.fgMuted,
            fontSize: 14,
            fontWeight: "400",
            lineHeight: 20,
            paddingTop: 4,
          }}
        >
          {translatedText}
        </Animated.Text>
      ) : null}
    </Animated.View>
  );
});

function ActiveLyricWords({ words }: { words: string[] }) {
  const activeWordIndex = useContext(ActiveWord);
  return (
    <View style={{ flexDirection: "row", flexWrap: "wrap" }}>
      {words.map((word, index) => (
        <AnimatedLyricWord
          key={`${index}-${word}`}
          state={
            activeWordIndex === null || index > activeWordIndex
              ? "upcoming"
              : index === activeWordIndex
                ? "active"
                : "past"
          }
          trailingSpace={index < words.length - 1}
        >
          {word}
        </AnimatedLyricWord>
      ))}
    </View>
  );
}

const AnimatedLyricWord = memo(function AnimatedLyricWord({
  children,
  state,
  trailingSpace,
}: {
  children: string;
  state: "past" | "active" | "upcoming";
  trailingSpace: boolean;
}) {
  const theme = useTheme();
  const progress = useSharedValue(
    state === "active" ? 1 : state === "past" ? 2 : 0,
  );

  useEffect(() => {
    progress.value = withTiming(
      state === "active" ? 1 : state === "past" ? 2 : 0,
      WORD_TRANSITION,
    );
  }, [progress, state]);

  const fg = theme.color.fg;
  const upcomingColor = withAlpha(fg, 0.38);
  const pastColor = withAlpha(fg, 0.68);
  const glowColor = withAlpha(fg, WORD_GLOW_ALPHA);
  const bloomColor = withAlpha(fg, 0.32);

  const animatedStyle = useAnimatedStyle(() => {
    const distanceFromActive = Math.abs(progress.value - 1);
    const activeAmount = Math.max(0, 1 - distanceFromActive);
    const completedAmount = Math.max(0, progress.value - 1);
    // Frontend stacks color-mix alpha with opacity (0.72 / 1 / 0.88).
    const opacity = 0.72 + activeAmount * 0.28 + completedAmount * 0.16;

    return {
      color: interpolateColor(
        progress.value,
        [0, 1, 2],
        [upcomingColor, fg, pastColor],
      ),
      opacity,
      transform: [{ scale: 1 + activeAmount * 0.04 }],
      textShadowColor: glowColor,
      textShadowOffset: { width: 0, height: 0 },
      textShadowRadius: activeAmount * WORD_GLOW_RADIUS,
    };
  });

  // Extra bloom layer — RN textShadow alone is weaker than CSS `0 0 20px`.
  const bloomStyle = useAnimatedStyle(() => {
    const distanceFromActive = Math.abs(progress.value - 1);
    const activeAmount = Math.max(0, 1 - distanceFromActive);
    return {
      opacity: activeAmount * 0.55,
      transform: [{ scale: 1 + activeAmount * 0.06 }],
      color: fg,
      textShadowColor: bloomColor,
      textShadowOffset: { width: 0, height: 0 },
      textShadowRadius: WORD_GLOW_RADIUS + activeAmount * 8,
    };
  });

  const label = trailingSpace ? `${children} ` : children;
  const baseText: TextStyle = {
    fontSize: 19,
    lineHeight: 27,
    fontWeight: state === "active" ? "600" : "500",
    letterSpacing: -0.19,
  };

  return (
    <View>
      <Animated.Text
        pointerEvents="none"
        importantForAccessibility="no"
        style={[baseText, { position: "absolute" }, bloomStyle]}
      >
        {label}
      </Animated.Text>
      <Animated.Text selectable style={[baseText, animatedStyle]}>
        {label}
      </Animated.Text>
    </View>
  );
});
