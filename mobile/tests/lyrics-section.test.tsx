import type { ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, expect, it, vi } from "vitest";
import { QueryClient, type QueryFunction } from "@tanstack/react-query";
import { ApiError, api, type LyricsResult, type TrackListItem } from "@music-library/core";
import { LyricsSection } from "../components/now-playing/lyrics-section";

type Options = {
  queryKey: readonly unknown[];
  queryFn: QueryFunction<LyricsResult>;
  staleTime: (query: { state: { data?: LyricsResult } }) => number;
};
const mock = vi.hoisted(() => ({
  options: undefined as unknown,
  query: {} as Record<string, unknown>,
}));

vi.mock("@tanstack/react-query", async (original) => ({
  ...(await original<typeof import("@tanstack/react-query")>()),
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
vi.mock("../context/player", () => ({ usePlayerTime: () => ({ currentTime: 0, duration: 200, position: () => 0 }) }));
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

it("offers a reconnect message only when offline lyrics have no saved copy", () => {
  expect(render()).toContain("loading");
  mock.query.fetchStatus = "paused";
  expect(render()).toContain("Reconnect");
  expect(render()).not.toContain("loading");
  mock.query = { fetchStatus: "paused", data: lyrics({ plainLyrics: "Saved line" }) };
  expect(render()).toContain("Saved line");
});

it("asks again for lyrics saved without word timings, and keeps the rest", () => {
  render();
  const { staleTime } = mock.options as Options;
  expect(staleTime({ state: { data: lyrics({ syncedLyrics: "[00:01]Hi" }) } })).toBe(86_400_000);
  expect(
    staleTime({ state: { data: lyrics({ wordLyrics: [{ time: 1, text: "Hi", words: [1] }] }) } }),
  ).toBe(Number.POSITIVE_INFINITY);
});

it("shows provisional lyrics until the slow provider has answered, and keeps only its answer", async () => {
  render();
  const { queryKey, queryFn, staleTime } = mock.options as Options;
  const provisional = lyrics({ plainLyrics: "Hi", provisional: true });
  const timed = lyrics({ syncedLyrics: "[00:01]Hi" });
  expect(staleTime({ state: { data: provisional } })).toBe(0);
  for (const saved of [undefined, provisional]) {
    const client = new QueryClient();
    if (saved) client.setQueryData(queryKey, saved);
    let answer!: (result: LyricsResult) => void;
    vi.spyOn(api, "getLyrics")
      .mockResolvedValueOnce(provisional)
      .mockReturnValueOnce(new Promise((resolve) => (answer = resolve)));
    const refresh = client.fetchQuery({ queryKey, queryFn });
    await vi.waitFor(() => expect(answer).toBeDefined());
    await Promise.resolve();
    expect(client.getQueryData(queryKey)).toEqual(provisional);
    answer(timed);
    await refresh;
    expect(client.getQueryState(queryKey)).toMatchObject({ status: "success", fetchStatus: "idle", data: timed });
  }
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

it("never trades saved lyrics for lesser ones or none", async () => {
  render();
  const { queryKey, queryFn } = mock.options as Options;
  const getLyrics = vi.spyOn(api, "getLyrics");
  const refresh = async (saved: LyricsResult, answer: LyricsResult | Error) => {
    if (answer instanceof Error) getLyrics.mockRejectedValueOnce(answer);
    else getLyrics.mockResolvedValueOnce(answer);
    const client = new QueryClient();
    client.setQueryData(queryKey, saved);
    await client.fetchQuery({ queryKey, queryFn, retry: false }).catch(() => undefined);
    return client.getQueryState<LyricsResult>(queryKey)!;
  };
  const plain = lyrics({ plainLyrics: "Hi" });
  const synced = lyrics({ syncedLyrics: "[00:01]Hi" });
  const timed = lyrics({ wordLyrics: [{ time: 1, text: "Hi", words: [1] }] });

  expect((await refresh(synced, timed)).data).toEqual(timed);
  expect((await refresh(plain, synced)).data).toEqual(synced);
  expect((await refresh(synced, plain)).data).toEqual(synced);
  expect((await refresh(plain, lyrics({ instrumental: true }))).data).toEqual(plain);
  // The server answers 404 when its providers are down, too. A query left in
  // that state would be dropped from the saved cache.
  expect(await refresh(synced, new ApiError(404, "lyrics_not_found"))).toMatchObject({
    status: "success",
    data: synced,
  });
  expect(await refresh(synced, new ApiError(502, "bad gateway"))).toMatchObject({
    status: "error",
    data: synced,
  });
});
