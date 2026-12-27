import React, { type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, expect, it, vi } from "vitest";
import { albumCoverUrl, ApiError } from "@music-library/core";
import AlbumDetailScreen from "../app/(tabs)/(library,browse)/albums/[id]";
import AlbumEditScreen from "../app/(tabs)/(library,browse)/albums/edit";
import ArtistDetailScreen from "../app/(tabs)/(library,browse)/artists/[id]";
import { ALBUM_TRACK_LIST_PROPS } from "../components/album-track-list";

const mock = vi.hoisted(() => ({
  album: {} as Record<string, unknown>,
  revision: 0,
  preview: "",
  tracks: undefined as { id: string; title: string; artist?: string; track_no?: number }[] | undefined,
  tracksError: null as ApiError | null,
  metadataError: null as ApiError | null,
  retry: vi.fn(),
  footer: {} as Record<string, unknown>,
  moreBy: {} as { artist?: string; onOpenArtist?: unknown },
  moreByArgs: [] as unknown[],
  list: {} as {
    onEndReached?: () => void;
    onEndReachedThreshold?: number;
    onLayout?: unknown;
    removeClippedSubviews?: boolean;
  },
  screen: {} as { scrollEdgeEffects?: { top: string } },
}));
vi.mock("../lib/use-screen-poll", () => ({ useScreenPoll: () => (base: number | false) => base }));
vi.mock("react-native", () => ({
  Text: () => null,
  Switch: () => null,
  ScrollView: ({ children }: { children?: ReactNode }) => children,
  View: ({ children }: { children?: ReactNode }) => <div>{children}</div>,
  Pressable: ({ children }: { children?: ReactNode }) => <button>{children}</button>,
  PixelRatio: { get: () => 3 },
}));
vi.mock("@tanstack/react-query", () => ({
  useQueryClient: () => ({ setQueryData: vi.fn() }),
  useQuery: ({ queryKey }: { queryKey: unknown[] }) => {
    const metadata = { isError: !!mock.metadataError, error: mock.metadataError, refetch: vi.fn() };
    if (queryKey[2] === "album") return { ...metadata, data: mock.album };
    if (queryKey[2] === "artist") return { ...metadata, data: { id: "ar1", name: "Band" } };
    if (queryKey[2] === "album-tracks" || queryKey[2] === "artist-tracks") {
      return { data: mock.tracks, isError: !!mock.tracksError, error: mock.tracksError, refetch: mock.retry };
    }
    return { data: 0 };
  },
}));
vi.mock("expo-router", () => ({
  Stack: {
    Screen: ({ options }: { options: typeof mock.screen }) => {
      mock.screen = options;
      return null;
    },
  },
  useLocalSearchParams: () => ({ id: "a1" }),
  useSegments: () => [],
  useRouter: () => ({ push: vi.fn() }),
}));
vi.mock("expo-symbols", () => ({ SymbolView: () => null }));
vi.mock("expo-haptics", () => ({ selectionAsync: vi.fn(), impactAsync: vi.fn(), ImpactFeedbackStyle: {} }));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  api: {},
  useAuth: () => ({ me: { id: "me", role: "user" } }),
}));
vi.mock("@shopify/flash-list", () => ({
  FlashList: (props: typeof mock.list & { ListFooterComponent?: ReactNode }) => {
    mock.list = props;
    return <div>{props.ListFooterComponent}</div>;
  },
}));
vi.mock("../components/album-header", () => ({
  useAlbumCoverSize: () => 440,
  useAlbumCoverInset: () => 0,
  useAlbumHeroScroll: () => ({
    onScroll: () => {},
    scrollEventThrottle: 16,
    titleShown: false,
    overCover: true,
    onTitleBottom: () => {},
    headerHeight: 116,
    bottomInset: 34,
    edgeNudge: false,
    onListLayout: () => {},
  }),
  albumScrollEdgeEffects: (under: boolean) => ({ top: under ? "soft" : "hidden" }),
  AlbumTopScrim: () => null,
  AlbumHeader: () => null,
}));
vi.mock("../components/album-footer", () => ({
  AlbumFooter: (props: Record<string, unknown>) => {
    mock.footer = props;
    return null;
  },
}));
vi.mock("../components/album-more-by", () => ({
  AlbumMoreBy: (props: typeof mock.moreBy) => {
    mock.moreBy = props;
    return null;
  },
}));
vi.mock("../lib/album-more-by", () => ({
  useLibraryMoreBy: (...args: unknown[]) => {
    mock.moreByArgs = args;
    return [];
  },
}));
vi.mock("../components/album-track-row", () => ({ AlbumTrackRow: () => null }));
vi.mock("../lib/album-cover-revisions", () => ({ useAlbumCoverRevision: () => mock.revision }));
vi.mock("../lib/pick-cover", () => ({}));
vi.mock("../components/cached-artwork", () => ({
  CachedArtwork: ({ source }: { source: { uri: string } }) => {
    mock.preview = source.uri;
    return null;
  },
}));
vi.mock("../components/buttons", () => ({ PrimaryButton: () => null, SecondaryButton: () => null }));
vi.mock("../components/form-field", () => ({
  FormField: ({ children }: { children?: ReactNode }) => children,
  FormTextInput: () => null, FormError: () => null,
}));
vi.mock("../components/primitives", () => ({ Card: () => null }));
vi.mock("../components/header-buttons", () => ({}));
vi.mock("../components/artist/artist-hero", () => ({ ArtistHero: () => null, ARTIST_AVATAR_SIZE: 120 }));
vi.mock("../components/artist/artist-discography", () => ({ ArtistDiscography: () => null }));
vi.mock("../components/artist/artist-play-controls", () => ({ ArtistPlayControls: () => null }));
vi.mock("../components/track-row", () => ({ TrackRow: () => null }));
vi.mock("../components/section", () => ({ Section: () => null }));
vi.mock("../components/empty-state", () => ({
  EmptyState: ({ message, action }: { message?: string; action?: string }) => <span>{message} {action}</span>,
  retryAction: (_: unknown, tracks: { refetch: unknown }) => tracks.refetch === mock.retry ? "Retry" : undefined,
}));
vi.mock("../components/dock/dock-context", () => ({
  useBottomDockInset: () => 0,
  useDockScrollHandler: () => ({}),
}));
vi.mock("../context/player", () => ({
  usePlayTrack: () => vi.fn(),
  usePlayerPlayback: () => ({ shuffle: false }),
  useCurrentTrack: () => null,
  useIsPlaying: () => false,
}));
vi.mock("../lib/use-play-queue", () => ({ usePlayQueue: () => vi.fn(), listPlaybackQueue: () => [] }));
vi.mock("../lib/album-download", () => ({ useAlbumDownloadAction: () => undefined }));
vi.mock("../lib/use-image-failure", () => ({ useImageFailure: () => ({ failed: false, onError: () => {} }) }));
vi.mock("../theme/theme", () => ({
  useTheme: () => ({ space: { lg: 16, md: 12 }, radius: { md: 12 }, color: { bg: "black", fg: "white", accent: "blue" } }),
}));

beforeEach(() => {
  mock.revision = 0;
  mock.tracksError = null;
  mock.metadataError = null;
  mock.album = {
    id: "a1",
    title: "Record",
    artist_id: "ar1",
    artist_name: "Band",
    artist_has_page: true,
    is_compilation: false,
    release_year: 2021,
    release_date: "2021-05-14",
    copyright: "© 2021 Band Records",
    track_count: 2,
    duration_ms: 300_000,
    has_cover: true,
  };
  mock.tracks = [
    { id: "t1", title: "One", artist: "Band", track_no: 1 },
    { id: "t2", title: "Two", artist: "Band", track_no: 2 },
  ];
  mock.moreByArgs = [];
});

it("reopens the album editor with the latest shared cover revision", () => {
  renderToStaticMarkup(<AlbumEditScreen />);
  const first = mock.preview;
  mock.revision = 123;
  renderToStaticMarkup(<AlbumEditScreen />);
  expect(mock.preview).not.toBe(first);
  expect(mock.preview).toBe(albumCoverUrl("a1", 360, 123));
});

it.each([
  { name: "album", Screen: AlbumDetailScreen },
  { name: "artist", Screen: ArtistDetailScreen },
])("offers a retry on missing songs and keeps saved songs on the $name page", ({ Screen }) => {
  mock.tracksError = new ApiError(503, "Offline");
  mock.metadataError = mock.tracksError;
  expect(renderToStaticMarkup(<Screen />)).not.toContain("Retry");
  expect(mock.list).toMatchObject({ data: mock.tracks });
  mock.metadataError = null;
  mock.tracksError = new ApiError(404, "Gone");
  expect(renderToStaticMarkup(<Screen />)).toContain("Retry");
  mock.tracksError = new ApiError(503, "Offline");
  mock.tracks = undefined;
  expect(renderToStaticMarkup(<Screen />)).toContain("Retry");
});

it("uses the fixed album cells without native clipping", () => {
  renderToStaticMarkup(<AlbumDetailScreen />);
  expect(mock.list).toMatchObject(ALBUM_TRACK_LIST_PROPS);
  expect(mock.list.removeClippedSubviews).toBe(false);
});

it("closes the page with the release's date, length and copyright", () => {
  renderToStaticMarkup(<AlbumDetailScreen />);
  expect(mock.footer).toMatchObject({
    releaseDate: "2021-05-14",
    releaseYear: 2021,
    copyright: "© 2021 Band Records",
    trackCount: 2,
    durationMs: 300_000,
  });
});

it("asks for the linked artist's other albums only once the page nears its end", () => {
  renderToStaticMarkup(<AlbumDetailScreen />);
  expect(mock.moreByArgs).toEqual(["ar1", "a1", false]);
  expect(mock.moreBy.artist).toBe("Band");
  expect(typeof mock.moreBy.onOpenArtist).toBe("function");
  expect(typeof mock.list.onEndReached).toBe("function");
  expect(mock.list.onEndReachedThreshold).toBe(1);
});

it("asks the library's album artist when the copied release credits someone else", () => {
  mock.album = { ...mock.album, tidal_album_id: "77", artist_names: ["TIDAL Name"] };
  renderToStaticMarkup(<AlbumDetailScreen />);
  expect(mock.moreByArgs[0]).toBe("ar1");
  expect(mock.moreBy.artist).toBe("Band");
});

it("has no artist to ask when the album artist has no page", () => {
  mock.album = { ...mock.album, artist_has_page: false };
  renderToStaticMarkup(<AlbumDetailScreen />);
  expect(mock.moreByArgs[0]).toBeUndefined();
  expect(mock.moreBy.onOpenArtist).toBeUndefined();
});

it("keeps iOS's edge blur off the cover and re-applies it on each list layout", () => {
  renderToStaticMarkup(<AlbumDetailScreen />);
  expect(mock.screen.scrollEdgeEffects?.top).toBe("hidden");
  expect(typeof mock.list.onLayout).toBe("function");
});
