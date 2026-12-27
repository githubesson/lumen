import { act, createElement } from "react";
import { describe, expect, it, vi } from "vitest";
import {
  DEFAULT_TRACK_SORT,
  selectTrackSort,
  toggleTrackSortDirection,
  useTrackSort,
} from "../lib/use-track-sort";
import { mountHeadless } from "./fixtures/headless-root";

vi.mock("expo-haptics", () => ({ selectionAsync: vi.fn() }));

describe("selectTrackSort", () => {
  it("starts a new key in its natural direction", () => {
    expect(selectTrackSort(DEFAULT_TRACK_SORT, "title")).toEqual({ key: "title", asc: true });
    expect(selectTrackSort(DEFAULT_TRACK_SORT, "plays")).toEqual({ key: "plays", asc: false });
  });

  it("keeps the direction when the same key is picked again", () => {
    const flipped = toggleTrackSortDirection({ key: "title", asc: true });
    expect(selectTrackSort(flipped, "title")).toBe(flipped);
  });

  it("is pure: running it twice gives the same result and leaves the input alone", () => {
    const prev = { key: "custom" as const, asc: true };
    expect(selectTrackSort(prev, "plays")).toEqual(selectTrackSort(prev, "plays"));
    expect(prev).toEqual({ key: "custom", asc: true });
  });
});

it("uses the latest sort when two picks are batched", async () => {
  let sort!: ReturnType<typeof useTrackSort>;
  function List() {
    sort = useTrackSort();
    return null;
  }
  const unmount = await mountHeadless(createElement(List));
  try {
    await act(() => sort.onSelectSort("duration"));
    await act(() => {
      sort.onToggleSortDirection();
      sort.onSelectSort("duration");
    });
    expect(sort).toMatchObject({ sortKey: "duration", sortAsc: false });
    await act(() => {
      sort.onSelectSort("plays");
      sort.onSelectSort("duration");
    });
    expect(sort).toMatchObject({ sortKey: "duration", sortAsc: true });
  } finally {
    await unmount();
    vi.unstubAllGlobals();
  }
});

describe("toggleTrackSortDirection", () => {
  it("flips only the direction", () => {
    expect(toggleTrackSortDirection({ key: "duration", asc: true })).toEqual({
      key: "duration",
      asc: false,
    });
  });
});
