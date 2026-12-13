import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import PlaylistImport from "../src/pages/PlaylistImport";

const api = vi.hoisted(() => ({
  startPlaylistImport: vi.fn(),
  playlistImportStatus: vi.fn(),
  cancelPlaylistImport: vi.fn(),
  savePlaylistImport: vi.fn(),
  search: vi.fn(),
}));
vi.mock("../../core/src/api", async (original) => ({
  ...(await original<typeof import("../../core/src/api")>()),
  api,
}));
const reload = vi.hoisted(() => vi.fn());
vi.mock("../src/context/Playlists", () => ({ usePlaylists: () => ({ reload }) }));

const link = "https://music.apple.com/gb/playlist/pl.test";
const working = { id: "job", state: "working", done: 0, total: 0 };
const local = { id: "local:one", title: "Fade", artist: "Ember", album: "Night", duration_ms: 90000 };
const ambiguous = { ...local, id: "tidal:1" };
const ready = {
  ...working, state: "ready",
  preview: { name: "Original", rows: [
    { ...local, match: local },
    { ...local, match: ambiguous, review: true },
    { ...local, match: local },
    { ...local, title: "Outro" },
  ] },
};

beforeEach(() => {
  vi.useFakeTimers();
  api.startPlaylistImport.mockResolvedValue(working);
  api.playlistImportStatus.mockResolvedValue(ready);
  api.cancelPlaylistImport.mockResolvedValue(undefined);
  render(<MemoryRouter><PlaylistImport /></MemoryRouter>);
  fireEvent.change(screen.getByLabelText("Playlist link"), { target: { value: link } });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.resetAllMocks();
});

const click = (name: string) => fireEvent.click(screen.getByRole("button", { name }));
async function preview() {
  await act(async () => { click("Preview playlist"); });
  await act(async () => { await vi.advanceTimersByTimeAsync(750); });
}

it("keeps duplicate positions, leaves uncertain tracks out and saves the user's choices", async () => {
  await preview();
  expect(api.startPlaylistImport).toHaveBeenCalledWith(link, false);
  expect(screen.getByText("2 in library · 0 on TIDAL · 2 skipped")).toBeTruthy();
  click("Include");
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "  Overcast  " } });
  api.savePlaylistImport.mockRejectedValueOnce(new Error()).mockResolvedValueOnce({ id: "created" });
  await act(async () => { click("Import 3 tracks"); });
  expect(screen.getByRole("alert").textContent).toContain("Could not save");
  await act(async () => { click("Import 3 tracks"); });
  expect(api.savePlaylistImport).toHaveBeenCalledWith("job", "Overcast", ["local:one", "tidal:1", "local:one"]);
  expect(reload).toHaveBeenCalledOnce();
});

it("cancels a late job when the listener leaves before the POST finishes", async () => {
  let finish!: (job: typeof working) => void;
  api.startPlaylistImport.mockReturnValue(new Promise((resolve) => { finish = resolve; }));
  click("Preview playlist");
  click("Cancel");
  await act(async () => { finish(working); });
  expect(api.cancelPlaylistImport).toHaveBeenCalledWith("job");
  expect(api.playlistImportStatus).not.toHaveBeenCalled();
});

it("keeps public link errors visible and lets the user retry", async () => {
  api.playlistImportStatus.mockResolvedValueOnce({ ...working, state: "failed", error: "Check that it’s public." });
  await preview();
  expect(screen.getByRole("alert").textContent).toContain("Check that it’s public.");
  expect((screen.getByLabelText("Playlist link") as HTMLInputElement).value).toBe(link);
  expect(api.savePlaylistImport).not.toHaveBeenCalled();
});

it("respects the TIDAL opt-in during manual search", async () => {
  await preview();
  click("Find track");
  api.search.mockResolvedValue({ tracks: [{ ...local, id: "local:two" }] });
  await act(async () => { click("Search"); });
  expect(api.search).toHaveBeenCalledWith(expect.objectContaining({ q: "Outro", sources: ["local"] }));
  click("Use track");
  api.savePlaylistImport.mockResolvedValue({ id: "created" });
  await act(async () => { click("Import 3 tracks"); });
  expect(api.savePlaylistImport).toHaveBeenCalledWith("job", "Original", ["local:one", "local:one", "local:two"]);
});
