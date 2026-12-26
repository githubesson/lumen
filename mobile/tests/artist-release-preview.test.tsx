import { act } from "react";
import { onlineManager, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, libraryArtistReleases, type TrackListItem } from "@music-library/core";
import { useLibraryMoreBy } from "../lib/album-more-by";
import { invalidateLibrary, qk } from "../lib/query-keys";
import { mountHeadless, until } from "./fixtures/headless-root";

vi.mock("@music-library/core", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@music-library/core")>()),
  useAuth: () => ({ me: { id: "me" } }),
}));

const rows: TrackListItem[] = Array.from({ length: 20 }, (_, i) => ({
  id: `t${i}`, title: "Song", duration_ms: 1000, album_id: `a${i}`, album_title: `Album ${i}`,
}));
const releases = libraryArtistReleases(rows).slice(0, 13);
const full = qk.artistTracks("me", "artist");
const preview = qk.artistReleasePreview("me", "artist");
const path = "/api/artists/artist/tracks";
const fetch = vi.fn(async (_url: string) => Response.json({ releases }));
let client: QueryClient;
let close: () => Promise<void>;
let shown: string[];

async function open(album: string, wanted = true, artist: string | undefined = "artist") {
  function Shelf() {
    shown = useLibraryMoreBy(artist, album, wanted).map((release) => release.id);
    return null;
  }
  close = await mountHeadless(<QueryClientProvider client={client}><Shelf /></QueryClientProvider>);
}

beforeEach(() => {
  vi.stubEnv("EXPO_OS", "ios");
  vi.stubGlobal("fetch", fetch.mockReset());
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
});
afterEach(async () => {
  await close();
  client.clear();
  onlineManager.setOnline(true);
  vi.unstubAllGlobals();
  vi.unstubAllEnvs();
});

it("shares one preview across albums but leaves the artist's list to load in full", async () => {
  await open("a3", false);
  await close();
  await open("a3", true, "");
  await close();
  expect(fetch).not.toHaveBeenCalled();
  await open("a3");
  await until(() => expect(shown).toEqual(releases.map((r) => r.id).filter((id) => id !== "a3")));
  await close();
  await open("a19");
  expect(shown).toEqual(releases.slice(0, 12).map((r) => r.id));
  expect(client.getQueryData(full)).toBeUndefined();
  expect(client.getQueryData(qk.artistReleasePreview("other", "artist"))).toBeUndefined();
  fetch.mockResolvedValueOnce(Response.json(rows));
  await act(async () => {
    await client.fetchQuery({ queryKey: full, queryFn: () => api.listArtistTracks("artist") });
  });
  expect(client.getQueryData(full)).toEqual(rows);
  expect(fetch.mock.calls.map(([url]) => url)).toEqual([path + "?release_preview=1", path]);
});

it("reuses fresh tracks and refreshes the mounted shelf after an album edit", async () => {
  client.setQueryData(full, rows.slice(0, 2));
  await open("a0");
  expect(shown).toEqual(["a1"]);
  expect(fetch).not.toHaveBeenCalled();
  await act(async () => invalidateLibrary(client, { kind: "album", id: "a0" }));
  await until(() => expect(shown).toHaveLength(12));
  expect(fetch).toHaveBeenCalledTimes(1);
  expect(client.getQueryData(full)).toHaveLength(2);
});

it("shows stale tracks offline, then replaces them with a preview on reconnect", async () => {
  onlineManager.setOnline(false);
  client.setQueryData(full, rows.slice(0, 2), { updatedAt: Date.now() - 301_000 });
  await open("a0");
  expect(shown).toEqual(["a1"]);
  expect(fetch).not.toHaveBeenCalled();
  await act(async () => onlineManager.setOnline(true));
  await until(() => expect(shown).toHaveLength(12));
  expect(client.getQueryData(preview)).toEqual(releases);
});

it("retains the complete response from servers that ignore release_preview", async () => {
  fetch.mockResolvedValueOnce(Response.json(rows));
  await open("a1");
  await until(() => expect(shown).toHaveLength(12));
  expect(client.getQueryData(full)).toEqual(rows);
  expect(client.getQueryData(preview)).toHaveLength(13);
  expect(fetch).toHaveBeenCalledTimes(1);
});

it("keeps a stale shelf on a dropped refresh but hides it on refusal", async () => {
  client.setQueryData(preview, releases, { updatedAt: Date.now() - 301_000 });
  fetch.mockRejectedValueOnce(new TypeError("Connection lost"));
  await open("a1");
  await until(() => expect(client.getQueryState(preview)?.status).toBe("error"));
  expect(shown).toHaveLength(12);
  fetch.mockResolvedValueOnce(new Response("Forbidden", { status: 403 }));
  await act(async () => invalidateLibrary(client));
  await until(() => expect(shown).toEqual([]));
  expect(fetch).toHaveBeenCalledTimes(2);
  expect(client.getQueryData(full)).toBeUndefined();
});
