import { beforeEach, expect, it, vi } from "vitest";
import type { SearchAlbum } from "@music-library/core";
import { useReleaseVersions } from "../lib/release-versions";
import { useTidalMoreBy } from "../lib/album-more-by";

const q = vi.hoisted(() => ({
  options: undefined as { queryKey: unknown[]; enabled?: boolean; staleTime?: number } | undefined,
  data: undefined as unknown,
  cachedArtist: undefined as unknown,
}));
vi.mock("react", async (importOriginal) => ({
  ...(await importOriginal<typeof import("react")>()),
  useMemo: (fn: () => unknown) => fn(),
}));
vi.mock("@tanstack/react-query", () => ({
  useQueryClient: () => ({ getQueryData: () => q.cachedArtist }),
  useQuery: (options: NonNullable<typeof q.options>) => {
    q.options = options;
    return { data: options.enabled ? q.data : undefined };
  },
}));
vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  api: {},
  useAuth: () => ({ me: { id: "me" } }),
}));

beforeEach(() => {
  q.options = undefined;
  q.data = undefined;
  q.cachedArtist = undefined;
});

const tidal = (id: string, title: string): SearchAlbum => ({
  id: `tidal:${id}`,
  source: "tidal",
  source_id: id,
  title,
  is_compilation: false,
  track_count: 10,
  duration_ms: 40 * 60_000,
  has_cover: true,
  release_year: 2020,
});

it("names the TIDAL artist and lists their other releases, without this one", () => {
  q.data = { albums: [tidal("1", "Future Nostalgia"), tidal("2", "Radical Optimism")] };
  q.cachedArtist = { artist: { name: "Dua Lipa" } };
  useReleaseVersions("77", "1");
  const pickerKey = q.options?.queryKey;
  const more = useTidalMoreBy("77", "1");
  expect(q.options?.queryKey).toEqual(["user", "me", "tidal-releases", "77"]);
  expect(q.options?.queryKey).toEqual(pickerKey);
  expect(more.name).toBe("Dua Lipa");
  expect(more.releases.map((release) => release.source_id)).toEqual(["2"]);
});

it("keeps the releases when the artist profile is missing", () => {
  q.data = { albums: [tidal("1", "Future Nostalgia"), tidal("2", "Radical Optimism")], tracks: [] };
  const more = useTidalMoreBy("77", "1");
  expect(more.name).toBe("");
  expect(more.releases).toHaveLength(1);
});
