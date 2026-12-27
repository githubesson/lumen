import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { Album, TrackDetail } from "../src/api";
import { EditAlbumDialog } from "../src/components/edit/EditAlbumDialog";
import { EditTrackDialog } from "../src/components/edit/EditTrackDialog";
import { MoveToAlbumDialog } from "../src/components/edit/MoveToAlbumDialog";

const mock = vi.hoisted(() => ({ listAlbumsPage: vi.fn(), updateAlbum: vi.fn(), getTrack: vi.fn(), updateTrack: vi.fn(), setTrackCover: vi.fn() }));
vi.mock("../../core/src/api", async (original) => ({
  ...(await original<typeof import("../../core/src/api")>()),
  api: mock,
}));

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

// The page shows the cached album first, then swaps in the server's.
const cached: Album = {
  id: "a1", title: "Old title", artist_name: "Old artist", release_year: 2001,
  is_compilation: false, track_count: 3, duration_ms: 1, has_cover: false,
};
const fresh: Album = { ...cached, artist_name: "New artist", release_year: 2002 };

const dialog = (album: Album) => <EditAlbumDialog open album={album} onClose={() => {}} />;

async function openWith(album: Album) {
  const view = render(dialog(album));
  await waitFor(() => expect(screen.getByDisplayValue(album.title)).toBeTruthy());
  return view;
}

it("sends only what was edited when the album refreshes under the open form", async () => {
  mock.updateAlbum.mockResolvedValue({ ...fresh, title: "New title" });
  const { rerender } = await openWith(cached);
  fireEvent.change(screen.getByDisplayValue("Old title"), { target: { value: "New title" } });
  rerender(dialog(fresh));
  await act(async () => {
    fireEvent.submit(screen.getByDisplayValue("New title").closest("form")!);
  });
  expect(mock.updateAlbum).toHaveBeenCalledWith("a1", { title: "New title" });
});

it("shows the refreshed album when nothing has been edited yet", async () => {
  const { rerender } = await openWith(cached);
  rerender(dialog(fresh));
  expect(screen.getByDisplayValue("New artist")).toBeTruthy();
  expect(screen.getByDisplayValue("2002")).toBeTruthy();
});

it("loads the track into the form and sends only the edited fields", async () => {
  const track: TrackDetail = {
    id: "t1", source: "local", title: "Song", album_title: "LP", year: 1999, duration_ms: 1,
    format: "flac", file_size: 1, artists: [{ id: "ar1", name: "Band", role: "primary" }],
    has_cover: false, favorited: false,
  };
  mock.getTrack.mockResolvedValue(track);
  mock.updateTrack.mockResolvedValue({ ...track, genre: "Jazz" });
  const onSaved = vi.fn();
  render(<EditTrackDialog open trackId="t1" onClose={() => {}} onSaved={onSaved} />);
  await waitFor(() => expect(screen.getByDisplayValue("Song")).toBeTruthy());
  expect(screen.getByDisplayValue("Band")).toBeTruthy();

  const genre = screen.getByLabelText("Genre");
  fireEvent.change(genre, { target: { value: "Jazz" } });
  await act(async () => {
    fireEvent.submit(genre.closest("form")!);
  });
  expect(mock.updateTrack).toHaveBeenCalledWith("t1", { genre: "Jazz" });
  expect(onSaved).toHaveBeenCalledWith({ ...track, genre: "Jazz" });
});

it.each([
  { artists: "AC,DC, Guest", expected: { album_artist: "AC,DC" } },
  { artists: "New, Guest", expected: { artists: ["New", "Guest"], album_artist: "New" } },
  { artists: "", expected: { artists: [], album_artist: undefined } },
])("credits the single correctly when adding cover art with artists '$artists'", async ({ artists, expected }) => {
  const track: TrackDetail = {
    id: "t1", source: "local", title: "Song", duration_ms: 1, owned: true,
    format: "flac", file_size: 1, has_cover: false, favorited: false,
    artists: [
      { id: "c", name: "Writer", role: "composer" },
      { id: "ar1", name: "AC,DC", role: "primary" },
      { id: "ar2", name: "Guest", role: "featured" },
    ],
  };
  mock.getTrack.mockResolvedValue(track);
  mock.updateTrack.mockResolvedValue(track);
  mock.setTrackCover.mockResolvedValue(track);
  render(<EditTrackDialog open trackId="t1" onClose={() => {}} />);
  const input = await screen.findByDisplayValue("AC,DC, Guest");
  fireEvent.change(input, { target: { value: artists } });
  fireEvent.change(screen.getByLabelText("Cover art"), { target: { files: [new File(["x"], "cover.png")] } });
  await act(async () => {
    fireEvent.submit(input.closest("form")!);
  });
  expect(mock.updateTrack).toHaveBeenCalledWith("t1", { album_title: "Song", ...expected });
});

it("keeps a retry honest when the details saved but the cover didn't", async () => {
  const track: TrackDetail = {
    id: "t1", source: "local", title: "A", album_title: "LP", duration_ms: 1, owned: true,
    format: "flac", file_size: 1, artists: [{ id: "ar1", name: "Band", role: "primary" }],
    has_cover: false, favorited: false,
  };
  mock.getTrack.mockResolvedValue(track);
  mock.updateTrack.mockImplementation(async (_id: string, patch: { title?: string }) => ({ ...track, ...patch }));
  mock.setTrackCover.mockRejectedValueOnce(new Error("not an image")).mockResolvedValue({ ...track, title: "A" });
  const onSaved = vi.fn();
  const onClose = vi.fn();
  render(<EditTrackDialog open trackId="t1" onClose={onClose} onSaved={onSaved} />);
  await waitFor(() => expect(screen.getByDisplayValue("A")).toBeTruthy());

  fireEvent.change(screen.getByDisplayValue("A"), { target: { value: "B" } });
  fireEvent.change(screen.getByLabelText("Cover art"), { target: { files: [new File(["x"], "bad.png")] } });
  await act(async () => {
    fireEvent.submit(screen.getByDisplayValue("B").closest("form")!);
  });
  // B went in, the cover didn't: the dialog stays, saying so, and the page hears of B.
  expect(screen.getByText(/Details saved, but the cover art wasn't/)).toBeTruthy();
  expect(onSaved).toHaveBeenCalledWith(expect.objectContaining({ title: "B" }));
  expect(onClose).not.toHaveBeenCalled();

  // Back to A with a good image: the title goes back too.
  fireEvent.change(screen.getByDisplayValue("B"), { target: { value: "A" } });
  fireEvent.change(screen.getByLabelText("Cover art"), { target: { files: [new File(["x"], "good.png")] } });
  await act(async () => {
    fireEvent.submit(screen.getByDisplayValue("A").closest("form")!);
  });
  expect(mock.updateTrack).toHaveBeenLastCalledWith("t1", { title: "A" });
  expect(onClose).toHaveBeenCalled();
});

it("distinguishes a failed album search from an empty result and clears the failure on retry", async () => {
  mock.listAlbumsPage.mockRejectedValueOnce(new Error()).mockResolvedValueOnce({ items: [fresh] })
    .mockResolvedValueOnce({ items: [] });
  render(<MoveToAlbumDialog open track={{ id: "t1", title: "Song", duration_ms: 1 }} onClose={vi.fn()} />);
  await screen.findByRole("alert");
  expect(screen.queryByText("No albums match.")).toBeNull();
  const search = screen.getByRole("searchbox", { name: "Search albums" });
  fireEvent.change(search, { target: { value: "Old" } });
  await screen.findByText(fresh.title);
  expect(screen.queryByRole("alert")).toBeNull();
  fireEvent.change(search, { target: { value: "Other" } });
  await screen.findByText("No albums match.");
});
