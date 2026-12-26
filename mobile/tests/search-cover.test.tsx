import React, { type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { expect, it, vi } from "vitest";
import { CoverArt } from "../components/cover-art";

vi.mock("react-native", () => ({
  View: ({ children }: { children: ReactNode }) => <div>{children}</div>,
  PixelRatio: { get: () => 2 },
  StyleSheet: { create: (styles: unknown) => styles },
}));
vi.mock("expo-image", () => ({
  Image: ({ source }: { source: { uri: string } }) => (
    <img src={source.uri} alt="" />
  ),
}));
vi.mock("@music-library/core", async () => {
  const media = await import("@music-library/core/api");
  return { albumArtUrl: media.albumArtUrl, trackArtUrl: media.trackArtUrl, trackListArtUrl: media.trackListArtUrl };
});
vi.mock("../theme/theme", () => ({
  useTheme: () => ({ color: { bgElev2: "black" }, radius: { sm: 4 } }),
}));
const state = vi.hoisted(() => ({ offline: false, revision: 0 }));
vi.mock("../lib/offline-mode", () => ({ useIsOffline: () => state.offline }));
vi.mock("../lib/album-cover-revisions", () => ({ useAlbumCoverRevision: () => state.revision }));
vi.mock("../lib/downloads", () => ({
  downloadStore: { subscribe: () => () => {}, coverUriFor: () => undefined, albumCoverUriFor: (id: string) => id === "downloaded" ? "file:///local.jpg" : undefined },
}));

it("skips a missing thumbnail in the list but lets the player look up a later cover", () => {
  const track = { id: "single", skip_list_cover: true };
  expect(renderToStaticMarkup(<CoverArt track={track} size={40} listRow />)).not.toContain("<img");
  expect(renderToStaticMarkup(<CoverArt track={track} size={40} />)).toContain("/api/tracks/single/cover?size=128");
});

it("renders remote search artwork without a local cover flag", () => {
  const markup = renderToStaticMarkup(
    <CoverArt
      size={40}
      album={{ id: "tidal:42", has_cover: false, cover_url: "/remote-cover" }}
    />,
  );
  expect(markup).toContain('src="/remote-cover"');
  expect(markup).not.toContain("/api/albums/");
});

it("sizes remote artwork from our cover endpoints like library covers", () => {
  const album = renderToStaticMarkup(
    <CoverArt size={40} album={{ id: "tidal:42", cover_url: "/api/covers/remote?u=x" }} />,
  );
  expect(album).toContain('src="/api/covers/remote?u=x&amp;size=128"');
  const track = renderToStaticMarkup(
    <CoverArt size={40} track={{ id: "t1", album_id: "a1", cover_url: "/api/covers/remote?u=y" }} />,
  );
  expect(track).toContain('src="/api/covers/remote?u=y&amp;size=128"');
  const local = renderToStaticMarkup(<CoverArt size={40} album={{ id: "a1", has_cover: true }} />);
  expect(local).toContain('src="/api/albums/a1/cover?size=128"');
});

it("never asks the library for a TIDAL release's art", () => {
  const markup = renderToStaticMarkup(
    <CoverArt size={40} album={{ id: "tidal:42", source: "tidal" }} />,
  );
  expect(markup).not.toContain("<img");
});

it("keeps artwork-free local albums on their placeholder", () => {
  const markup = renderToStaticMarkup(
    <CoverArt size={40} album={{ id: "local", has_cover: false }} />,
  );
  expect(markup).not.toContain("<img");
});

it("uses album revisions for tracks and album tiles", () => {
  state.revision = 42;
  try {
    const album = renderToStaticMarkup(<CoverArt size={60} album={{ id: "a" }} />);
    const track = renderToStaticMarkup(<CoverArt size={55} track={{ id: "t", album_id: "a" }} />);
    expect(album).toContain("size=128&amp;v=42");
    expect(track).toBe(album);
  } finally {
    state.revision = 0;
  }
});

it("uses downloaded album files and withholds remote URLs offline", () => {
  state.offline = true;
  try {
    const local = renderToStaticMarkup(<CoverArt size={40} album={{ id: "downloaded" }} />);
    expect(local).toContain("file:///local.jpg");
    const remote = renderToStaticMarkup(<CoverArt size={40} track={{ id: "t", cover_url: "https://example.test/a" }} />);
    expect(remote).not.toContain("<img");
  } finally {
    state.offline = false;
  }
});

it("shows an edited album cover online and can still use the download offline", () => {
  state.revision = 42;
  try {
    const album = <CoverArt size={60} album={{ id: "downloaded" }} />;
    expect(renderToStaticMarkup(album)).toContain("size=128&amp;v=42");
    state.offline = true;
    expect(renderToStaticMarkup(album)).toContain("file:///local.jpg");
  } finally {
    state.offline = false;
    state.revision = 0;
  }
});
