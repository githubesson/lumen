import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, expect, it, vi } from "vitest";
import { ApiError, type LyricsResult, type TrackListItem } from "@music-library/core";
import { LyricsSection } from "../components/now-playing/lyrics-section";

type Options = { staleTime: (query: { state: { data?: LyricsResult } }) => number };
const mock = vi.hoisted(() => ({
  options: undefined as unknown,
  query: {} as Record<string, unknown>,
}));

vi.mock("@tanstack/react-query", () => ({
  useQuery: (options: unknown) => {
    mock.options = options;
    return mock.query;
  },
}));
vi.mock("react-native", () => ({
  ActivityIndicator: () => <p>loading</p>,
  ScrollView: ({ children }: { children: ReactNode }) => <div>{children}</div>,
  Text: ({ children }: { children: ReactNode }) => <span>{children}</span>,
  View: ({ children }: { children: ReactNode }) => <div>{children}</div>,
}));
vi.mock("react-native-reanimated", () => {
  const Box = ({ children }: { children: ReactNode }) => <div>{children}</div>;
  const entrance = { duration: () => undefined };
  return {
    default: { View: Box, Text: Box },
    Easing: { bezier: () => undefined },
    FadeIn: entrance,
    FadeOut: entrance,
    interpolateColor: () => "",
    useAnimatedStyle: () => ({}),
    useSharedValue: (value: unknown) => ({ value }),
    withTiming: (value: unknown) => value,
  };
});
vi.mock("@shopify/flash-list", () => ({
  FlashList: ({ data, renderItem }: {
    data: unknown[];
    renderItem: (row: { item: unknown; index: number }) => ReactNode;
  }) => <ol>{data.map((item, index) => <li key={index}>{renderItem({ item, index })}</li>)}</ol>,
}));
vi.mock("../context/player", () => ({ usePlayerTime: () => ({ currentTime: 0, duration: 200 }) }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ color: {} }), withAlpha: () => "" }));

const track = { id: "t1", title: "Song", artist: "Artist", duration_ms: 200_000 } as TrackListItem;
const lyrics = (fields: Partial<LyricsResult>): LyricsResult => ({
  id: 1,
  trackName: "Song",
  artistName: "Artist",
  ...fields,
});
const render = () => renderToStaticMarkup(<LyricsSection track={track} />);

beforeEach(() => {
  mock.options = undefined;
  mock.query = { data: undefined, isPending: true, isError: false, isLoadingError: false };
});

it("asks again for lyrics saved without word timings, and keeps the rest", () => {
  render();
  const { staleTime } = mock.options as Options;
  expect(staleTime({ state: { data: lyrics({ syncedLyrics: "[00:01]Hi" }) } })).toBe(86_400_000);
  expect(
    staleTime({ state: { data: lyrics({ wordLyrics: [{ time: 1, text: "Hi", words: [1] }] }) } }),
  ).toBe(Number.POSITIVE_INFINITY);
});

it("keeps showing saved lyrics when asking again fails", () => {
  const error = new ApiError(502, "bad gateway");
  mock.query = {
    data: lyrics({ syncedLyrics: "[00:01]Saved line" }),
    error,
    isPending: false,
    isError: true,
    isLoadingError: false,
  };
  expect(render()).toContain("Saved line");
  mock.query = { data: undefined, error, isPending: false, isError: true, isLoadingError: true };
  expect(render()).toContain("load lyrics");
});
