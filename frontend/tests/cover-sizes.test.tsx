import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { PlaylistTrackEntry, TrackListItem } from "../src/api";
import ListPageHeader from "../src/components/ListPageHeader";
import LyricsSidebar from "../src/components/LyricsSidebar";
import NowPlaying from "../src/components/player/NowPlaying";
import AddTracksDialog from "../src/pages/playlist/AddTracksDialog";
import PlaylistTracksPanel from "../src/pages/playlist/PlaylistTracksPanel";

// A cover requested without a size is the stored original, up to 1024px. Small
// art has to ask for a thumbnail, or a page of rows downloads megabytes.

const track: TrackListItem = {
  id: "t1", album_id: "a1", title: "Song", album_title: "Album", duration_ms: 1000,
};
const mock = vi.hoisted(() => ({ canSetMiniPlayer: vi.fn(() => false), listTracks: vi.fn() }));
vi.mock("../../core/src/api", async (original) => ({
  ...(await original<typeof import("../../core/src/api")>()),
  api: { listTracks: mock.listTracks },
}));
vi.mock("../src/context/Player", () => ({
  usePlayer: () => ({ current: track, isPlaying: false }),
  usePlayerTime: () => ({ currentTime: 0, duration: 1 }),
}));
vi.mock("../src/context/LyricsPanel", () => ({
  useLyricsPanel: () => ({ open: true, setOpen: vi.fn() }),
}));
vi.mock("../src/lib/useTrackLyrics", () => ({ useTrackLyrics: () => ({}), lyricsDurationSeconds: () => 1 }));
vi.mock("../src/components/PlayerLyricsLine", () => ({ default: () => null }));
vi.mock("../src/lib/useTrackContextMenu", async (original) => ({
  ...(await original<typeof import("../src/lib/useTrackContextMenu")>()),
  useTrackContextMenu: () => ({ bind: vi.fn(), menu: null }),
}));
vi.mock("../src/lib/platform", async (original) => ({
  ...(await original<typeof import("../src/lib/platform")>()),
  canSetMiniPlayer: mock.canSetMiniPlayer,
}));

afterEach(() => {
  cleanup();
  mock.canSetMiniPlayer.mockReturnValue(false);
});

const sources = () => [...document.querySelectorAll("img")].map((img) => img.getAttribute("src"));

it("asks for row thumbnails in a playlist", () => {
  const entries = Array.from({ length: 40 }, (_, position): PlaylistTrackEntry => ({
    position, track_id: `t${position}`, album_id: position % 2 ? `a${position}` : undefined,
    title: `Song ${position}`, duration_ms: 1000, added_at: "2026-01-01T00:00:00Z",
  }));
  render(
    <PlaylistTracksPanel
      tracks={entries} totalCount={entries.length} searchActive={false} searchQuery=""
      queue={[]} queueById={new Map()} canEdit={false} showAddedBy={false}
      onRemove={vi.fn()} onPlay={vi.fn()} onToggleFav={vi.fn()} isFav={() => false}
    />,
  );
  const covers = sources();
  expect(covers.length).toBeGreaterThan(10);
  expect(covers.filter((src) => !src?.endsWith("/cover?size=64"))).toEqual([]);
});

it("asks for row thumbnails, as they scroll into view, in the add tracks dialog", async () => {
  mock.listTracks.mockResolvedValue([track]);
  render(<AddTracksDialog open playlistId="p1" existingIds={new Set()} onClose={vi.fn()} onAdded={vi.fn()} />);
  await screen.findByText("Song");
  expect(sources()).toEqual(["/api/albums/a1/cover?size=64"]);
  expect(document.querySelector("img")?.getAttribute("loading")).toBe("lazy");
});

it("asks for a thumbnail in the player bar, large enough for the desktop mini player", () => {
  const view = render(<NowPlaying track={track} title="Song" artist="Artist" />);
  expect(sources()).toEqual(["/api/albums/a1/cover?size=128"]);
  view.unmount();
  mock.canSetMiniPlayer.mockReturnValue(true);
  render(<NowPlaying track={track} title="Song" artist="Artist" />);
  expect(sources()).toEqual(["/api/albums/a1/cover?size=384"]);
});

it("asks for a thumbnail in the lyrics panel", () => {
  render(<LyricsSidebar />);
  expect(sources()).toEqual(["/api/albums/a1/cover?size=128"]);
});

it("shares one file of a TIDAL cover between the player bar and larger art", () => {
  const cover_url = "/api/covers/remote?url=https%3A%2F%2Fresources.tidal.com%2Fimages%2Fa%2F640x640.jpg";
  mock.canSetMiniPlayer.mockReturnValue(true);
  render(<NowPlaying track={{ ...track, cover_url }} title="Song" artist="Artist" />);
  expect(sources()).toEqual([cover_url]);
});

it("asks for the header's size on list pages", () => {
  render(<ListPageHeader kind="Playlist" title="Favorites" heroTrack={track} />);
  expect(document.querySelector<HTMLElement>(".detail-art")?.style.backgroundImage)
    .toBe('url("/api/albums/a1/cover?size=512")');
});
