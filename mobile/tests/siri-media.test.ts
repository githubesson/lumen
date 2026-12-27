import { ApiError, type PlaylistUpdate } from "@music-library/core";
import { QueryClient } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
  cachedSiriCatalog,
  decodeSiriMediaIdentifier,
  loadSiriMediaQueue,
  rankNamedSiriItems,
  resolveSiriMediaRequest,
  siriMediaIdentifier,
  trackSiriMediaItem,
} from "../lib/siri-media";
import type { SiriPlayMediaRequest } from "../modules/siri-media";
import { qk } from "../lib/query-keys";
import { playlist } from "./fixtures/playlist";

type SiriClient = NonNullable<Parameters<typeof cachedSiriCatalog>[3]>;

function catalogClient() {
  const unexpected = (): never => { throw new Error("Unexpected Siri catalog request"); };
  return {
    getTrack: vi.fn<SiriClient["getTrack"]>(unexpected),
    listAlbumsPage: vi.fn<SiriClient["listAlbumsPage"]>(unexpected),
    listAlbumTracks: vi.fn<SiriClient["listAlbumTracks"]>(unexpected),
    listArtistsPage: vi.fn<SiriClient["listArtistsPage"]>(unexpected),
    listArtistTracks: vi.fn<SiriClient["listArtistTracks"]>(unexpected),
    listPlaylists: vi.fn<SiriClient["listPlaylists"]>(unexpected),
    listPlaylistTracks: vi.fn<SiriClient["listPlaylistTracks"]>(unexpected),
    listRecent: vi.fn<SiriClient["listRecent"]>(unexpected),
    searchTracks: vi.fn<SiriClient["searchTracks"]>(unexpected),
    playlistTracksUpdate: vi.fn<SiriClient["playlistTracksUpdate"]>(unexpected),
  } satisfies SiriClient;
}

function request(
  input: Partial<SiriPlayMediaRequest>,
): SiriPlayMediaRequest {
  return {
    requestId: "request-1",
    mediaType: "unknown",
    mediaItems: [],
    ...input,
  };
}

describe("Siri media identifiers", () => {
  it("round-trips ids that contain separators and URL characters", () => {
    const encoded = siriMediaIdentifier("playlist", "tidal:mix/a b");
    expect(decodeSiriMediaIdentifier(encoded)).toEqual({
      type: "playlist",
      lumenId: "tidal:mix/a b",
    });
  });

  it("rejects identifiers that do not belong to Lumen", () => {
    expect(decodeSiriMediaIdentifier("other:playlist:123")).toBeNull();
  });
});

describe("Siri catalog matching", () => {
  const defaults = { owner_id: "u-1", created_at: "", updated_at: "" };

  it("ranks exact and accent-insensitive playlist names first", () => {
    const playlists = ["Cafe", "Café del Mar", "Café", "Late Café"];
    expect(rankNamedSiriItems(playlists, "cafe", (name) => name)).toEqual([
      "Cafe",
      "Café",
      "Café del Mar",
      "Late Café",
    ]);
  });

  it("resolves a spoken playlist to stable app identifiers", async () => {
    const client = catalogClient();
    client.listPlaylists.mockResolvedValue([
      playlist("p-1", "Road Trip", defaults),
      playlist("p-2", "Road Trip Oldies", defaults),
    ]);

    const result = await resolveSiriMediaRequest(
      request({ mediaType: "playlist", mediaName: "Road Trip" }),
      undefined,
      client,
    );

    expect(result.map(({ lumenId, title }) => ({ lumenId, title }))).toEqual([
      { lumenId: "p-1", title: "Road Trip" },
      { lumenId: "p-2", title: "Road Trip Oldies" },
    ]);
  });

  it("uses a donated playlist container when Siri omits media items", async () => {
    const client = catalogClient();
    const result = await resolveSiriMediaRequest(
      request({
        mediaType: "playlist",
        mediaContainer: {
          identifier: siriMediaIdentifier("playlist", "p-container"),
          title: "Night Drive",
          type: "playlist",
        },
      }),
      undefined,
      client,
    );

    expect(result).toEqual([
      {
        identifier: siriMediaIdentifier("playlist", "p-container"),
        lumenId: "p-container",
        title: "Night Drive",
        type: "playlist",
      },
    ]);
    expect(client.listPlaylists).not.toHaveBeenCalled();
  });

  it("searches playlists by a non-donated media container title", async () => {
    const client = catalogClient();
    client.listPlaylists.mockResolvedValue([playlist("p-1", "Night Drive", defaults)]);

    const result = await resolveSiriMediaRequest(
      request({
        mediaType: "playlist",
        mediaContainer: {
          identifier: "",
          title: "Night Drive",
          type: "playlist",
        },
      }),
      undefined,
      client,
    );

    expect(result[0]).toMatchObject({
      lumenId: "p-1",
      title: "Night Drive",
      type: "playlist",
    });
  });

  it("loads a resolved playlist as a player queue", async () => {
    const client = catalogClient();
    client.listPlaylistTracks.mockResolvedValue({
      tracks: [
        {
          position: 0,
          track_id: "track-1",
          title: "Opening Track",
          duration_ms: 120_000,
          added_at: "",
        },
      ],
    });

    const queue = await loadSiriMediaQueue(
      {
        identifier: siriMediaIdentifier("playlist", "p-1"),
        lumenId: "p-1",
        title: "Road Trip",
        type: "playlist",
      },
      undefined,
      client,
    );

    expect(queue).toEqual([
      {
        id: "track-1",
        title: "Opening Track",
        duration_ms: 120_000,
        album_id: undefined,
        album_title: undefined,
        track_no: undefined,
        artist: undefined,
        source: undefined,
        source_id: undefined,
        source_album_id: undefined,
        cover_url: undefined,
      },
    ]);
  });
});

describe("cachedSiriCatalog", () => {
  const playlistTracks = {
    tracks: [{ position: 1, track_id: "t-1", title: "Downloaded", duration_ms: 1, added_at: "", play_count: 0 }],
  };

  it("reads what the screens cached while offline", async () => {
    const queryClient = new QueryClient();
    queryClient.setQueryData(qk.playlistTracks("u-1", "p-1"), playlistTracks);
    const client = catalogClient();
    const catalog = cachedSiriCatalog(queryClient, "u-1", () => true, client);

    await expect(
      loadSiriMediaQueue({ identifier: "x", lumenId: "p-1", title: "Road Trip", type: "playlist" }, undefined, catalog),
    ).resolves.toMatchObject([{ id: "t-1", title: "Downloaded" }]);
    expect(client.playlistTracksUpdate).not.toHaveBeenCalled();
    // Nothing cached: fail rather than wait on a request that can't finish.
    await expect(catalog.listAlbumTracks("a-1")).rejects.toThrow("Not available offline");
  });

  it("passes Siri's signal and ignores a validator without the tracks it describes", async () => {
    const queryClient = new QueryClient();
    queryClient.setQueryData(qk.playlistTracks("u-1", "p-1"), { etag: "v1" });
    const { signal } = new AbortController();
    const client = catalogClient();
    client.playlistTracksUpdate.mockResolvedValue({ data: playlistTracks });
    const catalog = cachedSiriCatalog(queryClient, "u-1", () => false, client);

    await expect(catalog.listPlaylistTracks("p-1", { signal })).resolves.toBe(playlistTracks);
    expect(client.playlistTracksUpdate).toHaveBeenCalledWith("p-1", "u-1", undefined, undefined, { signal });
    // Kept for a later request with no network.
    expect(queryClient.getQueryData(qk.playlistTracks("u-1", "p-1"))).toEqual(playlistTracks);
  });

  it("falls back to the cache when the server can't be reached", async () => {
    const queryClient = new QueryClient();
    queryClient.setQueryData(qk.playlistTracks("u-1", "p-1"), playlistTracks);
    const unreachable = new Error("Network request failed");
    const client = catalogClient();
    client.playlistTracksUpdate.mockRejectedValue(unreachable);
    client.listAlbumTracks.mockRejectedValue(unreachable);
    const catalog = cachedSiriCatalog(queryClient, "u-1", () => false, client);

    await expect(catalog.listPlaylistTracks("p-1")).resolves.toBe(playlistTracks);
    await expect(catalog.listAlbumTracks("a-1")).rejects.toBe(unreachable);
  });

  describe("with a server that's slow to answer", () => {
    const key = qk.playlistTracks("u-1", "p-1");
    const refreshed = { tracks: [] };
    const cached = { ...playlistTracks, etag: "v1" };
    let queryClient: QueryClient;
    let answer: { resolve: (data: PlaylistUpdate) => void; reject: (error: Error) => void };
    let read: () => Promise<unknown>;

    beforeEach(() => {
      vi.useFakeTimers();
      queryClient = new QueryClient();
      queryClient.setQueryData(key, cached);
      const client = catalogClient();
      client.playlistTracksUpdate.mockImplementation(
        () => new Promise((resolve, reject) => { answer = { resolve, reject }; }),
      );
      const catalog = cachedSiriCatalog(queryClient, "u-1", () => false, client);
      read = () => catalog.listPlaylistTracks("p-1");
    });
    afterEach(() => vi.useRealTimers());

    it("plays the cached copy well inside Siri's limit, and keeps the late answer", async () => {
      const playing = read();
      await vi.advanceTimersByTimeAsync(1_000);
      await expect(playing).resolves.toBe(cached);
      answer.resolve({ data: refreshed });
      await vi.advanceTimersByTimeAsync(0);
      expect(queryClient.getQueryData(key)).toEqual(refreshed);
    });

    it("prefers the server's answer while there's still time for it", async () => {
      const playing = read();
      await vi.advanceTimersByTimeAsync(900);
      answer.resolve({ data: refreshed });
      await expect(playing).resolves.toBe(refreshed);
      expect(vi.getTimerCount()).toBe(0);
    });

    it("drops the cached copy when the late answer refuses it", async () => {
      const playing = read();
      await vi.advanceTimersByTimeAsync(1_000);
      await playing;
      answer.reject(new ApiError(404, "not found"));
      await vi.advanceTimersByTimeAsync(0);
      expect(queryClient.getQueryData(key)).toBeUndefined();
    });

    it("waits for the server when another read finds the cached copy gone", async () => {
      const playing = read();
      const { reject } = answer;
      const settled = vi.fn();
      const gone = expect(playing.finally(settled)).rejects.toThrow("Network request failed");
      const again = expect(read()).rejects.toMatchObject({ status: 404 });
      answer.reject(new ApiError(404, "not found"));
      await again;
      await vi.advanceTimersByTimeAsync(1_000);
      expect(settled).not.toHaveBeenCalled();
      reject(new Error("Network request failed"));
      await gone;
    });

    it("plays what another read has since refreshed", async () => {
      const playing = read();
      queryClient.setQueryData(key, refreshed);
      await vi.advanceTimersByTimeAsync(1_000);
      await expect(playing).resolves.toEqual(refreshed);
    });

    it("uses the newer copy if a 304 arrives after a refresh", async () => {
      const playing = read();
      const latest = queryClient.setQueryData(key, { ...refreshed, etag: "v2" });
      answer.resolve({ data: null });
      await expect(playing).resolves.toBe(latest);
      expect(queryClient.getQueryData(key)).toBe(latest);
    });

    it.each([200, 304])("doesn't clear a later edit's invalidation with a late %i", async (status) => {
      const playing = read();
      await queryClient.invalidateQueries({ queryKey: key });
      answer.resolve({ data: status === 304 ? null : refreshed });
      await playing;
      expect(queryClient.getQueryState(key)?.isInvalidated).toBe(true);
      expect(queryClient.getQueryData(key)).toBe(cached);
    });

    it("caches a successful read started after an edit for the next offline request", async () => {
      await queryClient.invalidateQueries({ queryKey: key });
      const playing = read();
      answer.resolve({ data: refreshed, etag: "v2" });
      await playing;
      expect(queryClient.getQueryData(key)).toEqual({ ...refreshed, etag: "v2" });
    });

    it("returns a full answer without overwriting a concurrent cache write", async () => {
      const playing = read();
      const latest = queryClient.setQueryData(key, { ...cached, etag: "v3" });
      answer.resolve({ data: refreshed, etag: "v2" });
      await expect(playing).resolves.toEqual({ ...refreshed, etag: "v2" });
      expect(queryClient.getQueryData(key)).toBe(latest);
    });

    it("doesn't play or restore a copy removed before a 304 arrives", async () => {
      const playing = read();
      queryClient.removeQueries({ queryKey: key });
      answer.resolve({ data: null });
      await expect(playing).rejects.toThrow();
      expect(queryClient.getQueryData(key)).toBeUndefined();
    });

    it("doesn't put a late answer into the next account's cache", async () => {
      const playing = read();
      await vi.advanceTimersByTimeAsync(1_000);
      await playing;
      queryClient.clear();
      answer.resolve({ data: refreshed });
      await vi.advanceTimersByTimeAsync(0);
      expect(queryClient.getQueryData(key)).toBeUndefined();
    });
  });

  it("doesn't play a cached copy of something the server refuses", async () => {
    const queryClient = new QueryClient();
    queryClient.setQueryData(qk.playlistTracks("u-1", "p-1"), playlistTracks);
    const deleted = new ApiError(404, "not found");
    const client = catalogClient();
    client.playlistTracksUpdate.mockRejectedValue(deleted);
    const catalog = cachedSiriCatalog(queryClient, "u-1", () => false, client);

    await expect(catalog.listPlaylistTracks("p-1")).rejects.toBe(deleted);
    // Dropped, so a later request without a network can't play it either.
    expect(queryClient.getQueryData(qk.playlistTracks("u-1", "p-1"))).toBeUndefined();
  });
});

describe("Siri media items", () => {
  it("cleans mis-encoded tag text in what Siri says and donates", () => {
    expect(
      trackSiriMediaItem({
        id: "t-1",
        title: "Intro Â· Live",
        artist: "Ã\u0085Â\u0081ights",
        duration_ms: 1,
      }),
    ).toMatchObject({ title: "Intro · Live", artist: "Lights" });
  });

  it("leaves out an artist the track doesn't have", () => {
    expect(trackSiriMediaItem({ id: "t-1", title: "Song", duration_ms: 1 }).artist).toBeUndefined();
  });
});
