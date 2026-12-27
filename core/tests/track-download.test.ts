import { afterEach, describe, expect, it, vi } from "vitest";
import { api, setUnauthorizedHandler, type TrackDetail, type TrackListItem } from "../src/api";
import { downloadFilename, extensionFromStream, prepareTrackDownload } from "../src/audio-format";

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  setUnauthorizedHandler(null);
});

const track: TrackListItem = { id: "t1", title: "Row Title", artist: "Row Artist", duration_ms: 1 };

function detail(overrides: Partial<TrackDetail> = {}): TrackDetail {
  return {
    id: "t1",
    source: "local",
    title: "Song",
    duration_ms: 1,
    format: "FLAC",
    file_size: 1,
    artists: [
      { id: "a", name: "A", role: "primary" },
      { id: "b", name: "B", role: "featured" },
    ],
    has_cover: true,
    favorited: false,
    ...overrides,
  };
}

it("preserves complete Unicode characters and space for the file extension", () => {
  for (const title of ["音".repeat(90), "a" + "🎵".repeat(99)]) {
    const name = downloadFilename({ ...track, artist: undefined, title }, null, "mp3");
    expect(new TextEncoder().encode(name).length).toBeLessThanOrEqual(255);
    expect(name.endsWith(".mp3")).toBe(true);
    expect(title.startsWith(name.slice(0, -4))).toBe(true);
    expect(name).not.toMatch(/[\uD800-\uDFFF]/u);
  }
  expect(downloadFilename({ ...track, artist: undefined, title: "... " }, null, "mp3")).toBe("track.mp3");
});

describe("downloadFilename", () => {
  it("falls back to the row's artist when no detail is loaded", () => {
    expect(downloadFilename(track, null, "mp3")).toBe("Row Artist - Row Title.mp3");
  });

  it("prefers the detail's credited artist list and title", () => {
    expect(downloadFilename(track, detail(), "flac")).toBe("A, B - Song.flac");
  });

  it("does not double-append an extension", () => {
    const row = { ...track, artist: undefined, title: "Song.mp3" };
    expect(downloadFilename(row, null, "mp3")).toBe("Song.mp3");
  });

  it("never produces an empty name", () => {
    expect(downloadFilename({ ...track, artist: undefined, title: "" }, null)).toBe("track");
  });
});

describe("prepareTrackDownload", () => {
  it("names the file from the detail and its stored format", async () => {
    vi.spyOn(api, "getTrack").mockResolvedValue(detail());
    const fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
    await expect(prepareTrackDownload(track)).resolves.toMatchObject({
      ext: "flac",
      filename: "A, B - Song.flac",
    });
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("asks the stream for an unrecognized format", async () => {
    vi.spyOn(api, "getTrack").mockResolvedValue(detail({ format: "weird" }));
    vi.stubGlobal(
      "fetch",
      vi.fn().mockResolvedValue(new Response(null, { headers: { "content-type": "audio/mpeg" } })),
    );
    await expect(prepareTrackDownload(track)).resolves.toMatchObject({
      ext: "mp3",
      filename: "A, B - Song.mp3",
    });
  });

  it("still names the file from the row when the detail read fails", async () => {
    vi.spyOn(api, "getTrack").mockRejectedValue(new Error("offline"));
    vi.stubGlobal("fetch", vi.fn().mockRejectedValue(new Error("offline")));
    await expect(prepareTrackDownload(track)).resolves.toEqual({
      detail: null,
      ext: undefined,
      filename: "Row Artist - Row Title",
    });
  });
});

describe("extensionFromStream", () => {
  it("gives up on a stalled HEAD at the request deadline and tries a range", async () => {
    vi.useFakeTimers();
    const fetchMock = vi.fn((_url: string, init: RequestInit) =>
      init.method === "HEAD"
        ? new Promise<Response>((_resolve, reject) => {
            init.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
          })
        : Promise.resolve(new Response("x", { status: 206, headers: { "content-type": "audio/flac" } })),
    );
    vi.stubGlobal("fetch", fetchMock);
    const ext = extensionFromStream("t1");
    await vi.advanceTimersByTimeAsync(29_999);
    expect(fetchMock).toHaveBeenCalledExactlyOnceWith(
      "/api/tracks/t1/stream",
      expect.objectContaining({ method: "HEAD", credentials: "include" }),
    );
    const head = fetchMock.mock.calls[0][1].signal;
    expect(head?.aborted).toBe(false);
    await vi.advanceTimersByTimeAsync(1);
    expect(head?.aborted).toBe(true);
    expect(fetchMock).toHaveBeenCalledTimes(2);
    await expect(ext).resolves.toBe("flac");
    expect(fetchMock).toHaveBeenLastCalledWith(
      "/api/tracks/t1/stream",
      expect.objectContaining({ credentials: "include", headers: expect.objectContaining({ Range: "bytes=0-0" }) }),
    );
  });

  it("does not sign the user out when the probe is refused", async () => {
    const unauthorized = vi.fn();
    setUnauthorizedHandler(unauthorized);
    vi.stubGlobal("fetch", vi.fn(async () => new Response("", { status: 401 })));
    await expect(extensionFromStream("t1")).resolves.toBeUndefined();
    expect(unauthorized).not.toHaveBeenCalled();
  });
});
