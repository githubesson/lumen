import React, { type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, expect, it, vi } from "vitest";
import TidalArtistScreen from "../app/(tabs)/(library,browse)/tidal-artists/[id]";
import { SearchResults } from "../components/library/search-results";

const mock = vi.hoisted(() => ({
  query: {
    data: undefined as
      | undefined
      | {
          artist?: { name: string; cover_url?: string };
          albums: {
            id: string;
            title: string;
            release_year?: number;
            track_count?: number;
            duration_ms?: number;
            source_id?: string;
            explicit?: boolean;
          }[];
          tracks: { id: string; title: string }[];
          warnings?: string[];
        },
    isError: false,
    isLoading: false,
    isFetching: false,
    refetch: vi.fn(),
  },
  retry: undefined as undefined | { onPress: () => void; disabled: boolean },
  searchQuery: {
    data: { pages: [{ items: [], warnings: [] as string[] }] },
    isError: false,
    isLoading: false,
    refetch: vi.fn(),
  },
  retrySearch: undefined as undefined | (() => void),
  push: vi.fn(),
  openRelease: undefined as undefined | ((release: unknown) => void),
}));
vi.mock("react-native", () => ({
  View: ({ children }: { children: ReactNode }) => <div>{children}</div>,
  Text: ({ children }: { children: ReactNode }) => <span>{children}</span>,
  Pressable: ({
    children,
    onPress,
  }: {
    children: ReactNode;
    onPress: () => void;
  }) => {
    mock.retrySearch = onPress;
    return <button>{children}</button>;
  },
  PixelRatio: { get: () => 2 },
}));
vi.mock("@tanstack/react-query", () => ({
  useQuery: () => mock.query,
  useInfiniteQuery: () => mock.searchQuery,
}));
vi.mock("expo-router/react-navigation", () => ({ useHeaderHeight: () => 0 }));
vi.mock("../components/glass-segmented-control", () => ({
  GlassSegmentedControl: () => null,
}));
vi.mock("../components/artist-row", () => ({ ArtistRow: () => null }));
vi.mock("expo-router", () => ({
  Stack: { Screen: () => null },
  useLocalSearchParams: () => ({ id: "123", name: "Artist" }),
  useRouter: () => ({ push: mock.push }),
}));
// The pure label and artwork helpers are the real ones.
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  api: {},
  SEARCH_TYPE_OPTIONS: [],
  useAuth: () => ({ me: { id: "user" } }),
}));
vi.mock("@shopify/flash-list", () => ({
  FlashList: ({
    data,
    ListHeaderComponent,
    ListEmptyComponent,
    ListFooterComponent,
    renderItem,
  }: {
    data: unknown[];
    ListHeaderComponent: ReactNode;
    ListEmptyComponent: ReactNode;
    ListFooterComponent?: ReactNode;
    renderItem: (args: { item: unknown; index: number }) => ReactNode;
  }) => (
    <div>
      {ListHeaderComponent}
      {data.length
        ? data.map((item, index) => (
            <div key={index}>{renderItem({ item, index })}</div>
          ))
        : ListEmptyComponent}
      {ListFooterComponent}
    </div>
  ),
}));
vi.mock("../components/artist/artist-hero", () => ({
  ARTIST_AVATAR_SIZE: 100,
  ArtistHero: ({ name, imageUri }: { name: string; imageUri: string | null }) => (
    <header data-image={imageUri ?? "none"}>{name}</header>
  ),
}));
vi.mock("../components/artist/artist-play-controls", () => ({
  ArtistPlayControls: ({ detail }: { detail?: string }) => <p>{detail}</p>,
}));
vi.mock("../components/library/ranked-track-row", () => ({
  RankedTrackRow: ({ rank, track }: { rank: number; track: { title: string } }) => (
    <span>{`${rank}. ${track.title}`}</span>
  ),
}));
vi.mock("../components/artist/artist-discography", () => ({
  ArtistDiscography: ({
    releases,
    onOpen,
  }: {
    releases: { title: string; kind?: string }[];
    onOpen: (release: unknown) => void;
  }) => {
    mock.openRelease = onOpen;
    return (
      <ul>
        {releases.map((release) => (
          <li key={release.title}>{`${release.title} (${release.kind})`}</li>
        ))}
      </ul>
    );
  },
}));
vi.mock("../components/section", () => ({
  Section: ({ title }: { title: string }) => <h2>{title}</h2>,
}));
vi.mock("../components/track-row", () => ({
  TrackRow: ({ track }: { track: { title: string } }) => (
    <span>{track.title}</span>
  ),
}));
vi.mock("../components/album-row", () => ({
  AlbumRow: ({ album }: { album: { title: string } }) => (
    <span>{album.title}</span>
  ),
}));
vi.mock("../components/empty-state", () => ({
  EmptyState: ({
    message,
    loading,
  }: {
    message?: string;
    loading?: boolean;
  }) => <span>{loading ? "Loading" : message}</span>,
}));
vi.mock("../components/buttons", () => ({
  SecondaryButton: (props: {
    label: string;
    onPress: () => void;
    disabled: boolean;
  }) => {
    mock.retry = props;
    return <button disabled={props.disabled}>{props.label}</button>;
  },
}));
vi.mock("../components/dock/dock-context", () => ({
  useBottomDockInset: () => 0,
  useDockScrollHandler: () => ({}),
}));
vi.mock("../lib/use-play-queue", () => ({ usePlayQueue: () => vi.fn() }));
vi.mock("../theme/theme", () => ({
  useTheme: () => ({
    space: { lg: 24, md: 16 },
    color: { bg: "black", fgMuted: "gray", danger: "red" },
  }),
}));

beforeEach(() => {
  Object.assign(mock.query, {
    data: undefined,
    isError: false,
    isLoading: false,
    isFetching: false,
  });
  mock.query.refetch.mockReset();
  mock.searchQuery.data = { pages: [{ items: [], warnings: [] }] };
  mock.searchQuery.refetch.mockReset();
  mock.retrySearch = undefined;
});
const markup = () => {
  mock.retry = undefined;
  mock.openRelease = undefined;
  return renderToStaticMarkup(<TidalArtistScreen />);
};

it("shows a total failure with a working retry control", () => {
  mock.query.isError = true;
  const html = markup();
  expect(html).toContain("Couldn&#x27;t load artist");
  expect(html).not.toContain("No releases found");
  mock.retry?.onPress();
  expect(mock.query.refetch).toHaveBeenCalledOnce();
});

it("keeps available releases visible with partial failure warnings and during a failed refetch", () => {
  mock.query.data = {
    albums: [{ id: "1", title: "Available album" }],
    tracks: [],
    warnings: ["Couldn't load singles and EPs."],
  };
  const partial = markup();
  expect(partial).toContain("Couldn&#x27;t load singles and EPs.");
  expect(partial).toContain("Available album (Album)");
  mock.query.isError = true;
  const failed = markup();
  expect(failed).toContain("Couldn&#x27;t load artist");
  expect(failed).toContain("Available album");
  expect(mock.retry).toBeDefined();
});

it("distinguishes incomplete empty results from confirmed empty results and clears retry after recovery", () => {
  mock.query.data = {
    albums: [],
    tracks: [],
    warnings: ["Couldn't load albums."],
  };
  expect(markup()).not.toContain("No releases found");
  mock.query.isFetching = true;
  expect(markup()).toContain("Retrying…");
  expect(mock.retry?.disabled).toBe(true);
  mock.query.isFetching = false;
  mock.query.data = { albums: [], tracks: [] };
  const html = markup();
  expect(html).toContain("No releases found");
  expect(html).not.toContain("Retry artist");
  expect(html).not.toContain("Couldn");
});

it("uses the artist profile for the name and picture, falling back to the top track", () => {
  const track = { id: "t1", title: "Hit" };
  mock.query.data = { albums: [], tracks: [track] };
  const fallback = markup();
  expect(fallback).toContain('data-image="/api/tracks/t1/cover?size=256">Artist</header>');
  mock.query.data = {
    artist: { name: "Profile Name", cover_url: "/api/covers/remote?url=x" },
    albums: [],
    tracks: [track],
  };
  // Sized like the fallback, since it's one of our cover endpoints.
  expect(markup()).toContain(
    'data-image="/api/covers/remote?url=x&amp;size=256">Profile Name</header>',
  );
});

it("ranks the first five popular tracks and files releases by kind", () => {
  mock.query.data = {
    albums: [
      { id: "tidal:1", title: "Older", release_year: 2020, track_count: 12, duration_ms: 2_700_000 },
      { id: "tidal:2", title: "Newer single", release_year: 2024, track_count: 1, duration_ms: 180_000 },
    ],
    tracks: Array.from({ length: 7 }, (_, i) => ({ id: `t${i + 1}`, title: `Track ${i + 1}` })),
  };
  const collapsed = markup();
  expect(collapsed).toContain("<h2>Popular</h2>");
  expect(collapsed).toContain("5. Track 5");
  expect(collapsed).not.toContain("Track 6");
  expect(collapsed).toContain("2 releases · 7 popular tracks");
  expect(collapsed).toMatch(/Newer single \(Single\).*Older \(Album\)/);
  expect(collapsed).not.toContain("No releases found");
});

it("does not confirm an empty search while a stream failed, and offers retry", () => {
  mock.searchQuery.data.pages[0].warnings = [
    "TIDAL album search is unavailable.",
  ];
  const html = renderToStaticMarkup(<SearchResults search="hello" />);
  expect(html).toContain("TIDAL album search is unavailable.");
  expect(html).not.toContain("No matching results.");
  mock.retrySearch?.();
  expect(mock.searchQuery.refetch).toHaveBeenCalledOnce();
  mock.searchQuery.data.pages[0].warnings = [];
  const recovered = renderToStaticMarkup(<SearchResults search="hello" />);
  expect(recovered).toContain("No matching results.");
  expect(recovered).not.toContain("Retry search");
});

it("shows each search warning once across loaded pages", () => {
  mock.searchQuery.data = {
    pages: [
      { items: [], warnings: ["TIDAL is slow."] },
      { items: [], warnings: ["TIDAL is slow.", "Local search is rebuilding."] },
    ],
  };
  const html = renderToStaticMarkup(<SearchResults search="hello" />);
  expect(html.split("TIDAL is slow.")).toHaveLength(2);
  expect(html).toContain("Local search is rebuilding.");
});

it("folds a release's explicit and clean copies into one tile", () => {
  mock.query.data = {
    albums: [
      { id: "tidal:1", source_id: "1", title: "Powiedz To", release_year: 2026, track_count: 1, duration_ms: 180_000, explicit: true },
      { id: "tidal:2", source_id: "2", title: "Powiedz To", release_year: 2026, track_count: 1, duration_ms: 180_000 },
      { id: "tidal:3", source_id: "3", title: "LP", release_year: 2025, track_count: 12, duration_ms: 2_700_000 },
    ],
    tracks: [],
  };
  const html = markup();
  expect(html.split("Powiedz To (Single)")).toHaveLength(2);
  expect(html).toContain("LP (Album)");
  expect(html).toContain("2 releases");
});

it("opens a TIDAL release by its TIDAL id", () => {
  mock.query.data = {
    albums: [{ id: "tidal:9", title: "LP", track_count: 12, duration_ms: 2_700_000 }],
    tracks: [],
  };
  mock.push.mockReset();
  markup();
  expect(mock.openRelease).toBeDefined();
  mock.openRelease?.({ id: "tidal:9", source: "tidal", source_id: "9" });
  mock.openRelease?.({ id: "tidal:10", source: "tidal" });
  expect(mock.push.mock.calls.map(([route]) => route.params)).toEqual([
    { id: "9", artist: "123" },
    { id: "10", artist: "123" },
  ]);
});
