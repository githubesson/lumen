import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { TrackListItem } from "../src/api";
import TrackList from "../src/components/TrackList";
import { FavoritesProvider } from "../src/context/Favorites";
import Favorites from "../src/pages/Favorites";

const mock = vi.hoisted(() => ({
  ids: [] as string[],
  auth: { status: "authed", me: { id: "one" } },
  play: vi.fn(),
  bind: vi.fn(),
  end: 50,
  summary: vi.fn(),
  page: vi.fn(),
  unfavorite: vi.fn(async (_id: string) => {}),
}));
vi.mock("../../core/src/auth/auth-core", () => ({ useAuth: () => mock.auth }));
vi.mock("../../core/src/api", async (original) => ({
  ...await original<typeof import("../../core/src/api")>(),
  api: { favoriteSummary: mock.summary, listFavoritesPage: mock.page, unfavorite: mock.unfavorite },
}));
vi.mock("../src/context/Player", () => {
  const player = { play: mock.play, current: null, isPlaying: false };
  return { usePlayer: () => player, usePlayerControls: () => player };
});
vi.mock("../src/lib/useTrackContextMenu", async (original) => ({
  ...await original<typeof import("../src/lib/useTrackContextMenu")>(),
  useTrackContextMenu: () => ({ bind: mock.bind, menu: null }),
}));
vi.mock("../src/components/edit/EditTrackDialog", () => ({ EditTrackDialog: () => null }));
vi.mock("../src/components/edit/MoveToAlbumDialog", () => ({ MoveToAlbumDialog: () => null }));
vi.mock("../src/lib/useWindowedSlice", () => ({
  useWindowedSlice: () => ({ start: 0, end: mock.end, topSpacerPx: 0, bottomSpacerPx: 0 }),
}));

const row = (id: string): TrackListItem => ({ id, title: `Song ${id}`, duration_ms: 1000 });
const many = (count: number) => Array.from({ length: count }, (_, i) => `f${i}`);
const offsets = () => mock.page.mock.calls.map(([, offset]) => offset);

// A new element each time, so rerendering picks up what the mocks changed to.
const signedIn = (children = <Favorites />) => (
  <MemoryRouter><FavoritesProvider>{children}</FavoritesProvider></MemoryRouter>
);
async function renderPage(ids: string[]) {
  mock.ids = ids;
  const view = render(signedIn());
  await act(async () => {});
  return view;
}

beforeEach(() => {
  mock.end = 50;
  mock.auth = { status: "authed", me: { id: "one" } };
  mock.summary.mockImplementation(async () => ({ ids: mock.ids, tracks: [] }));
  mock.page.mockImplementation(async (limit: number, offset: number) => mock.ids.slice(offset, offset + limit).map(row));
  mock.bind.mockReturnValue(vi.fn());
});
afterEach(() => { cleanup(); vi.clearAllMocks(); vi.restoreAllMocks(); });

it("counts a long list and shows its start without fetching the rest", async () => {
  await renderPage(many(1200));
  expect(screen.getAllByText("1200 tracks").length).toBeGreaterThan(0);
  expect(screen.getByTitle("Song f0")).toBeTruthy();
  // One refresh for signing in and opening the page together.
  expect(mock.summary).toHaveBeenCalledTimes(1);
  expect(offsets()).toEqual([0]);
});

it("fetches further rows as the list is scrolled to them", async () => {
  const view = await renderPage(many(1200));
  mock.end = 90;
  view.rerender(signedIn());
  await act(async () => {});
  expect(offsets()).toEqual([0, 100]);
  expect(screen.queryByText("Loading more…")).toBeNull();
});

it("plays all of the list, the part that isn't loaded included", async () => {
  await renderPage(many(1200));
  fireEvent.click(screen.getByRole("button", { name: "Play all" }));
  const [track, queue, options] = mock.play.mock.lastCall!;
  expect(track.id).toBe("f0");
  expect(queue).toHaveLength(100);
  let all: TrackListItem[] = [];
  await act(async () => { all = await options.rest(); });
  expect(all.map((t) => t.id)).toEqual(many(1200));
  expect(offsets()).toEqual([0, 100, 600, 1100]);

  // With every row here there is nothing left to ask for.
  fireEvent.click(screen.getByRole("button", { name: "Play all" }));
  expect(mock.play.mock.lastCall).toHaveLength(2);
  expect(mock.play.mock.lastCall![1]).toHaveLength(1200);
});

it("queues all of the list from a row's menu too", async () => {
  await renderPage(many(300));
  fireEvent.contextMenu(screen.getByTitle("Song f1").closest("tr")!);
  mock.bind.mock.lastCall![1].onPlay();
  expect(mock.play.mock.lastCall![0].id).toBe("f1");
  expect(typeof mock.play.mock.lastCall![2].rest).toBe("function");
});

it("selects all of the list, not just the loaded rows", async () => {
  await renderPage(many(700));
  fireEvent.click(screen.getByRole("button", { name: "Select" }));
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Select all" })); });
  expect(screen.getByText("700 selected")).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Deselect all" }));
  expect(screen.getByText("0 selected")).toBeTruthy();
});

it("drops a Select all when the selection is changed while the list loads", async () => {
  await renderPage(many(700));
  let release!: () => void;
  mock.page.mockImplementation((limit: number, offset: number) => new Promise((resolve) => {
    release = () => resolve(mock.ids.slice(offset, offset + limit).map(row));
  }));
  fireEvent.click(screen.getByRole("button", { name: "Select" }));
  fireEvent.click(screen.getByRole("button", { name: "Select all" }));
  expect(screen.getByText("Loading every track…")).toBeTruthy();
  fireEvent.click(screen.getByTitle("Song f3").closest("tr")!);
  await act(async () => { release(); });
  expect(screen.getByText("1 selected")).toBeTruthy();
});

it("keeps the rows it has when the rest fails, and offers to carry on", async () => {
  vi.spyOn(console, "warn").mockImplementation(() => {});
  await renderPage(many(700));
  mock.page.mockRejectedValueOnce(new Error("offline"));
  mock.end = 100;
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Select" })); });
  expect(screen.getByText("Could not load favorites.")).toBeTruthy();
  expect(screen.getByTitle("Song f99")).toBeTruthy();
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Retry" })); });
  expect(screen.queryByText("Could not load favorites.")).toBeNull();
  expect(offsets().at(-1)).toBe(100);
  expect(screen.queryByRole("button", { name: "Retry" })).toBeNull();
});

it("shows nothing of the previous account after a switch", async () => {
  const view = await renderPage(["old"]);
  expect(screen.getByTitle("Song old")).toBeTruthy();
  mock.ids = ["new"];
  mock.auth = { status: "authed", me: { id: "two" } };
  view.rerender(signedIn());
  expect(screen.queryByTitle("Song old")).toBeNull();
  await act(async () => {});
  expect(screen.getByTitle("Song new")).toBeTruthy();
});

it("fills the heart of a library row, whose id comes without its source", async () => {
  const id = "0d9c7a3e-5b1f-4c62-9f0a-2f6f1f0c9b11";
  mock.ids = [`local:${id}`];
  render(signedIn(<TrackList tracks={[row(id), row("other")]} selectable={false} />));
  await act(async () => {});
  expect(screen.getAllByRole("button", { name: "Add to favorites" })).toHaveLength(1);
  await act(async () => { fireEvent.click(screen.getByRole("button", { name: "Remove from favorites" })); });
  expect(mock.unfavorite).toHaveBeenCalledWith(id);
  expect(screen.getAllByRole("button", { name: "Add to favorites" })).toHaveLength(2);
});
