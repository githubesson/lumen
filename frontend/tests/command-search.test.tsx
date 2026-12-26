import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { MemoryRouter, useLocation } from "react-router-dom";
import type { Playlist } from "../src/api";
import CommandPalette from "../src/components/CommandPalette";

const mock = vi.hoisted(() => ({ search: vi.fn(), close: vi.fn() }));
vi.mock("../../core/src/api", async (original) => ({
  ...(await original<typeof import("../../core/src/api")>()),
  api: { searchLocalFirst: mock.search },
}));
vi.mock("../src/context/Auth", () => ({
  useAuth: () => ({ me: { role: "user" }, logout: vi.fn() }),
}));
vi.mock("../src/context/Theme", () => ({
  useTheme: () => ({ theme: "light", toggle: vi.fn() }),
}));
vi.mock("../src/context/Player", () => ({
  usePlayer: () => ({ play: vi.fn() }), usePlayerControls: () => ({ play: vi.fn() }),
  useRemotePlayback: () => ({}),
}));
vi.mock("../src/lib/useTrackContextMenu", () => ({
  useTrackContextMenu: () => ({ bind: vi.fn(), close: vi.fn(), menu: null }),
}));

function Location() {
  const { pathname, search } = useLocation();
  return <output>{pathname}{search}</output>;
}
beforeEach(() => {
  mock.search.mockReset();
  mock.close.mockReset();
  // jsdom does not implement media queries; use the desktop viewport here.
  vi.stubGlobal(
    "matchMedia",
    vi.fn((media: string): MediaQueryList => ({
      matches: false,
      media,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(() => true),
    })),
  );
  vi.stubGlobal(
    "ResizeObserver",
    class {
      observe() {}
      unobserve() {}
      disconnect() {}
    },
  );
  Element.prototype.scrollIntoView = vi.fn();
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function openPalette(playlists: Playlist[] = []) {
  render(
    <MemoryRouter>
      <Location />
      <CommandPalette
        open
        onOpenChange={mock.close}
        playlists={playlists}
        pendingInvites={0}
        onOpenTweaks={() => {}}
        onOpenUpload={() => {}}
      />
    </MemoryRouter>,
  );
}

function playlists(count: number): Playlist[] {
  return Array.from({ length: count }, (_, i) => ({
    id: `pl-${i}`, name: `Road trip ${i}`, owner_id: "me", visibility: "private",
    is_smart: false, created_at: "", updated_at: "",
  }));
}

function selected() {
  const items = document.querySelectorAll('[cmdk-item][aria-selected="true"]');
  expect(items).toHaveLength(1);
  return items[0];
}

it("pages through playlists with the keyboard and keeps the adjacent row selected", () => {
  openPalette(playlists(51));
  const input = screen.getByRole("combobox");
  const press = (key: string) => fireEvent.keyDown(input, { key });
  fireEvent.keyDown(input, { key: "ArrowDown", altKey: true });
  expect(selected().textContent).toContain("Road trip 0");
  for (let i = 0; i < 25; i++) press("ArrowDown");
  expect(selected().textContent).toBe("Next playlists");
  press("Enter");
  expect(selected().textContent).toContain("Road trip 25");
  expect(input.getAttribute("aria-activedescendant")).toBe(selected().id);
  expect(screen.queryByText("Road trip 0")).toBeNull();
  press("ArrowUp");
  expect(selected().textContent).toBe("Previous playlists");
  press("Enter");
  expect(selected().textContent).toContain("Road trip 24");
  press("ArrowDown");
  press("Enter");
  fireEvent.click(screen.getByText("Next playlists"));
  expect(selected().textContent).toContain("Road trip 50");
  expect(mock.close).not.toHaveBeenCalled();
  press("Enter");
  expect(screen.getByRole("status", { hidden: true }).textContent).toBe("/playlists/pl-50");
  expect(mock.close).toHaveBeenCalledWith(false);
});

it.each([" a", "o "])("keeps the playlist order and paging controls for %j", (query) => {
  const rows = playlists(51);
  rows.forEach((row, i) => { row.name = i % 2 ? `Radio hits ${i}` : `Focus ${i}`; });
  openPalette(rows);
  fireEvent.change(screen.getByRole("combobox"), { target: { value: query } });

  // These titles tie for the single letter, so the input order spans both pages.
  const titles = () => Array.from(
    screen.getByRole("group", { name: /^Playlists ·/ }).querySelectorAll(".cmdk-item-title"),
    (item) => item.textContent,
  );
  expect(titles()).toEqual([...rows.slice(0, 25).map((row) => row.name), "Next playlists"]);
  fireEvent.click(screen.getByText("Next playlists"));
  expect(titles()).toEqual(["Previous playlists", ...rows.slice(25, 50).map((row) => row.name), "Next playlists"]);
  expect(selected().textContent).toContain(rows[25].name);
  expect(mock.search).not.toHaveBeenCalled();
});

it("matches the whole collection and selects duplicate names by ID, even after search fails", async () => {
  const rows = playlists(5_000);
  rows[4998].name = rows[4999].name = "Play Ω";
  mock.search.mockRejectedValue(new Error("Offline"));
  openPalette(rows);
  const input = screen.getByRole("combobox");
  expect(document.querySelectorAll("[cmdk-item]").length).toBeLessThan(60);
  expect(screen.getByText(/of 5000/)).toBeTruthy();
  fireEvent.click(screen.getByText("Next playlists"));
  fireEvent.change(input, { target: { value: "Ω" } });
  expect(screen.getAllByText("Play Ω")).toHaveLength(2);
  expect(selected().textContent).toContain("Play Ω");
  expect(mock.search).not.toHaveBeenCalled();

  fireEvent.change(input, { target: { value: "play" } });
  const [first, second] = screen.getAllByText("Play Ω");
  expect(screen.getByText("View all results")).toBeTruthy();
  expect(screen.getByText("Favorites")).toBeTruthy();
  fireEvent.pointerMove(first);
  fireEvent.keyDown(input, { key: "ArrowDown" });
  expect(selected().contains(second)).toBe(true);
  fireEvent.keyDown(input, { key: "Enter" });
  expect(mock.close).not.toHaveBeenCalled();
  await screen.findByRole("alert");
  expect(selected().contains(second)).toBe(true);
  fireEvent.keyDown(input, { key: "Enter" });
  expect(screen.getByRole("status", { hidden: true }).textContent).toBe("/playlists/pl-4999");
});

it("keeps a short list whole and hides it during a type-specific music search", () => {
  openPalette(playlists(10));
  expect(screen.getAllByText(/^Road trip/)).toHaveLength(10);
  expect(screen.queryByText("Next playlists")).toBeNull();
  const input = screen.getByRole("combobox");
  fireEvent.change(input, { target: { value: "road" } });
  fireEvent.click(screen.getByRole("tab", { name: "Albums" }));
  expect(screen.queryByText(/^Road trip/)).toBeNull();
  expect(screen.getByText("View all results")).toBeTruthy();
  fireEvent.click(screen.getByRole("tab", { name: "All" }));
  expect(screen.getAllByText(/^Road trip/)).toHaveLength(10);
  expect(document.activeElement).toBe(input);
});

it("keeps a playlist highlighted when late music results land above it", async () => {
  let finish!: (value: unknown) => void;
  mock.search.mockImplementation((_options, local) => {
    local({ tracks: [], albums: [], artists: [] });
    return new Promise((resolve) => { finish = resolve; });
  });
  openPalette(playlists(100));
  const input = screen.getByRole("combobox");
  fireEvent.change(input, { target: { value: "Road trip 99" } });
  await screen.findByText("Searching TIDAL…");
  const row = screen.getByText("Road trip 99");
  fireEvent.pointerMove(row);
  await act(async () => {
    finish({ tracks: [{ id: "new", title: "Late song", duration_ms: 1000 }], albums: [], artists: [] });
  });
  expect(screen.getByText("Late song")).toBeTruthy();
  expect(selected().contains(row)).toBe(true);
  fireEvent.keyDown(input, { key: "Enter" });
  expect(screen.getByRole("status", { hidden: true }).textContent).toBe("/playlists/pl-99");
});

it("cancels the old command search when its type changes and preserves input focus", async () => {
  let finish!: (value: unknown) => void;
  mock.search
    .mockReturnValueOnce(
      new Promise((resolve) => {
        finish = resolve;
      }),
    )
    .mockResolvedValue({
      tracks: [],
      albums: [
        {
          id: "tidal:42",
          source: "tidal",
          source_id: "42",
          title: "Remote album",
          has_cover: false,
          track_count: 12,
        },
      ],
      artists: [],
    });
  openPalette();
  fireEvent.change(screen.getByRole("combobox"), {
    target: { value: "hello" },
  });
  await waitFor(() => expect(mock.search).toHaveBeenCalledTimes(1));
  const signal = mock.search.mock.calls[0][0].signal as AbortSignal;
  fireEvent.click(screen.getByRole("tab", { name: "Albums" }));
  expect(document.activeElement).toBe(screen.getByRole("combobox"));
  await waitFor(() => expect(mock.search).toHaveBeenCalledTimes(2));
  expect(signal.aborted).toBe(true);
  expect(mock.search.mock.lastCall?.[0]).toMatchObject({
    q: "hello",
    type: "album",
  });
  await act(async () => {
    finish({
      tracks: [{ id: "stale", title: "Stale song" }],
      albums: [],
      artists: [],
    });
  });
  expect(screen.queryByText("Stale song")).toBeNull();
  expect(screen.getByText("Remote album")).toBeTruthy();
  fireEvent.click(screen.getByRole("option", { name: /Remote album/ }));
  expect(screen.getByRole("status", { hidden: true }).textContent).toBe(
    "/library?q=hello&type=album&tidalAlbum=42",
  );
});

it("opens the full search with the selected type", async () => {
  mock.search.mockResolvedValue({ tracks: [], albums: [], artists: [] });
  openPalette();
  fireEvent.click(screen.getByRole("tab", { name: "Artists" }));
  fireEvent.change(screen.getByRole("combobox"), {
    target: { value: "hello" },
  });
  await waitFor(() => expect(mock.search).toHaveBeenCalled());
  fireEvent.click(screen.getByRole("option", { name: "View all results" }));
  expect(screen.getByRole("status", { hidden: true }).textContent).toBe(
    "/library?q=hello&type=artist",
  );
});

it("preserves results during typing but prevents stale activation, including failed searches", async () => {
  let fail!: (error: Error) => void;
  mock.search.mockResolvedValueOnce({ tracks: [{ id: "old", title: "Previous song", duration_ms: 1000 }], albums: [], artists: [] })
    .mockImplementationOnce(() => new Promise((_resolve, reject) => { fail = reject; }));
  openPalette();
  expect(screen.getByRole("dialog", { name: "Command palette" })).toBeTruthy();
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "previous" } });
  await waitFor(() => expect(screen.getByText("Previous song")).toBeTruthy());
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "different" } });
  expect(screen.getByRole("option", { name: /Previous song/ }).getAttribute("aria-disabled")).toBe("true");
  fireEvent.click(screen.getByRole("option", { name: /Previous song/ }));
  expect(mock.close).not.toHaveBeenCalled();
  await waitFor(() => expect(mock.search).toHaveBeenCalledTimes(2));
  await act(async () => { fail(new Error("Offline")); });
  expect(screen.queryByText("Previous song")).toBeNull();
  expect(screen.getByText("Search failed.")).toBeTruthy();
});

it("runs commands while a music search is still loading", async () => {
  mock.search.mockReturnValue(new Promise(() => {}));
  openPalette();
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "favorites" } });
  await waitFor(() => expect(mock.search).toHaveBeenCalled());
  fireEvent.click(screen.getByRole("option", { name: /^Favorites/ }));
  expect(mock.close).toHaveBeenCalledWith(false);
});
