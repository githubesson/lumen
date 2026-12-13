import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import PlaylistImport from "../src/pages/PlaylistImport";
import { ApiError } from "../src/api";

const api = vi.hoisted(() => ({
  startPlaylistImport: vi.fn(),
  playlistImportStatus: vi.fn(),
  cancelPlaylistImport: vi.fn(),
  keepPlaylistImportAlive: vi.fn(),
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
  expect(api.savePlaylistImport).toHaveBeenCalledWith("job", "Overcast", ["local:one", "tidal:1", "local:one"], [1, 2, 3]);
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

it("retries status checks without discarding the preview or sharing the link again", async () => {
  api.playlistImportStatus.mockRejectedValue(new ApiError(504, "timeout"));
  await preview();
  for (const delay of [1500, 3000]) {
    await act(async () => { await vi.advanceTimersByTimeAsync(delay); });
  }
  api.playlistImportStatus.mockResolvedValue(ready);
  click("Check again");
  await act(async () => { await vi.advanceTimersByTimeAsync(750); });
  expect(screen.getByText("2 in library · 0 on TIDAL · 2 skipped")).toBeTruthy();
  expect(api.startPlaylistImport).toHaveBeenCalledOnce();
  expect(api.cancelPlaylistImport).not.toHaveBeenCalled();
});

it("keeps polling after an outage without needing a manual retry", async () => {
  api.playlistImportStatus.mockRejectedValue(new ApiError(504, "timeout"));
  await preview();
  for (const delay of [1500, 3000, 15_000]) {
    await act(async () => { await vi.advanceTimersByTimeAsync(delay); });
  }
  expect(screen.getByRole("alert").textContent).toContain("Retrying automatically");
  api.playlistImportStatus.mockResolvedValue(ready);
  await act(async () => { await vi.advanceTimersByTimeAsync(15_000); });
  expect(screen.queryByRole("alert")).toBeNull();
  expect(screen.getByText("2 in library · 0 on TIDAL · 2 skipped")).toBeTruthy();
  expect(api.startPlaylistImport).toHaveBeenCalledOnce();
  expect(api.playlistImportStatus).toHaveBeenCalledTimes(5);
});

it("allows a new preview when the job has expired", async () => {
  api.playlistImportStatus.mockRejectedValueOnce(new ApiError(404, "Preview expired."));
  await preview();
  expect(screen.getByRole("alert").textContent).toContain("Preview expired.");
  expect(api.cancelPlaylistImport).not.toHaveBeenCalled();
  await preview();
  expect(screen.getByText("2 in library · 0 on TIDAL · 2 skipped")).toBeTruthy();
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
  expect(api.savePlaylistImport).toHaveBeenCalledWith("job", "Original", ["local:one", "local:one", "local:two"], [1, 3, 4]);
});

it("keeps corrections at their original positions when the last skipped page disappears", async () => {
  const rows = Array.from({ length: 26 }, (_, i) => ({
    ...local, title: `Song ${i + 1}`, match: { ...local, id: `local:${i + 1}` }, review: true,
  }));
  api.playlistImportStatus.mockResolvedValueOnce({
    ...ready, done: 26, total: 26, preview: { name: "Long playlist", rows },
  });
  await preview();
  click("Review skipped");
  click("Next");
  expect(screen.getByText("Page 2 of 2")).toBeTruthy();
  click("Include");
  expect(screen.queryByText("Page 2 of 2")).toBeNull();
  expect(screen.getAllByRole("button", { name: "Include" })).toHaveLength(25);
  fireEvent.click(screen.getAllByRole("button", { name: "Include" })[0]);
  click("Show all");
  expect(screen.getByText("Page 1 of 2")).toBeTruthy();
  api.savePlaylistImport.mockResolvedValue({ id: "created" });
  await act(async () => { click("Import 2 tracks"); });
  expect(api.savePlaylistImport).toHaveBeenCalledWith("job", "Long playlist", ["local:1", "local:26"], [1, 26]);
});

it("renews an open review without reloading the rows and stops when closed", async () => {
  await preview();
  click("Include");
  await act(async () => { await vi.advanceTimersByTimeAsync(35 * 60_000); });
  expect(api.keepPlaylistImportAlive).toHaveBeenCalledTimes(35);
  expect(api.keepPlaylistImportAlive).toHaveBeenCalledWith("job");
  expect(api.playlistImportStatus).toHaveBeenCalledOnce();
  expect(screen.getByText("2 in library · 1 on TIDAL · 1 skipped")).toBeTruthy();
  click("Back");
  await act(async () => { await vi.advanceTimersByTimeAsync(5 * 60_000); });
  expect(api.keepPlaylistImportAlive).toHaveBeenCalledTimes(35);
});
