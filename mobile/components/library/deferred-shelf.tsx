import { useCallback, useEffect, useState, type ReactNode } from "react";
import { View, type LayoutChangeEvent, type NativeScrollEvent, type NativeSyntheticEvent } from "react-native";

/** Called only for shelves which haven't approached the viewport yet. */
function createViewport() {
  let bottom = 0;
  const pending = new Map<() => void, number>();
  function reveal() {
    if (!bottom) return;
    for (const [show, y] of pending) {
      if (y <= bottom + 120) {
        pending.delete(show);
        show();
      }
    }
  }
  return {
    onLayout(event: LayoutChangeEvent) {
      bottom = event.nativeEvent.layout.height;
      reveal();
    },
    onScroll({ contentOffset, layoutMeasurement }: NativeScrollEvent) {
      bottom = contentOffset.y + layoutMeasurement.height;
      if (pending.size) reveal();
    },
    watch(show: () => void, y: number) {
      pending.set(show, y);
      reveal();
    },
    forget(show: () => void) {
      pending.delete(show);
    },
  };
}

export function useShelfViewport(onScroll: (event: NativeSyntheticEvent<NativeScrollEvent>) => void) {
  const [viewport] = useState(createViewport);
  const handleScroll = useCallback((event: NativeSyntheticEvent<NativeScrollEvent>) => {
    onScroll(event);
    viewport.onScroll(event.nativeEvent);
  }, [onScroll, viewport]);
  return { viewport, onScroll: handleScroll };
}

/** A direct child of the vertical ScrollView, so layout.y is a content offset. */
export function DeferredShelf({
  viewport,
  children,
}: {
  viewport: ReturnType<typeof createViewport>;
  children: (visible: boolean) => ReactNode;
}) {
  const [visible, setVisible] = useState(false);
  const show = useCallback(() => setVisible(true), []);
  useEffect(() => () => viewport.forget(show), [viewport, show]);
  return (
    <View onLayout={visible ? undefined : (e) => viewport.watch(show, e.nativeEvent.layout.y)}>
      {children(visible)}
    </View>
  );
}
