import React, { type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { InfiniteQueryObserver, QueryClient, type InfiniteQueryObserverResult } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setOfflineCheck, TIDAL_SEARCH_DEBOUNCE_MS } from "@music-library/core";
import { SearchResults } from "../components/library/search-results";

type Options = ConstructorParameters<typeof InfiniteQueryObserver>[1];
const mock = vi.hoisted(() => ({ options: undefined as unknown, result: undefined as unknown }));
vi.mock("@tanstack/react-query", async (original) => ({
  ...(await original<typeof import("@tanstack/react-query")>()),
  useInfiniteQuery: (options: unknown) => {
    mock.options = options;
    return mock.result ?? { isLoading: true };
  },
}));
vi.mock("react-native", () => ({
  View: ({ children }: { children: ReactNode }) => <div>{children}</div>,
  Text: ({ children }: { children: ReactNode }) => <span>{children}</span>,
  Pressable: ({ children }: { children: ReactNode }) => <button>{children}</button>,
  ActivityIndicator: () => <progress />,
}));
vi.mock("expo-router/react-navigation", () => ({ useHeaderHeight: () => 0 }));
vi.mock("expo-router", () => ({ useRouter: () => ({ push: vi.fn() }) }));
vi.mock("@music-library/core", async (original) => ({
  ...(await original<typeof import("@music-library/core")>()),
  useAuth: () => ({ me: { id: "user" } }),
}));
vi.mock("@shopify/flash-list", () => ({
  FlashList: ({ data, renderItem, ListHeaderComponent, ListEmptyComponent, ListFooterComponent }: {
    data: unknown[];
    renderItem: (args: { item: unknown }) => ReactNode;
    ListHeaderComponent: ReactNode;
    ListEmptyComponent: ReactNode;
    ListFooterComponent: ReactNode;
  }) => (
    <main>
      {ListHeaderComponent}
      {data.length ? data.map((item, index) => <p key={index}>{renderItem({ item })}</p>) : ListEmptyComponent}
      {ListFooterComponent}
    </main>
  ),
}));
vi.mock("../components/glass-segmented-control", () => ({ GlassSegmentedControl: () => null }));
vi.mock("../components/empty-state", () => ({
  EmptyState: ({ message, loading }: { message?: string; loading?: boolean }) => <i>{loading ? "Loading" : message}</i>,
}));
vi.mock("../components/track-row", () => ({ TrackRow: ({ track }: { track: { title: string } }) => track.title }));
vi.mock("../components/album-row", () => ({ AlbumRow: ({ album }: { album: { title: string } }) => album.title }));
vi.mock("../components/artist-row", () => ({ ArtistRow: ({ artist }: { artist: { name: string } }) => artist.name }));
vi.mock("../components/dock/dock-context", () => ({ useBottomDockInset: () => 0, useDockScrollHandler: () => ({}) }));
vi.mock("../lib/use-play-queue", () => ({ usePlayQueue: () => vi.fn() }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ space: { lg: 24, md: 16 }, color: {} }) }));

const server = { sources: [] as (string | null)[], library: {} as object, tidal: (_body: object) => {} };
const answer = <T extends object>(body: T) => ({ tracks: [], albums: [], artists: [], next_offsets: {}, tidal: true, ...body });
const LIBRARY = answer({ tracks: [{ id: "t1", title: "Own song" }], albums: [{ id: "a1", title: "Own album" }], next_offsets: { local: 1 } });
const REMOTE = { tracks: [{ id: "tidal:1", title: "Remote song" }], albums: [{ id: "tidal:2", title: "Remote album" }] };
const BOTH = { tracks: [...LIBRARY.tracks, ...REMOTE.tracks], albums: [...LIBRARY.albums, ...REMOTE.albums] };

let client: QueryClient;
beforeEach(() => {
  vi.useFakeTimers();
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  mock.result = undefined;
  Object.assign(server, { sources: [], library: LIBRARY });
  vi.stubGlobal("fetch", vi.fn((input: string, init: RequestInit) => {
    const source = new URL(input, "https://example.test").searchParams.get("sources");
    server.sources.push(source);
    if (source === null) return Promise.resolve(Response.json(answer(BOTH)));
    if (source === "local") return Promise.resolve(Response.json(server.library));
    return new Promise<Response>((resolve, reject) => {
      server.tidal = (body) => resolve(Response.json(answer(body)));
      init.signal?.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")));
    });
  }));
});
afterEach(() => {
  client.clear();
  setOfflineCheck(null);
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

/** The screen over a real query: `html` renders it with what the query holds now. */
function open(search = "own") {
  const html = () => renderToStaticMarkup(<SearchResults search={search} />);
  html();
  const observer = new InfiniteQueryObserver(client, mock.options as Options);
  const leave = observer.subscribe(() => {});
  return {
    leave,
    result: () => observer.getCurrentResult() as InfiniteQueryObserverResult,
    html: () => {
      mock.result = observer.getCurrentResult();
      return html();
    },
  };
}
const rows = (html: string) => [...html.matchAll(/<p>(.*?)<\/p>/g)].map((match) => match[1]);

it("shows library results while TIDAL is out, then both in the usual order", async () => {
  const screen = open();
  await vi.advanceTimersByTimeAsync(TIDAL_SEARCH_DEBOUNCE_MS);
  expect(server.sources).toEqual(["local", "tidal"]);
  expect(rows(screen.html())).toEqual(["Own album", "Own song"]);
  expect(screen.html()).toContain("<progress>");
  // Paging on would skip TIDAL's first page.
  expect(screen.result().hasNextPage).toBe(false);
  server.tidal(REMOTE);
  await vi.advanceTimersByTimeAsync(0);
  expect(rows(screen.html())).toEqual(["Own album", "Remote album", "Own song", "Remote song"]);
  expect(screen.html()).not.toContain("<progress>");
  expect(screen.result().hasNextPage).toBe(true);
});

it("doesn't call a search empty before TIDAL has answered", async () => {
  server.library = answer({});
  const screen = open();
  await vi.advanceTimersByTimeAsync(5000);
  expect(screen.html()).toContain("Loading");
  expect(screen.html()).not.toContain("No matching results.");
  server.tidal({});
  await vi.advanceTimersByTimeAsync(0);
  expect(screen.html()).toContain("No matching results.");
});

it("keeps library results under TIDAL's warning", async () => {
  const screen = open();
  await vi.advanceTimersByTimeAsync(TIDAL_SEARCH_DEBOUNCE_MS);
  server.tidal({ warnings: ["TIDAL track search is unavailable."] });
  await vi.advanceTimersByTimeAsync(0);
  expect(rows(screen.html())).toEqual(["Own album", "Own song"]);
  expect(screen.html()).toContain("TIDAL track search is unavailable.");
});

it("finishes a search that was left before TIDAL answered", async () => {
  const screen = open();
  await vi.advanceTimersByTimeAsync(TIDAL_SEARCH_DEBOUNCE_MS);
  screen.leave();
  await vi.advanceTimersByTimeAsync(1000);
  const again = open();
  expect(rows(again.html())).toEqual(["Own album", "Own song"]);
  expect(again.html()).toContain("<progress>");
  await vi.advanceTimersByTimeAsync(0);
  expect(server.sources).toEqual(["local", "tidal", null]);
  expect(rows(again.html())).toEqual(["Own album", "Remote album", "Own song", "Remote song"]);
  // Now whole, it's remembered.
  again.leave();
  open();
  await vi.advanceTimersByTimeAsync(5000);
  expect(server.sources).toHaveLength(3);
});

it("sends nothing while offline mode is on", async () => {
  setOfflineCheck(() => true);
  open();
  await vi.advanceTimersByTimeAsync(5000);
  expect(server.sources).toEqual([]);
});
