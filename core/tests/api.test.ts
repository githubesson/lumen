import { advanceAuthGeneration, holdRequests, watchSession } from "../src/api-transport";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  ApiError,
  albumCoverUrl,
  api,
  createTrackShareLink,
  downloadStreamUrl,
  errorMessage,
  getPublicTrackShare,
  offlineStreamUrl,
  parseTrackShareUrl,
  probeStreamUrl,
  resolveCoverUrl,
  setBaseUrl,
  setFormFetch,
  setOfflineCheck,
  setUnauthorizedHandler,
  trackSharePreviewVideoUrl,
} from "../src/api";

it("asks for provisional lyrics only when told to", async () => {
  const fetchMock = vi.fn(async (_url: string) => Response.json({}));
  vi.stubGlobal("fetch", fetchMock);
  await api.getLyrics({ track_name: "Song", duration: 200, provisional: true });
  await api.getLyrics({ track_name: "Song", duration: 200 });
  vi.unstubAllGlobals();
  expect(fetchMock.mock.calls.map(([url]) => url)).toEqual([
    "/api/lyrics?track_name=Song&duration=200&provisional=1",
    "/api/lyrics?track_name=Song&duration=200",
  ]);
});

describe("discovery requests", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("accepts a committed analysis action without parsing a status response", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(null, { status: 204 })));
    await expect(api.controlAnalysis("pause")).resolves.toBeUndefined();
  });

  it("keeps the original station on radio continuation requests", async () => {
    const fetchMock = vi.fn(async () => Response.json({ tracks: [] }));
    vi.stubGlobal("fetch", fetchMock);
    const station = "8e92dcd7-f5d9-4ad6-a793-82706bc2470a";
    await api.getSongRadio("tidal:9", 2, { station });
    expect(fetchMock).toHaveBeenCalledWith(
      `/api/discovery/radio?seed=tidal%3A9&page=2&station=${station}`,
      expect.objectContaining({ credentials: "include" }),
    );
  });
});

describe("share snippet requests", () => {
  afterEach(() => {
    setBaseUrl("");
    vi.unstubAllGlobals();
  });

  it("sends the selected duration when creating a link", async () => {
    const fetchMock = vi.fn(async () => Response.json({
      url: "https://lumen.test/share/track/1?t=12&d=75&sig=x",
      start_sec: 12,
      duration_sec: 75,
    }));
    vi.stubGlobal("fetch", fetchMock);

    await createTrackShareLink("track/id", 12.9, 75.9);

    expect(fetchMock).toHaveBeenCalledWith(
      "/api/tracks/track%2Fid/share?t=12&d=75",
      expect.objectContaining({ method: "POST", credentials: "include" }),
    );
  });

  it("preserves legacy public links that have no duration field", async () => {
    const fetchMock = vi.fn(async () => Response.json({}));
    vi.stubGlobal("fetch", fetchMock);

    await getPublicTrackShare("track-1", 12, "legacy-signature");
    expect(fetchMock).toHaveBeenCalledWith(
      "/api/public/share/track/track-1?t=12&sig=legacy-signature",
      expect.any(Object),
    );
  });

  it("sends duration when resolving a new public link", async () => {
    const fetchMock = vi.fn(async () => Response.json({}));
    vi.stubGlobal("fetch", fetchMock);

    await getPublicTrackShare("track-1", 12, "signature", 75);
    expect(fetchMock).toHaveBeenCalledWith(
      "/api/public/share/track/track-1?t=12&sig=signature&d=75",
      expect.any(Object),
    );
  });
});

describe("complete favorites", () => {
  afterEach(() => vi.unstubAllGlobals());
  it("includes favorites beyond the server's default page", async () => {
    const fetchMock = vi.fn(async (path: string) => {
      const offset = Number(new URL(path, "https://test.invalid").searchParams.get("offset"));
      return Response.json(Array.from({ length: offset === 0 ? 500 : 17 }, (_, index) => ({ id: String(offset + index) })));
    });
    vi.stubGlobal("fetch", fetchMock);
    expect(await api.listFavorites()).toHaveLength(517);
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual([
      "/api/favorites?limit=500&offset=0", "/api/favorites?limit=500&offset=500",
    ]);
  });
  it("reports a non-JSON playlist response as an ApiError", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response("<html>", { status: 200, headers: { "Content-Type": "text/html" } })));
    await expect(api.listPlaylistTracksIfChanged("playlist")).rejects.toMatchObject({ status: 200, message: "Unexpected non-JSON response from the server." });
  });
  it("rejects a partial response on either whole-playlist reader", async () => {
    const fetchMock = vi.fn(async () => Response.json({ counts: [1], base: "x", etag: '"v2"' }));
    vi.stubGlobal("fetch", fetchMock);
    await expect(api.listPlaylistTracks("p")).rejects.toThrow("Invalid playlist");
    await expect(api.listPlaylistTracksIfChanged("p", '"v1"')).rejects.toThrow("Invalid playlist");
    expect(fetchMock).toHaveBeenCalledWith("/api/playlists/p/tracks", expect.any(Object));
  });
  it("returns the whole playlist-tracks snapshot with its ETag", async () => {
    const body = { tracks: [{ position: 0, track_id: "t1", title: "A", duration_ms: 1, source: "tidal" }], tidal_queued: 0, tidal_retry_at: "2026-10-14T00:00:00Z" };
    vi.stubGlobal("fetch", vi.fn(async () => Response.json(body, { headers: { ETag: '"v2"' } })));
    expect(await api.listPlaylistTracksIfChanged("playlist", '"v1"')).toEqual({ etag: '"v2"', data: body });
  });
  it("only requests a limited playlist when explicitly previewing it", async () => {
    const fetchMock = vi.fn(async (_url: string) => Response.json({ tracks: [], total: 0 }));
    vi.stubGlobal("fetch", fetchMock);
    await api.previewPlaylistTracks("my/list", 32);
    await api.listPlaylistTracks("my/list");
    expect(fetchMock.mock.calls.map(([url]) => url)).toEqual([
      "/api/playlists/my%2Flist/tracks?preview=1&limit=32",
      "/api/playlists/my%2Flist/tracks",
    ]);
  });
  it("handles an unchanged playlist without parsing an empty response", async () => {
    const fetchMock = vi.fn(async () => new Response(null, { status: 304, headers: { ETag: '"rows"' } }));
    vi.stubGlobal("fetch", fetchMock);
    expect(await api.listPlaylistTracksIfChanged("playlist", '"rows"')).toEqual({ data: null, etag: '"rows"' });
    expect(fetchMock).toHaveBeenCalledWith("/api/playlists/playlist/tracks", expect.objectContaining({ headers: expect.objectContaining({ "If-None-Match": '"rows"' }) }));
  });
  it("reads all favorites at once, and by pages from servers that can't", async () => {
    const song = (_: unknown, index: number) => ({ id: String(index) });
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) =>
      Response.json(Array.from({ length: 700 }, song), { headers: { ETag: '"all"' } }));
    vi.stubGlobal("fetch", fetchMock);
    expect(await api.listFavoritesIfChanged()).toMatchObject({ etag: '"all"', data: { length: 700 } });
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 304 }));
    expect(await api.listFavoritesIfChanged('"all"')).toEqual({ etag: '"all"', data: null });
    expect(fetchMock.mock.lastCall?.[1]?.headers).toMatchObject({ "If-None-Match": '"all"' });
    expect(fetchMock).toHaveBeenCalledTimes(2);

    let saved = 700;
    fetchMock.mockImplementation(async (path) => {
      const query = new URL(path, "https://test.invalid").searchParams;
      const [limit, offset] = [Number(query.get("limit")) || 200, Number(query.get("offset"))];
      return Response.json(Array.from({ length: Math.min(limit, saved - offset) }, song));
    });
    expect(await api.listFavoritesIfChanged()).toMatchObject({ data: { length: 700 } });
    expect(fetchMock).toHaveBeenCalledTimes(5);
    saved = 199;
    expect(await api.listFavoritesIfChanged()).toMatchObject({ data: { length: 199 } });
    expect(fetchMock).toHaveBeenCalledTimes(6);
  });
  it.each([
    ["browsers", (signal: AbortSignal) => signal.reason],
    // Expo's says nothing of an abort but in words, and not at once.
    ["Expo", () => new Error("fetch failed: Fetch request has been canceled")],
  ])("reads favorites by pages when one answer can't beat the deadline, with the fetch of %s", async (_, cancelled) => {
    vi.useFakeTimers();
    try {
      const fetchMock = vi.fn((path: string, init?: RequestInit) => path.includes("limit=all")
        ? new Promise<Response>((_, reject) => init!.signal!.addEventListener("abort", () =>
          setTimeout(() => reject(cancelled(init!.signal!)))))
        : Promise.resolve(Response.json([{ id: "a" }])));
      vi.stubGlobal("fetch", fetchMock);
      const slow = api.listFavoritesIfChanged('"old"');
      await vi.advanceTimersByTimeAsync(31_000);
      expect(await slow).toEqual({ data: [{ id: "a" }] });
      // Someone who left isn't sent the pages.
      const caller = new AbortController();
      const left = expect(api.listFavoritesIfChanged('"old"', { signal: caller.signal }))
        .rejects.toMatchObject({ name: "AbortError" });
      caller.abort();
      await vi.advanceTimersByTimeAsync(1000);
      await left;
      expect(fetchMock).toHaveBeenCalledTimes(3);
    } finally {
      vi.useRealTimers();
    }
  });
  it("sends which list an edit was made to, and returns what the server confirms", async () => {
    const fetchMock = vi.fn(async (_path: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    // An old server's answer, or that of one that couldn't confirm the edit.
    expect(await api.favorite("local:a")).toBeUndefined();
    expect(await api.removePlaylistTrack("p", 3)).toBeUndefined();
    fetchMock.mockImplementation(async () => Response.json({ etag: '"new"' }));
    expect(await api.unfavorite("local:a", { base: '"old"', seed: "today", at: 0 })).toEqual({ etag: '"new"' });
    expect(await api.removePlaylistTrack("p", 3, { base: '"old"', track: "a" })).toEqual({ etag: '"new"' });
    // The edit is made, whatever becomes of the rest of the answer.
    fetchMock.mockImplementation(async () => new Response('{"etag', { headers: { "Content-Type": "application/json" } }));
    expect(await api.favorite("local:a", { base: '"old"', seed: "today" })).toBeUndefined();
    expect(fetchMock.mock.calls.map(([path, init]) => `${init?.method} ${path}`)).toEqual([
      "POST /api/tracks/local%3Aa/favorite",
      "DELETE /api/playlists/p/tracks/3",
      "DELETE /api/tracks/local%3Aa/favorite?base=%22old%22&seed=today&at=0",
      "DELETE /api/playlists/p/tracks/3?base=%22old%22&track=a",
      "POST /api/tracks/local%3Aa/favorite?base=%22old%22&seed=today",
    ]);
  });
  it("takes an edit the server accepted as made when the receipt stalls, and no other", async () => {
    vi.useFakeTimers();
    try {
      const stalled = (status: number) => new Response(new ReadableStream({
        start: (body) => body.enqueue(new TextEncoder().encode('{"etag":')),
      }), { status, headers: { "Content-Type": "application/json" } });
      const settle = async () => {
        const outcome = Promise.allSettled([api.removePlaylistTrack("p", 0, { base: '"old"' }), api.favorite("local:a")]);
        await vi.advanceTimersByTimeAsync(30_000);
        return (await outcome).map(({ status }) => status);
      };
      vi.stubGlobal("fetch", vi.fn(async () => stalled(200)));
      expect(await settle()).toEqual(["fulfilled", "fulfilled"]);
      expect(vi.getTimerCount()).toBe(0);
      vi.stubGlobal("fetch", vi.fn(async () => stalled(500)));
      expect(await settle()).toEqual(["rejected", "rejected"]);
      // No answer at all: nothing says the edit was made.
      vi.stubGlobal("fetch", vi.fn((_path: string, init: RequestInit) => new Promise((_, reject) =>
        init.signal!.addEventListener("abort", () => reject(init.signal!.reason)))));
      expect(await settle()).toEqual(["rejected", "rejected"]);
      vi.stubGlobal("fetch", vi.fn(async () => { throw new TypeError("Network request failed"); }));
      expect(await settle()).toEqual(["rejected", "rejected"]);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("playlist list", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("asks which playlists hold a track only when given one", async () => {
    const fetchMock = vi.fn(async (_path: string) => Response.json([]));
    vi.stubGlobal("fetch", fetchMock);
    const controller = new AbortController();
    await api.listPlaylists({ signal: controller.signal });
    await api.listPlaylists({ trackId: "tidal:123" });
    expect(fetchMock.mock.calls.map(([path]) => path)).toEqual([
      "/api/playlists",
      "/api/playlists?track_id=tidal%3A123",
    ]);
  });

  it("passes contains_track through, and leaves it out when the server does", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => Response.json([
      { id: "p1", name: "late night", contains_track: true },
      { id: "p2", name: "gym", contains_track: false },
      { id: "p3", name: "old server" },
    ])));
    const playlists = await api.listPlaylists({ trackId: "t1" });
    expect(playlists.map((playlist) => playlist.contains_track)).toEqual([true, false, undefined]);
  });
});

describe("share link parsing", () => {
  afterEach(() => setBaseUrl(""));

  it("reads the track, window, and signature from a share URL", () => {
    expect(
      parseTrackShareUrl("https://lumen.test/share/track/abc?t=12&d=75&sig=x"),
    ).toEqual({ trackId: "abc", startSec: 12, durationSec: 75, sig: "x" });
    expect(
      parseTrackShareUrl("https://lumen.test/share/track/abc?t=12&sig=x"),
    ).toEqual({ trackId: "abc", startSec: 12, durationSec: undefined, sig: "x" });
  });

  it("rejects unsigned or out-of-range links", () => {
    expect(parseTrackShareUrl("https://lumen.test/share/track/abc?t=12")).toBeNull();
    expect(parseTrackShareUrl("https://lumen.test/share/track/abc?t=1&d=999&sig=x")).toBeNull();
    expect(parseTrackShareUrl("https://lumen.test/share/track/abc?t=-1&sig=x")).toBeNull();
  });

  it("points the video download at the share-signed preview MP4", () => {
    setBaseUrl("https://api.lumen.test/");
    expect(
      trackSharePreviewVideoUrl({ trackId: "abc", startSec: 12, durationSec: 75, sig: "x+y" }),
    ).toBe("https://api.lumen.test/api/public/preview-videos/abc.mp4?t=12&d=75&sig=x%2By");
    expect(
      trackSharePreviewVideoUrl({ trackId: "abc", startSec: 12, sig: "x" }),
    ).toBe("https://api.lumen.test/api/public/preview-videos/abc.mp4?t=12&sig=x");
  });
});

describe("API unauthorized handling", () => {
  afterEach(() => {
    setUnauthorizedHandler(null);
    setBaseUrl("");
    vi.unstubAllGlobals();
  });

  it("lets the auth refresh own unauthorized /me responses", async () => {
    const onUnauthorized = vi.fn();
    const fetchMock = vi.fn(async () =>
      new Response("unauthorized", { status: 401 }),
    );
    setUnauthorizedHandler(onUnauthorized);
    vi.stubGlobal("fetch", fetchMock);

    await expect(api.me()).rejects.toMatchObject({ status: 401 });

    expect(onUnauthorized).not.toHaveBeenCalled();
    expect(fetchMock).toHaveBeenCalledWith(
      "/api/auth/me",
      expect.objectContaining({ credentials: "include" }),
    );
  });

  it("still reports unauthorized responses from other endpoints", async () => {
    const onUnauthorized = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("unauthorized", { status: 401 })),
    );
    setUnauthorizedHandler(onUnauthorized);

    await expect(api.listInvites()).rejects.toMatchObject({ status: 401 });

    expect(onUnauthorized).toHaveBeenCalledOnce();
  });

  it("keeps the session when a password change rejects the current password", async () => {
    const onUnauthorized = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("invalid credentials\n", { status: 401 })),
    );
    setUnauthorizedHandler(onUnauthorized);

    await expect(api.resetPassword("wrong", "new-password")).rejects.toMatchObject({
      status: 401,
      message: "invalid credentials",
    });

    expect(onUnauthorized).not.toHaveBeenCalled();
  });

  it("signs out when a password change finds no session", async () => {
    const onUnauthorized = vi.fn();
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("unauthorized\n", { status: 401 })),
    );
    setUnauthorizedHandler(onUnauthorized);

    await expect(api.resetPassword("current", "new-password")).rejects.toMatchObject({ status: 401 });

    expect(onUnauthorized).toHaveBeenCalledOnce();
  });
});

describe("cover URL resolution", () => {
  afterEach(() => {
    setBaseUrl("");
  });

  it("makes backend proxy paths absolute for native image loaders", () => {
    setBaseUrl("https://music.example/");

    expect(resolveCoverUrl("/api/covers/remote?url=tidal")).toBe(
      "https://music.example/api/covers/remote?url=tidal",
    );
  });

  it("preserves absolute upstream artwork URLs", () => {
    setBaseUrl("https://music.example");

    expect(resolveCoverUrl("https://resources.tidal.com/cover.jpg")).toBe(
      "https://resources.tidal.com/cover.jpg",
    );
  });

  it("uses one URL for every size TIDAL answers with the linked 640px cover", () => {
    const remote = (file: string) =>
      `/api/covers/remote?url=${encodeURIComponent(`https://resources.tidal.com/images/a/b/${file}`)}`;
    const cover = remote("640x640.jpg");
    expect([undefined, 128, 256, 384, 512].map((size) => resolveCoverUrl(cover, size)))
      .toEqual(Array(5).fill(cover));
    // 80px, 1280px and artist pictures (750px) are other files.
    expect([64, 768, 1024].map((size) => resolveCoverUrl(cover, size)))
      .toEqual([64, 768, 1024].map((size) => `${cover}&size=${size}`));
    expect(resolveCoverUrl(remote("750x750.jpg"), 384)).toBe(`${remote("750x750.jpg")}&size=384`);
  });
});

describe("track file URLs", () => {
  afterEach(() => setBaseUrl(""));

  it("asks for a tagged download for every track", () => {
    setBaseUrl("https://music.example");
    expect(downloadStreamUrl("0b2f6c3e-0000-4000-8000-000000000000")).toBe(
      "https://music.example/api/tracks/0b2f6c3e-0000-4000-8000-000000000000/stream?download=1",
    );
    expect(downloadStreamUrl("tidal:123")).toBe(
      "https://music.example/api/tracks/tidal%3A123/stream?download=1",
    );
  });

  it("asks for an untagged download to keep offline", () => {
    setBaseUrl("https://music.example");
    // Not a plain stream: a library id can be a TIDAL track, which plays from
    // an HLS playlist.
    for (const id of ["0b2f6c3e-0000-4000-8000-000000000000", "tidal:123"]) {
      expect(offlineStreamUrl(id)).toBe(downloadStreamUrl(id).replace("download=1", "download=raw"));
    }
  });

  it("probes a local track's stored file, not a download", () => {
    setBaseUrl("https://music.example");
    expect(probeStreamUrl("0b2f6c3e-0000-4000-8000-000000000000")).toBe(
      "https://music.example/api/tracks/0b2f6c3e-0000-4000-8000-000000000000/stream",
    );
    expect(probeStreamUrl("tidal:123")).toBe(
      "https://music.example/api/tracks/tidal%3A123/stream?download=1",
    );
  });
});

describe("TIDAL account management", () => {
  afterEach(() => {
    vi.useRealTimers();
    setBaseUrl("");
    vi.unstubAllGlobals();
  });

  it("starts and polls an encoded device-auth flow", async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        Response.json(
          {
            flow_id: "flow/with/slashes",
            verification_url: "https://link.tidal.com/example",
            expires_at: "2026-08-13T12:00:00Z",
          },
          { status: 201 },
        ),
      )
      .mockResolvedValueOnce(Response.json({ state: "expired" }));
    vi.stubGlobal("fetch", fetchMock);

    const flow = await api.startTidalAuth();
    await expect(api.waitForTidalAuthorization(flow.flow_id)).resolves.toEqual({
      state: "expired",
    });

    expect(fetchMock).toHaveBeenNthCalledWith(
      1,
      "/api/admin/tidal/auth",
      expect.objectContaining({ method: "POST", credentials: "include" }),
    );
    expect(fetchMock).toHaveBeenNthCalledWith(
      2,
      "/api/admin/tidal/auth/flow%2Fwith%2Fslashes",
      expect.objectContaining({ credentials: "include" }),
    );
  });

  it("removes an encoded account id", async () => {
    const fetchMock = vi.fn(async () => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);

    await api.removeTidalAccount("account/id");

    expect(fetchMock).toHaveBeenCalledWith(
      "/api/admin/tidal/accounts/account%2Fid",
      expect.objectContaining({ method: "DELETE", credentials: "include" }),
    );
  });

  it("waits until device authorization leaves the pending state", async () => {
    vi.useFakeTimers();
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(Response.json({ state: "pending" }))
      .mockResolvedValueOnce(
        Response.json({
          state: "linked",
          account: { id: "account-1", user_id: "42", removable: true },
        }),
      );
    vi.stubGlobal("fetch", fetchMock);

    const resultPromise = api.waitForTidalAuthorization("flow-1", {
      intervalMs: 500,
    });
    await vi.advanceTimersByTimeAsync(500);

    await expect(resultPromise).resolves.toMatchObject({
      state: "linked",
      account: { user_id: "42" },
    });
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });
});

describe("request deadlines", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  const hangingFetch = () =>
    vi.fn(
      (_url: string, init: RequestInit) =>
        new Promise<Response>((_resolve, reject) => {
          init.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
        }),
    );

  async function expectAbortAfter(request: Promise<unknown>, deadlineMs: number) {
    const rejected = vi.fn();
    request.catch(rejected);
    await vi.advanceTimersByTimeAsync(deadlineMs - 1);
    expect(rejected).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(1);
    expect(rejected).toHaveBeenCalledWith(expect.objectContaining({ name: "AbortError" }));
  }

  it("allows 15s beyond the server's five-minute folder walk", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", hangingFetch());
    await expectAbortAfter(api.musicRootUsage(), 315_000);
  });

  it("allows time to verify copies only when removing a folder with its tracks", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", hangingFetch());
    await expectAbortAfter(api.deleteMusicRoot("root"), 2 * 60 * 60_000 + 15_000);
    await expectAbortAfter(api.deleteMusicRoot("root", { purge: false }), 30_000);
  });

  it("still aborts ordinary requests at 30s", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", hangingFetch());
    await expectAbortAfter(api.listMusicRoots(), 30_000);
  });

  // Headers arrive at once; the body never does, and a manually built
  // Response ignores the request's signal.
  const stalledBody = (headers: Record<string, string> = { "Content-Type": "application/json" }) =>
    vi.fn(async () => new Response(new ReadableStream({ start() {} }), { headers }));

  it("keeps the deadline while a JSON body is read", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", stalledBody());
    await expectAbortAfter(api.listMusicRoots(), 30_000);
  });

  it("aborts a stalled body when the caller cancels", async () => {
    vi.stubGlobal("fetch", stalledBody({ "Content-Type": "application/json", ETag: '"v1"' }));
    const page = new AbortController();
    const pending = api.listAlbumsPage({ signal: page.signal });
    const playlist = new AbortController();
    const tracks = api.listPlaylistTracksIfChanged("p1", undefined, { signal: playlist.signal });
    await Promise.resolve();
    page.abort();
    playlist.abort();
    await expect(pending).rejects.toMatchObject({ name: "AbortError" });
    await expect(tracks).rejects.toMatchObject({ name: "AbortError" });
  });

  it("reads the Replay image under the deadline", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("fetch", stalledBody({ "Content-Type": "image/png" }));
    await expectAbortAfter(api.getReplayImage(), 60_000);
  });

  it("returns the Replay image bytes", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response(new Uint8Array([1, 2, 3]), { headers: { "Content-Type": "image/png" } })));
    expect(new Uint8Array(await api.getReplayImage())).toEqual(new Uint8Array([1, 2, 3]));
  });
});

describe("offline mode", () => {
  afterEach(() => {
    setOfflineCheck(null);
    vi.unstubAllGlobals();
  });

  it("blocks direct library calls, preserves explicit account actions and checks again on reconnect", async () => {
    const send = vi.fn(async () => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", send);
    let offline = true;
    setOfflineCheck(() => offline);
    await expect(api.favorite("a")).rejects.toMatchObject({ status: 0 });
    expect(send).not.toHaveBeenCalled();
    await api.logout();
    offline = false;
    await api.favorite("a");
    expect(send).toHaveBeenCalledTimes(2);
  });
});

describe("requests held for an unconfirmed session", () => {
  let release: (confirmed: boolean) => void;
  const send = vi.fn(async (_path: RequestInfo | URL) => Response.json({}));
  beforeEach(() => {
    send.mockClear();
    vi.stubGlobal("fetch", send);
    release = holdRequests();
  });
  afterEach(() => {
    release(true);
    setOfflineCheck(null);
    setFormFetch(null);
    vi.unstubAllGlobals();
  });

  it("sends reads, writes and uploads only once released, and auth's own at once", async () => {
    setFormFetch(send);
    const held = Promise.all([
      api.getTrack("a"),
      api.favorite("a"),
      api.removeAlbumCover("a"),
      api.uploadMusic([], "personal"),
    ]);
    await api.me();
    await api.logout();
    expect(send.mock.calls.map(([path]) => path)).toEqual(["/api/auth/me", "/api/auth/logout"]);
    release(true);
    await held;
    expect(send).toHaveBeenCalledTimes(6);
    await api.favorite("b");
    expect(send).toHaveBeenCalledTimes(7);
  });

  it("drops what the previous user asked for when the user changes", async () => {
    const held = api.favorite("a");
    advanceAuthGeneration();
    release(true);
    await expect(held).rejects.toMatchObject({ name: "AbortError" });
    expect(send).not.toHaveBeenCalled();
  });

  it("doesn't ask for favorites by pages once their user is gone", async () => {
    const held = api.listFavoritesIfChanged('"all"');
    advanceAuthGeneration();
    release(true);
    await expect(held).rejects.toMatchObject({ name: "AbortError" });
    expect(send).not.toHaveBeenCalled();
  });

  it("fails held writes, not reads, when released without the server's answer", async () => {
    setFormFetch(send);
    const read = api.getTrack("a");
    const writes = [api.favorite("a"), api.unfavorite("a"), api.uploadMusic([], "personal")]
      .map((write) => expect(write).rejects.toMatchObject({ status: 0, message: "Couldn't reach the server. Try again." }));
    release(false);
    await Promise.all([read, ...writes]);
    expect(send.mock.calls.map(([path]) => path)).toEqual(["/api/tracks/a"]);
    // The user asking again is their call to make, as after any failed check.
    await api.favorite("a");
    expect(send).toHaveBeenCalledTimes(2);
  });

  it("tells work begun before the user changed that its session is over", () => {
    const ended = watchSession();
    release(true);
    expect(ended()).toBe(false);
    advanceAuthGeneration();
    expect(ended()).toBe(true);
    expect(watchSession()()).toBe(false);
  });

  it("still honors a cancelled caller and a switch to offline mode", async () => {
    const caller = new AbortController();
    const cancelled = api.getTrack("a", { signal: caller.signal });
    caller.abort();
    await expect(cancelled).rejects.toMatchObject({ name: "AbortError" });

    const held = api.favorite("a");
    setOfflineCheck(() => true);
    await expect(api.favorite("b")).rejects.toMatchObject({ status: 0 });
    release(true);
    await expect(held).rejects.toMatchObject({ status: 0 });
    expect(send).not.toHaveBeenCalled();
  });
});

describe("form upload fetch", () => {
  afterEach(() => {
    setFormFetch(null);
    vi.unstubAllGlobals();
  });

  it("sends multipart uploads through the form fetch and the rest globally", async () => {
    const globalFetch = vi.fn(async () => Response.json({}));
    const formFetch = vi.fn(async () => Response.json({ id: "a1" }));
    vi.stubGlobal("fetch", globalFetch);
    setFormFetch(formFetch);

    await api.setAlbumCover("a1", { uri: "file:///cover.jpg", name: "cover.jpg", type: "image/jpeg" });
    expect(formFetch).toHaveBeenCalledWith(
      "/api/albums/a1/cover",
      expect.objectContaining({ method: "PUT", body: expect.any(FormData), credentials: "include" }),
    );
    expect(globalFetch).not.toHaveBeenCalled();

    await api.removeAlbumCover("a1");
    expect(globalFetch).toHaveBeenCalledTimes(1);
    expect(formFetch).toHaveBeenCalledTimes(1);
  });

  it("falls back to the caller's message when a failure has no body or status text", async () => {
    setFormFetch(vi.fn(async () => new Response(null, { status: 502 })));

    const err = await api
      .setAlbumCover("a1", { uri: "file:///cover.jpg", name: "cover.jpg", type: "image/jpeg" })
      .catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(errorMessage(err, "Couldn't use that image.")).toBe("Couldn't use that image.");
    expect(errorMessage(new ApiError(413, "too large"), "fallback")).toBe("too large");
  });

  it("gives an album's cover a new URL once its art changes, so caches don't keep the old one", async () => {
    expect(albumCoverUrl("al-cover")).toBe("/api/albums/al-cover/cover");
    setFormFetch(vi.fn(async () => Response.json({ id: "t1", title: "Song", album_id: "al-cover" })));
    await api.setTrackCover("t1", { uri: "file:///c.jpg", name: "c.jpg", type: "image/jpeg" });
    expect(albumCoverUrl("al-cover")).toMatch(/^\/api\/albums\/al-cover\/cover\?v=\d+$/);
    // A version the caller passes still wins.
    expect(albumCoverUrl("al-cover", undefined, 7)).toBe("/api/albums/al-cover/cover?v=7");
  });

  it("carries a rate limit's Retry-After seconds on the error", async () => {
    setFormFetch(vi.fn(async () => new Response("rate limit exceeded", { status: 429, headers: { "Retry-After": "12" } })));
    const err = await api.uploadMusic([], "personal").catch((e: unknown) => e);
    expect(err).toMatchObject({ status: 429, retryAfterSeconds: 12 });

    // An HTTP date isn't seconds; the caller falls back to its own wait.
    setFormFetch(vi.fn(async () => new Response("busy", { status: 503, headers: { "Retry-After": "Wed, 21 Oct 2026 07:28:00 GMT" } })));
    const dated = await api.uploadMusic([], "personal").catch((e: unknown) => e);
    expect(dated).toMatchObject({ status: 503, retryAfterSeconds: undefined });
  });
});

describe("search continuation and library sort", () => {
  afterEach(() => { vi.unstubAllGlobals(); });
  it("continues only the nonexhausted source using its own offset", async () => {
    const fetchMock = vi.fn()
      .mockResolvedValueOnce(Response.json({ tracks: [{ id: "local-1" }, { id: "tidal:1" }], next_offsets: { tidal: 50, local_album: 3 } }))
      .mockResolvedValueOnce(Response.json({ tracks: [{ id: "tidal:2" }], next_offsets: {} }));
    vi.stubGlobal("fetch", fetchMock);
    const first = await api.searchTracks({ q: "song", limit: 50 });
    const second = await api.searchTracks({ q: "song", limit: 50, offset: first.tracks?.length, searchOffsets: first.next_offsets });
    const url = new URL(fetchMock.mock.calls[1][0], "https://test.invalid");
    expect(url.searchParams.get("sources")).toBe("tidal");
    expect(url.searchParams.get("streams")).toBe("tidal");
    expect(url.searchParams.has("local_album_offset")).toBe(false);
    expect(url.searchParams.get("tidal_offset")).toBe("50");
    expect(url.searchParams.has("local_offset")).toBe(false);
    expect(second.next_offsets).toEqual({});
  });
  it("keeps an explicit empty stream list when only non-song cursors remain", async () => {
    const fetchMock = vi.fn().mockResolvedValue(Response.json({ tracks: [] }));
    vi.stubGlobal("fetch", fetchMock);
    await api.searchTracks({ searchOffsets: { tidal_artist: 2 } });
    const url = new URL(fetchMock.mock.calls[0][0], "https://test.invalid");
    expect(url.searchParams.get("streams")).toBe("");
  });
  it("sends the sort choice with every page request", async () => {
    const fetchMock = vi.fn(async () => Response.json([], { headers: { "X-Total-Count": "101" } }));
    vi.stubGlobal("fetch", fetchMock);
    await api.listTracksPage({ limit: 100, offset: 100, sort: "title" });
    expect(fetchMock).toHaveBeenCalledWith("/api/tracks?limit=100&offset=100&sort=title", expect.any(Object));
  });
});


describe("stale unauthorized responses", () => {
  afterEach(() => { setUnauthorizedHandler(null); vi.unstubAllGlobals(); });
  it("does not expire a newer session when an old request returns 401", async () => {
    let resolve!: (response: Response) => void;
    vi.stubGlobal("fetch", vi.fn(() => new Promise<Response>(r => { resolve = r; })));
    const expired = vi.fn();
    setUnauthorizedHandler(expired);
    const request = api.listInvites();
    advanceAuthGeneration();
    resolve(new Response("unauthorized", { status: 401 }));
    await expect(request).rejects.toMatchObject({ status: 401 });
    expect(expired).not.toHaveBeenCalled();
  });
  it("leaves login/logout rejection handling to their own auth transition", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => new Response("unauthorized", { status: 401 })));
    const expired = vi.fn();
    setUnauthorizedHandler(expired);
    await expect(api.login("user", "wrong")).rejects.toMatchObject({ status: 401 });
    await expect(api.logout()).rejects.toMatchObject({ status: 401 });
    expect(expired).not.toHaveBeenCalled();
  });
});
