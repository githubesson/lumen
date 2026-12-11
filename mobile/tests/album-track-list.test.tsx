import { renderToStaticMarkup } from "react-dom/server";
import type { ComponentPropsWithRef } from "react";
import type { View } from "react-native";
import { expect, it, vi } from "vitest";
import { RecyclerViewManager } from "@shopify/flash-list/dist/recyclerview/RecyclerViewManager";
import { ALBUM_TRACK_LIST_PROPS } from "../components/album-track-list";

type NativeView = ComponentPropsWithRef<typeof View>;
const views = vi.hoisted(() => vi.fn<(props: NativeView) => void>());

vi.mock("react-native", () => ({
  PixelRatio: { getPixelSizeForLayoutSize: (n: number) => Math.round(n * 3) },
  ScrollView: "section",
  View: (props: NativeView) => {
    const { style, children } = props;
    views({ ...props, style: Array.isArray(style) ? Object.assign({}, ...style) : style });
    return <div>{children}</div>;
  },
}));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ row: { height: 56 } }) }));

const { CellRendererComponent: Cell, renderScrollComponent: Scroller } = ALBUM_TRACK_LIST_PROPS;

it("keeps the header and rows anchored and resets a recycled cell's stale position", () => {
  const ref = vi.fn();
  const onLayout = vi.fn();
  const stale = { position: "absolute", top: 336, width: 440 } as const;
  renderToStaticMarkup(
    <Scroller>
      <header />
      <Cell index={6} style={stale}>7</Cell>
      <Cell index={8} style={stale} ref={ref} onLayout={onLayout}>9</Cell>
    </Scroller>,
  );
  const [anchor, seventh, ninth] = views.mock.calls.map(([props]) => props);
  expect(anchor.collapsableChildren).toBe(false);
  expect(seventh.style).toEqual({ ...stale, height: 56 });
  expect(ninth).toMatchObject({
    collapsable: false,
    style: { ...stale, top: 448, height: 56 },
    onLayout,
    ref,
  });
});

it("keeps every visible track mounted during fast scrolls in both directions", () => {
  // Use the installed recycler. A mock that maps data directly to rows misses
  // the projected scroll window bug fixed in Shopify/flash-list#2510.
  const data = Array.from({ length: 60 }, (_, i) => ({
    // The same recording appears in two places on this release.
    id: i === 8 ? "track-6" : `track-${i}`,
    title: `Track ${i + 1}`,
    duration_ms: 1000,
  }));
  const props = { ...ALBUM_TRACK_LIST_PROPS, data, renderItem: () => null };
  const manager = new RecyclerViewManager(props);
  manager.updateProps(props);
  const header = 520;
  const windowSize = { width: 440, height: 956 };
  manager.updateLayoutParams(windowSize, header);
  manager.modifyChildrenLayout([], data.length);
  const dimensions = { width: windowSize.width, height: 56 };
  manager.modifyChildrenLayout(data.map((_, index) => ({ index, dimensions })), data.length);
  manager.isFirstPaintOnUiComplete = true;
  const end = data.length * dimensions.height - windowSize.height;
  expect(manager.getMaxScrollOffset()).toBe(header + end);
  for (const direction of [1, -1]) {
    for (let distance = 0; distance <= end; distance += 2 * dimensions.height) {
      const offset = direction > 0 ? distance : end - distance;
      manager.updateScrollOffset(header + offset, { x: 0, y: direction * 24 });
      const rendered = new Set([...manager.getRenderStack().values()].map((cell) => cell.index));
      const first = Math.floor(offset / dimensions.height);
      const last = Math.ceil((offset + windowSize.height) / dimensions.height);
      for (let i = first; i < last; i++) {
        expect(rendered.has(i), `missing track ${i + 1} at offset ${offset}`).toBe(true);
      }
    }
  }
});
