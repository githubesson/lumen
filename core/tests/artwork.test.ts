import { afterEach, describe, expect, it } from "vitest";
import {
  albumArtUrl,
  albumCoverUrl,
  artistImageUrl,
  setBaseUrl,
  trackArtUrl,
  trackListArtUrl,
} from "../src/api";

afterEach(() => setBaseUrl(""));

describe("albumCoverUrl", () => {
  it("adds a size and a cache-busting version as query parameters", () => {
    expect(albumCoverUrl("a1")).toBe("/api/albums/a1/cover");
    expect(albumCoverUrl("a1", 300)).toBe("/api/albums/a1/cover?size=384");
    expect(albumCoverUrl("a1", undefined, 1700)).toBe("/api/albums/a1/cover?v=1700");
    expect(albumCoverUrl("a1", 299.6, 1700)).toBe("/api/albums/a1/cover?size=384&v=1700");
  });

  it("leaves off a zero version or a bad size", () => {
    expect(albumCoverUrl("a1", 0, 0)).toBe("/api/albums/a1/cover");
    expect(albumCoverUrl("a1", Number.NaN, "")).toBe("/api/albums/a1/cover");
  });

  it("is absolute on mobile", () => {
    setBaseUrl("https://music.example");
    expect(albumCoverUrl("a 1", 64)).toBe("https://music.example/api/albums/a%201/cover?size=64");
  });
});

describe("albumArtUrl", () => {
  it("prefers a remote cover, sized when it's one of ours", () => {
    expect(albumArtUrl({ id: "t1", has_cover: false, cover_url: "/api/tidal/cover?url=x" }, 320)).toBe(
      "/api/tidal/cover?url=x&size=384",
    );
    expect(albumArtUrl({ id: "a1", has_cover: false, cover_url: "/api/covers/remote?u=x" }, 64)).toBe(
      "/api/covers/remote?u=x&size=64",
    );
    expect(albumArtUrl({ id: "a1", cover_url: "https://cdn.example/c.jpg" }, 64)).toBe(
      "https://cdn.example/c.jpg",
    );
  });

  it("tries the library cover unless the payload says there is none", () => {
    expect(albumArtUrl({ id: "a1", has_cover: true }, 64)).toBe("/api/albums/a1/cover?size=64");
    // Releases built from track rows don't know: try it.
    expect(albumArtUrl({ id: "a1" }, 64)).toBe("/api/albums/a1/cover?size=64");
    expect(albumArtUrl({ id: "a1", has_cover: false }, 64)).toBeNull();
  });

  it("never asks the library for a TIDAL release's cover", () => {
    expect(albumArtUrl({ id: "tidal:9", source: "tidal" })).toBeNull();
    expect(albumArtUrl({ id: "9", source: "tidal", cover_url: "/api/covers/remote?u=y" })).toBe(
      "/api/covers/remote?u=y",
    );
  });

  it("passes a version through to the library cover only", () => {
    expect(albumArtUrl({ id: "a1", has_cover: true }, undefined, 5)).toBe("/api/albums/a1/cover?v=5");
  });
});

describe("trackListArtUrl", () => {
  it("only skips the listing's lookup, even when playback keeps the same row", () => {
    const row = { id: "t1", skip_list_cover: true };
    expect(trackListArtUrl(row, 64)).toBeNull();
    expect(trackArtUrl(row, 64)).toBe("/api/tracks/t1/cover?size=64");
    expect(trackListArtUrl({ ...row, album_id: "a1" }, 64, 42)).toBe("/api/albums/a1/cover?size=64&v=42");
    expect(trackListArtUrl({ ...row, cover_url: "/remote.jpg" })).toBe("/remote.jpg");
    expect(trackListArtUrl({ ...row, has_cover: true })).toBe("/api/tracks/t1/cover");
    expect(trackListArtUrl({ id: "t1", has_cover: false })).toBeNull();
  });
});

describe("trackArtUrl", () => {
  it("skips a track that says it has no art", () => {
    expect(trackArtUrl({ id: "t1", album_id: "a1", has_cover: false })).toBeNull();
    expect(trackArtUrl({ id: "t1", album_id: "a1" }, 64)).toBe("/api/albums/a1/cover?size=64");
    expect(trackArtUrl({ id: "t1" }, 64)).toBe("/api/tracks/t1/cover?size=64");
  });

  it("uses a remote cover even when has_cover is false", () => {
    expect(trackArtUrl({ id: "t1", has_cover: false, cover_url: "/api/covers/remote?u=z" })).toBe(
      "/api/covers/remote?u=z",
    );
  });
});

describe("artistImageUrl", () => {
  it("prefers the artist's own picture", () => {
    expect(artistImageUrl({ cover_url: "/api/covers/remote?u=a" }, [{ id: "t1" }], 128)).toBe(
      "/api/covers/remote?u=a&size=128",
    );
  });

  it("borrows the first track cover that may exist", () => {
    expect(
      artistImageUrl(null, [{ id: "t1", has_cover: false }, { id: "t2", album_id: "a2" }], 128),
    ).toBe("/api/albums/a2/cover?size=128");
    expect(artistImageUrl({}, [{ id: "t1", album_id: "a1" }])).toBe("/api/albums/a1/cover");
  });

  it("has nothing for an artist with no picture or tracks with art", () => {
    expect(artistImageUrl(undefined, [])).toBeNull();
    expect(artistImageUrl({ cover_url: "" }, [{ id: "t1", has_cover: false }])).toBeNull();
  });
});

it("shares thumbnail URLs across nearby row, queue and hero sizes", () => {
  for (const [pixels, bucket] of [[108, 128], [120, 128], [132, 256], [252, 256], [723, 768], [747, 768], [2000, 1024]]) {
    expect(trackArtUrl({ id: "t", album_id: "a" }, pixels, 123)).toBe(
      `/api/albums/a/cover?size=${bucket}&v=123`,
    );
  }
  for (const cover_url of [
    "/api/covers/remote?sig=abc&size=100",
    "/api/public/covers/album/1?sig=abc",
    "/api/other/resource?size=120",
    "https://cdn.example/cover?size=120",
  ]) {
    expect(trackArtUrl({ id: "t", cover_url }, 132)).toBe(cover_url);
  }
});
