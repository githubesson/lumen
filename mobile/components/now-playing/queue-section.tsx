import {
  memo,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from "react";
import {
  PixelRatio,
  StyleSheet,
  Text,
  View,
  VirtualizedList,
  type ListRenderItemInfo,
  type ViewToken,
  type StyleProp,
  type ViewStyle,
} from "react-native";
import {
  Easing,
  cancelAnimation,
  ReduceMotion,
  useReducedMotion,
  useSharedValue,
  withTiming,
} from "react-native-reanimated";
import { scheduleOnRN } from "react-native-worklets";
import {
  repeatModeLabel,
  type TrackListItem,
} from "@music-library/core";
import { useTheme } from "../../theme/theme";
import { createQueueArtPrefetcher } from "../../lib/queue-artwork";
import { useCanPrefetch } from "../../lib/offline-mode";
import { ModePill } from "./mode-pill";
import { QUEUE_ROW_HEIGHT, QueueRow } from "./queue-row";
import { repeatModeIcon } from "./repeat-mode";

const QUEUE_EAGER_ROWS = 6;
const QUEUE_ADVANCE_ANIMATION_MS = 260;
const VIEWABILITY = { minimumViewTime: 150, itemVisiblePercentThreshold: 1 };

type DisplayedQueue = {
  queue: TrackListItem[];
  startIndex: number;
  /** Absolute position of `queue[0]` in the whole queue. */
  positionOffset: number;
};

const itemAt = (data: DisplayedQueue, index: number) => data.queue[data.startIndex + index];
const itemCount = (data: DisplayedQueue) => Math.max(0, data.queue.length - data.startIndex);
const itemLayout = (_: unknown, index: number) => ({
  length: QUEUE_ROW_HEIGHT,
  offset: QUEUE_ROW_HEIGHT * index,
  index,
});

/**
 * Keep the animated shell mounted. The first open mounts a window onto the
 * original queue and subsequent advances just move that window's starting index.
 */
export const QueueSection = memo(function QueueSection({
  queueOpen,
  queue,
  startIndex,
  positionOffset = 0,
  upcomingCount,
  shuffle,
  repeat,
  onJumpToPosition,
  onToggleShuffle,
  onCycleRepeat,
  style,
}: {
  queueOpen: boolean;
  /** The queue as displayed: a remote device sends a window of a longer one. */
  queue: TrackListItem[];
  startIndex: number;
  /** Absolute position of `queue[0]` in the whole queue (a remote window's offset). */
  positionOffset?: number;
  /** Songs after the current one in the whole queue; defaults to the rest of `queue`. */
  upcomingCount?: number;
  shuffle: boolean;
  repeat: "off" | "all" | "one";
  onJumpToPosition: (position: number) => void;
  onToggleShuffle: () => void;
  onCycleRepeat: () => void;
  style?: StyleProp<ViewStyle>;
}) {
  const theme = useTheme();
  const upcomingLength = Math.max(0, queue.length - startIndex);
  const upcomingTotal = upcomingCount ?? upcomingLength;
  const reducedMotion = useReducedMotion();
  const [displayedQueue, setDisplayedQueue] = useState<DisplayedQueue>(() => ({
    queue,
    startIndex,
    positionOffset,
  }));
  const displayedQueueRef = useRef(displayedQueue);
  const pendingQueueRef = useRef<DisplayedQueue | null>(null);
  const advanceGenerationRef = useRef(0);
  const [opened, setOpened] = useState(queueOpen);
  if (queueOpen && !opened) setOpened(true);
  const canPrefetch = useCanPrefetch();
  const [afterViewport, setAfterViewport] = useState<number | null>(null);
  const onViewableItemsChanged = useCallback(({ viewableItems }: { viewableItems: ViewToken[] }) => {
    const last = viewableItems.at(-1)?.index;
    setAfterViewport(last == null ? null : last + 1);
  }, []);
  const prefetch = useMemo(() => createQueueArtPrefetcher(queue), [queue]);
  const queueAdvanceOffset = useSharedValue(0);

  // Reset the translation after React commits the new rows, so the outgoing
  // row cannot flash back into view between animation completion and commit.
  useLayoutEffect(() => {
    queueAdvanceOffset.set(0);
  }, [displayedQueue, queueAdvanceOffset]);

  useEffect(
    () => () => {
      pendingQueueRef.current = null;
      cancelAnimation(queueAdvanceOffset);
    },
    [queueAdvanceOffset],
  );

  const setDisplayedQueueState = useCallback((next: DisplayedQueue) => {
    displayedQueueRef.current = next;
    setDisplayedQueue(next);
  }, []);

  const finishQueueAdvance = useCallback(
    (generation: number) => {
      const pending = pendingQueueRef.current;
      if (!pending || generation !== advanceGenerationRef.current) return;
      pendingQueueRef.current = null;
      setDisplayedQueueState(pending);
    },
    [setDisplayedQueueState],
  );

  useEffect(() => {
    const nextQueue: DisplayedQueue = { queue, startIndex, positionOffset };
    const currentQueue = displayedQueueRef.current;

    if (
      currentQueue.queue === queue &&
      currentQueue.startIndex === startIndex &&
      currentQueue.positionOffset === positionOffset
    ) {
      // A quick skip back may return to the still-displayed queue while an
      // advance is pending. Cancel it instead of committing the stale result.
      pendingQueueRef.current = null;
      cancelAnimation(queueAdvanceOffset);
      queueAdvanceOffset.set(0);
      return;
    }

    const pendingQueue = pendingQueueRef.current;
    if (
      queueOpen &&
      !reducedMotion &&
      pendingQueue?.queue === queue &&
      pendingQueue.startIndex === startIndex
    ) {
      return;
    }

    const canAnimateAdvance =
      queueOpen &&
      !reducedMotion &&
      currentQueue.queue === queue &&
      currentQueue.positionOffset === positionOffset &&
      currentQueue.startIndex + 1 === startIndex &&
      currentQueue.startIndex + 1 < currentQueue.queue.length &&
      currentQueue.queue[currentQueue.startIndex + 1]?.id ===
        queue[startIndex]?.id;

    if (!canAnimateAdvance) {
      pendingQueueRef.current = null;
      cancelAnimation(queueAdvanceOffset);
      queueAdvanceOffset.set(0);
      setDisplayedQueueState(nextQueue);
      return;
    }

    const generation = ++advanceGenerationRef.current;
    pendingQueueRef.current = nextQueue;
    cancelAnimation(queueAdvanceOffset);
    queueAdvanceOffset.set(0);
    queueAdvanceOffset.set(
      withTiming(
        -QUEUE_ROW_HEIGHT,
        {
          duration: QUEUE_ADVANCE_ANIMATION_MS,
          easing: Easing.bezier(0.23, 1, 0.32, 1),
          reduceMotion: ReduceMotion.System,
        },
        (finished) => {
          if (finished) {
            scheduleOnRN(finishQueueAdvance, generation);
          }
        },
      ),
    );
  }, [
    finishQueueAdvance,
    reducedMotion,
    queueAdvanceOffset,
    queueOpen,
    setDisplayedQueueState,
    startIndex,
    positionOffset,
    queue,
  ]);

  useEffect(() => {
    if (!canPrefetch || !queueOpen || afterViewport === null) return;
    const requestSize = Math.max(1, Math.round(44 * PixelRatio.get()));
    const controller = new AbortController();
    void prefetch(startIndex + afterViewport, requestSize, controller.signal);
    return () => controller.abort();
  }, [afterViewport, canPrefetch, prefetch, queueOpen, startIndex]);

  const renderQueueItem = useCallback(
    ({ item, index }: ListRenderItemInfo<TrackListItem>) => (
      <QueueRow
        track={item}
        position={displayedQueue.startIndex + index}
        queuePosition={
          displayedQueue.positionOffset + displayedQueue.startIndex + index + 1
        }
        advanceOffset={queueAdvanceOffset}
        onJumpToPosition={onJumpToPosition}
      />
    ),
    [
      displayedQueue.positionOffset,
      displayedQueue.startIndex,
      onJumpToPosition,
      queueAdvanceOffset,
    ],
  );

  const keyExtractor = useCallback(
    (item: TrackListItem, index: number) =>
      `${item.id}:${displayedQueue.startIndex + index}`,
    [displayedQueue.startIndex],
  );

  return (
    <View style={[styles.inner, style]}>
      <View style={styles.header}>
        <View style={styles.heading}>
          <Text
            accessibilityRole="header"
            style={[styles.title, { color: theme.color.fg }]}
          >
            Up next
          </Text>
          <Text style={{ color: theme.color.fgMuted, fontSize: 13 }}>
            {upcomingTotal} {upcomingTotal === 1 ? "song" : "songs"}
          </Text>
        </View>
        <View style={styles.pillsRow}>
          <ModePill
            style={styles.modePill}
            icon="shuffle"
            selected={shuffle}
            accessibilityLabel={
              shuffle ? "Turn shuffle off" : "Turn shuffle on"
            }
            onPress={onToggleShuffle}
          />
          <ModePill
            style={styles.modePill}
            icon={repeatModeIcon(repeat)}
            selected={repeat !== "off"}
            accessibilityLabel={repeatModeLabel(repeat)}
            onPress={onCycleRepeat}
          />
        </View>
      </View>

      {opened && (
        <VirtualizedList<TrackListItem>
          data={displayedQueue}
          getItem={itemAt}
          getItemCount={itemCount}
          getItemLayout={itemLayout}
          renderItem={renderQueueItem}
          keyExtractor={keyExtractor}
          initialNumToRender={QUEUE_EAGER_ROWS}
          maxToRenderPerBatch={QUEUE_EAGER_ROWS}
          windowSize={3}
          viewabilityConfig={VIEWABILITY}
          onViewableItemsChanged={onViewableItemsChanged}
          scrollEnabled={queueOpen}
          showsVerticalScrollIndicator={false}
          style={styles.list}
          contentContainerStyle={styles.listContent}
          ListEmptyComponent={
            <View style={styles.emptyState}>
              <Text style={{ color: theme.color.fgMuted }}>
                Nothing else queued
              </Text>
            </View>
          }
        />
      )}
    </View>
  );
});

const styles = StyleSheet.create({
  inner: {
    flex: 1,
    minHeight: 0,
    gap: 10,
  },
  header: {
    flexDirection: "row",
    alignItems: "center",
    justifyContent: "space-between",
    gap: 16,
    paddingBottom: 4,
  },
  heading: {
    flex: 1,
    gap: 2,
  },
  title: {
    fontSize: 20,
    fontWeight: "600",
    letterSpacing: -0.3,
  },
  modePill: {
    flex: 0,
    width: 44,
    height: 44,
    borderRadius: 22,
  },
  pillsRow: {
    flexDirection: "row",
    gap: 8,
  },
  list: {
    flex: 1,
    minHeight: 0,
    overflow: "hidden",
  },
  listContent: {
    paddingBottom: 12,
  },
  emptyState: {
    paddingVertical: 48,
    alignItems: "center",
  },
});
