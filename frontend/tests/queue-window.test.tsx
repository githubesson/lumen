import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { TrackListItem } from "@music-library/core";
import { QueueList } from "../src/components/QueuePopover";

const mock = vi.hoisted(() => ({
  player: {
    queue: [] as TrackListItem[],
    index: 0,
    current: null as TrackListItem | null,
  },
  jumpTo: vi.fn(),
  rowRenders: 0,
}));
vi.mock("../src/context/Player", () => ({
  usePlayer: () => mock.player,
  usePlayerControls: () => ({ jumpTo: mock.jumpTo }),
  useRemotePlayback: () => ({ targetDevice: null }),
}));
// One cover per row, so this counts row renders.
vi.mock("../src/components/CoverArt", () => ({
  default: () => {
    mock.rowRenders += 1;
    return null;
  },
}));

const track = (i: number): TrackListItem => ({ id: `t${i}`, title: `Track ${i}`, duration_ms: 1000 });
const tracks = Array.from({ length: 1_000 }, (_, i) => track(i));
const playAt = (index: number, queue = tracks) => {
  mock.player = { queue, index, current: queue[index] };
};
const row = (title: string) => screen.getByText(title).closest<HTMLElement>("button")!;
const list = () => document.querySelector<HTMLElement>(".queue-pop-list")!;

/** Height of the list on a small laptop, in px. */
const VIEWPORT = 338;

const scrollTo = (top: number) => {
  list().scrollTop = top;
  fireEvent.scroll(list());
};
/** Each rendered row's place in the list, from its own margin and those above. */
const places = () => {
  let at = 0;
  return screen.getAllByRole("listitem").map((item) => {
    at += 40 + (parseFloat(item.style.marginTop) || 0);
    return at / 40;
  });
};

beforeEach(() => {
  mock.rowRenders = 0;
  playAt(0);
  // The "Up next" heading above the rows.
  vi.spyOn(HTMLElement.prototype, "offsetTop", "get").mockReturnValue(28);
  vi.spyOn(HTMLElement.prototype, "clientHeight", "get").mockReturnValue(VIEWPORT);
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it("renders the rows near the viewport of a long queue, not all of them", () => {
  render(<QueueList />);
  expect(screen.getByText("Up next · 999")).toBeTruthy();
  expect(screen.getAllByRole("listitem").length).toBeLessThan(60);
  expect(mock.rowRenders).toBeLessThan(150);
  // The scrollbar still covers the whole queue.
  expect(screen.getByRole("list").style.height).toBe("39960px");

  scrollTo(20_000);
  expect(row("Track 501")).toBeTruthy();
  expect(places()).toEqual(
    screen.getAllByRole("listitem").map((item) => Number(item.getAttribute("aria-posinset"))),
  );
  expect(screen.getAllByRole("listitem").length).toBeLessThan(60);
});

it("renders every row in view, down to the last one cut off", () => {
  render(<QueueList />);
  for (const top of [0, 28, 20_028, 20_050]) {
    scrollTo(top);
    const rendered = new Set(places());
    const [first, last] = [Math.max(0, top - 28), top + VIEWPORT - 28].map((y) => Math.floor(y / 40) + 1);
    for (let at = first; at <= last; at++) expect(rendered, `row ${at} at ${top}px`).toContain(at);
  }
});

it("renders a short queue whole", () => {
  playAt(0, tracks.slice(0, 51));
  render(<QueueList />);
  scrollTo(1500);
  expect(screen.getAllByRole("listitem").length).toBe(50);
});

it("renders only the rows a scroll brings in", () => {
  render(<QueueList />);
  scrollTo(20_000);
  mock.rowRenders = 0;
  scrollTo(20_120);
  // Three new ones, and the two next to the rows left out.
  expect(mock.rowRenders).toBeLessThanOrEqual(5);
});

it("tells assistive tech where each row is in the whole list", () => {
  render(<QueueList />);
  const items = screen.getAllByRole("listitem");
  expect(items.every((item) => item.getAttribute("aria-setsize") === "999")).toBe(true);
  expect(items[0].getAttribute("aria-posinset")).toBe("1");
  // The ends are always there, for Tab to enter the list from either side.
  expect(items.at(-1)!.getAttribute("aria-posinset")).toBe("999");
  expect(items.at(-1)!.textContent).toContain("Track 999");
});

it("keeps the focused row and its neighbors when it scrolls out of view", () => {
  const { rerender } = render(<QueueList />);
  const focused = row("Track 5");
  act(() => focused.focus());
  scrollTo(20_000);
  expect(document.activeElement).toBe(focused);
  expect(screen.getByText("Track 4")).toBeTruthy();
  expect(screen.getByText("Track 6")).toBeTruthy();
  expect(screen.queryByText("Track 8")).toBeNull();

  playAt(1);
  rerender(<QueueList />);
  expect(document.activeElement).toBe(focused);
});

it("keeps a right-clicked row for the menu to give focus back to", () => {
  render(<QueueList />);
  const clicked = row("Track 7");
  fireEvent.contextMenu(clicked);
  scrollTo(20_000);
  expect(clicked.isConnected).toBe(true);
});

it("keeps the rows in view in place when the track changes", () => {
  const { rerender } = render(<QueueList />);
  scrollTo(4000);
  const seen = row("Track 105");
  mock.rowRenders = 0;
  playAt(1);
  rerender(<QueueList />);
  expect(list().scrollTop).toBe(3960);
  expect(row("Track 105")).toBe(seen);
  expect(mock.rowRenders).toBeLessThan(100);

  // A remote device sends its queue as new objects.
  playAt(0, tracks.map((t) => ({ ...t })));
  rerender(<QueueList />);
  expect(list().scrollTop).toBe(4000);

  // At the top, the list moves up under the heading instead.
  list().scrollTop = 0;
  fireEvent.scroll(list());
  playAt(2);
  rerender(<QueueList />);
  expect(list().scrollTop).toBe(0);
});

it("shows what follows a row played from far down the list", () => {
  const { rerender } = render(<QueueList />);
  scrollTo(4000);
  fireEvent.click(row("Track 103"));
  expect(mock.jumpTo).toHaveBeenCalledWith(103);
  playAt(103);
  rerender(<QueueList />);
  // Back at the top; a browser clamps this to 0.
  expect(list().scrollTop).toBeLessThanOrEqual(0);
});

it("leaves the scroll position alone when the queue itself changes", () => {
  playAt(50);
  const { rerender } = render(<QueueList />);
  scrollTo(4000);
  // Shuffled: the playing track moves to the front of another order.
  playAt(0, [tracks[50], ...tracks.slice(0, 50).reverse(), ...tracks.slice(51).reverse()]);
  rerender(<QueueList />);
  expect(list().scrollTop).toBe(4000);
});
