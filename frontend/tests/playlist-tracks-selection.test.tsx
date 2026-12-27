import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import PlaylistTracksPanel from "../src/pages/playlist/PlaylistTracksPanel";
import type { PlaylistTrackEntry, TrackListItem } from "../src/api";

const mock = vi.hoisted(() => ({ bind: vi.fn(), open: vi.fn() }));
vi.mock("../src/context/Player", () => ({ usePlayer: () => ({ current: null, isPlaying: false }) }));
vi.mock("../src/lib/useTrackContextMenu", async (original) => ({
  ...await original<typeof import("../src/lib/useTrackContextMenu")>(),
  useTrackContextMenu: () => ({ bind: mock.bind, menu: null }),
}));
vi.mock("../src/lib/useWindowedSlice", () => ({ useWindowedSlice: () => ({ start: 0, end: 50, topSpacerPx: 0, bottomSpacerPx: 0 }) }));

afterEach(() => { cleanup(); vi.clearAllMocks(); vi.unstubAllGlobals(); });

const entries: PlaylistTrackEntry[] = ["a", "b", "c"].map((id, position) => ({
  position, track_id: id, title: `Song ${id}`, duration_ms: 1000, added_at: "2026-01-01T00:00:00Z",
  source: id === "a" ? "local" : "tidal",
}));
// The queue's richer rows, which the menu should get rather than the entries.
const queue: TrackListItem[] = entries.map((e) => ({ id: e.track_id, title: e.title, duration_ms: 1000, source: e.source, album_title: "From the queue" }));
const queueById = new Map(queue.map((t) => [t.id, t]));

function renderPanel(onPlay = vi.fn(), tracks = entries) {
  render(
    <PlaylistTracksPanel
      tracks={tracks} totalCount={tracks.length} searchActive={false} searchQuery=""
      queue={queue} queueById={queueById} canEdit showAddedBy={false}
      onRemove={vi.fn()} onPlay={onPlay} onToggleFav={vi.fn()} isFav={() => false}
    />,
  );
}
const row = (id: string) => screen.getByTitle(`Song ${id}`).closest("tr")!;

it("opens the selection menu for a right-click inside a selection, with the queue's tracks and export", () => {
  mock.bind.mockReturnValue(mock.open);
  renderPanel();
  fireEvent.click(screen.getByRole("button", { name: "Select" }));
  fireEvent.click(row("a"));
  fireEvent.click(row("c"));

  fireEvent.contextMenu(row("c"));
  const [track, opts] = mock.bind.mock.lastCall!;
  expect(track).toBe(queueById.get("c"));
  expect(opts.queue).toBe(queue);
  expect(opts.selection.tracks).toEqual([queueById.get("a"), queueById.get("c")]);
  expect(opts.selection.exportDisabledReason).toBeUndefined();
  expect(typeof opts.selection.onExport).toBe("function");
  expect(mock.open).toHaveBeenCalledTimes(1);

  fireEvent.contextMenu(row("b"));
  expect(mock.bind.mock.lastCall![0]).toBe(queueById.get("b"));
  expect(mock.bind.mock.lastCall![1].selection).toBeUndefined();
});

it("says why a selection of streaming tracks can't be exported", () => {
  mock.bind.mockReturnValue(mock.open);
  renderPanel();
  fireEvent.click(screen.getByRole("button", { name: "Select" }));
  fireEvent.click(row("b"));
  fireEvent.click(row("c"));
  fireEvent.contextMenu(row("b"));
  expect(mock.bind.mock.lastCall![1].selection).toMatchObject({
    tracks: [queueById.get("b"), queueById.get("c")],
    exportDisabledReason: "Selected streaming tracks cannot be exported as files.",
  });
});

it("lets the click that closes a menu only close it", () => {
  renderPanel();
  fireEvent.click(screen.getByRole("button", { name: "Select" }));
  fireEvent.click(row("a"));
  const menu = document.createElement("div");
  menu.className = "ctx-menu";
  document.body.append(menu);
  fireEvent.mouseDown(row("b"));
  fireEvent.mouseUp(row("b"));
  fireEvent.click(row("b"));
  menu.remove();
  expect(screen.getByText("1 selected")).toBeTruthy();
});

it("leaves Enter on a row's buttons to the buttons", () => {
  const onPlay = vi.fn();
  renderPanel(onPlay);
  const remove = within(row("b")).getByRole("button", { name: "Remove from playlist" });
  // Not prevented, so the button still does its own thing.
  expect(fireEvent.keyDown(remove, { key: "Enter" })).toBe(true);
  expect(onPlay).not.toHaveBeenCalled();
});

vi.mock("@music-library/core/audio-format", () => ({
  prepareTrackDownload: async (track: TrackListItem) => ({ filename: track.id }),
}));

it("includes intermediate rows in a shift range", () => {
  renderPanel();
  fireEvent.click(screen.getByRole("button", { name: "Select" }));
  fireEvent.click(row("a"));
  fireEvent.click(row("c"), { shiftKey: true });
  expect(row("b").getAttribute("aria-selected")).toBe("true");
  expect(screen.getByText("3 selected")).toBeTruthy();
});

it("deselects all even with repeated playlist entries", () => {
  renderPanel(vi.fn(), [entries[0], { ...entries[0], position: 3 }, entries[1]]);
  fireEvent.click(screen.getByRole("button", { name: "Select" }));
  fireEvent.click(screen.getByRole("button", { name: "Select all" }));
  expect(screen.getAllByRole("row", { selected: true })).toHaveLength(3);
  fireEvent.click(screen.getByRole("button", { name: "Deselect all" }));
  expect(screen.queryAllByRole("row", { selected: true })).toHaveLength(0);
});

it("exports only local tracks from a mixed selection and reports dialog failures", async () => {
  const exportTrackFiles = vi.fn().mockResolvedValue({ ok: false, error: "Cannot open folder." });
  vi.stubGlobal("electron", { exportTrackFiles });
  mock.bind.mockReturnValue(mock.open);
  renderPanel();
  fireEvent.click(screen.getByRole("button", { name: "Select" }));
  fireEvent.click(screen.getByRole("button", { name: "Select all" }));
  fireEvent.contextMenu(row("c"));
  await act(() => mock.bind.mock.lastCall![1].selection.onExport());
  expect(exportTrackFiles).toHaveBeenCalledExactlyOnceWith([expect.objectContaining({ filename: "a" })]);
  expect(screen.getByRole("button", { name: "Export 1 local file" })).toBeTruthy();
  expect(screen.getByText(/Cannot open folder/)).toBeTruthy();
  expect(screen.queryByText(/Exported 0/)).toBeNull();
});

it("reports the count and first reason for a partial desktop export", async () => {
  const exportTrackFiles = vi.fn().mockResolvedValue({ ok: false, saved: 1, failed: 1, errors: ["Disk full."] });
  vi.stubGlobal("electron", { exportTrackFiles });
  renderPanel(vi.fn(), entries.slice(0, 2).map((entry) => ({ ...entry, source: "local" })));
  fireEvent.click(screen.getByRole("button", { name: "Select" }));
  fireEvent.click(screen.getByRole("button", { name: "Select all" }));
  fireEvent.click(screen.getByRole("button", { name: "Export files" }));
  expect(await screen.findByText(/Exported 1 file.*1 failed.*Disk full/)).toBeTruthy();
});

it("only plays once for a title double click and ignores double clicks on buttons", () => {
  const onPlay = vi.fn();
  renderPanel(onPlay);
  const title = screen.getByTitle("Song a");
  fireEvent.click(title, { detail: 1 });
  fireEvent.click(title, { detail: 2 });
  fireEvent.doubleClick(title);
  fireEvent.doubleClick(within(row("a")).getByRole("button", { name: "Add to favorites" }));
  expect(onPlay).toHaveBeenCalledTimes(1);
  fireEvent.doubleClick(row("a").querySelector(".col-dur")!);
  expect(onPlay).toHaveBeenCalledTimes(2);
});
