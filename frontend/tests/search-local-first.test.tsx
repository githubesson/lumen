import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { createRef, useState } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { MemoryRouter } from "react-router-dom";
import { TIDAL_SEARCH_DEBOUNCE_MS } from "../src/api";
import BrowseToolbar from "../src/components/library/BrowseToolbar";
import CommandPalette from "../src/components/CommandPalette";
import HoldRow from "../src/components/HoldRow";
import SearchResults from "../src/pages/library/SearchResults";

vi.mock("../src/context/Auth", () => ({ useAuth: () => ({ me: { role: "user" }, logout: vi.fn() }) }));
vi.mock("../src/context/Theme", () => ({ useTheme: () => ({ theme: "light", toggle: vi.fn() }) }));
vi.mock("../src/context/Player", () => ({ usePlayer: () => ({ play: vi.fn() }) }));
vi.mock("../src/lib/useTrackContextMenu", () => ({
  useTrackContextMenu: () => ({ bind: vi.fn(), close: vi.fn(), menu: null }),
}));
vi.mock("../src/components/TrackList", () => ({
  default: ({ tracks }: { tracks: { id: string; title: string }[] }) =>
    <ul>{tracks.map((track) => <li key={track.id}>{track.title}</li>)}</ul>,
}));

// The library answers at once; TIDAL when a test lets it.
const server = { requests: [] as URL[], library: {} as object, tidal: (_body: object) => {} };
const track = (id: string, title: string) => ({ id, title, duration_ms: 1000, source: id.startsWith("tidal:") ? "tidal" : "local" });
const album = (id: string, title: string) => ({ id, title, track_count: 9, source: id.startsWith("tidal:") ? "tidal" : "local" });
const answer = (body: object) => ({ tracks: [], albums: [], artists: [], next_offsets: {}, tidal: true, ...body });
const asked = (source: string) => server.requests.filter((url) => url.searchParams.get("sources") === source).map((url) => url.searchParams.get("q"));
const text = (selector: string) => [...document.querySelectorAll(selector)].map((node) => node.textContent);
const pause = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });

beforeEach(() => {
  vi.useFakeTimers();
  server.requests = [];
  server.library = answer({ tracks: [track("t1", "Own song")], albums: [album("a1", "Own album")] });
  vi.stubGlobal("fetch", vi.fn((input: string) => {
    const url = new URL(input, "https://example.test");
    server.requests.push(url);
    if (url.searchParams.get("sources") !== "tidal") return Promise.resolve(Response.json(server.library));
    return new Promise<Response>((resolve) => { server.tidal = (body) => resolve(Response.json(answer(body))); });
  }));
  vi.stubGlobal("matchMedia", () => ({ matches: false }));
  vi.stubGlobal("ResizeObserver", class { observe() {} unobserve() {} disconnect() {} });
  vi.stubGlobal("IntersectionObserver", class { observe() {} disconnect() {} });
  Element.prototype.scrollIntoView = vi.fn();
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); vi.useRealTimers(); });

function openPalette() {
  render(
    <MemoryRouter>
      <CommandPalette open onOpenChange={vi.fn()} playlists={[]} pendingInvites={0} onOpenTweaks={vi.fn()} onOpenUpload={vi.fn()} />
    </MemoryRouter>,
  );
}
const type = (value: string) => fireEvent.change(screen.getByRole("combobox"), { target: { value } });
const option = (name: string) => screen.getByRole("option", { name: new RegExp(`^${name}`) });
const highlighted = () => text('[cmdk-item][aria-selected="true"] .cmdk-item-title');

it("palette: library results are usable while TIDAL is out, and keep their highlight when it answers", async () => {
  openPalette();
  type("own");
  await pause(TIDAL_SEARCH_DEBOUNCE_MS);
  expect(asked("tidal")).toEqual(["own"]);
  expect(option("Own song").getAttribute("aria-disabled")).toBe("false");
  expect(screen.queryByText("Searching…")).toBeNull();
  expect(screen.getByText("Searching TIDAL…")).toBeTruthy();
  fireEvent.pointerMove(option("Own song"));
  expect(highlighted()).toEqual(["Own song"]);

  await act(async () => { server.tidal({ tracks: [track("tidal:1", "Remote song")], albums: [album("tidal:2", "Remote album")] }); });
  await pause(0);
  // The order one combined response has: per type, the library's rows first.
  expect(text(".cmdk-item-title").slice(0, 4)).toEqual(["Own album", "Remote album", "Own song", "Remote song"]);
  expect(highlighted()).toEqual(["Own song"]);
  expect(screen.queryByText("Searching TIDAL…")).toBeNull();
});

it("palette: TIDAL failing leaves library results up under its warning", async () => {
  openPalette();
  type("own");
  await pause(TIDAL_SEARCH_DEBOUNCE_MS);
  await act(async () => { server.tidal({ warnings: ["TIDAL track search is unavailable."] }); });
  await pause(0);
  expect(screen.getByRole("alert").textContent).toBe("TIDAL track search is unavailable.");
  expect(option("Own song").getAttribute("aria-disabled")).toBe("false");
});

it("palette: steady typing asks TIDAL once, for what was typed last", async () => {
  openPalette();
  const word = "golden river";
  for (let end = 1; end <= word.length; end++) {
    type(word.slice(0, end));
    await pause(200);
  }
  await pause(TIDAL_SEARCH_DEBOUNCE_MS);
  expect(asked("tidal")).toEqual([word]);
  expect(asked("local").at(-1)).toBe(word);
});

function LibraryPage() {
  const [query, setQuery] = useState("");
  return (
    <>
      <BrowseToolbar
        view="tracks"
        searchType="all"
        query={query}
        onQueryChange={setQuery}
        onSearchTypeChange={vi.fn()}
        onViewChange={vi.fn()}
        displayMode="list"
        onDisplayModeChange={vi.fn()}
        sort="recent"
        onSortChange={vi.fn()}
        selectionControlsHostId="selection-controls"
      />
      {query && libraryPage(query)}
    </>
  );
}

// 300 ms a letter is slow enough for a library search per letter.
it("library page: asks TIDAL once typing has paused", async () => {
  render(<LibraryPage />);
  const box = () => screen.getByRole("searchbox");
  fireEvent.change(box(), { target: { value: "go" } });
  await pause(249);
  expect(asked("local")).toEqual([]);
  await pause(1);
  expect(asked("local")).toEqual(["go"]);
  for (const value of ["gol", "gold"]) {
    fireEvent.change(box(), { target: { value } });
    await pause(300);
  }
  // A letter typed and taken back leaves the search as it was, and unfinished.
  fireEvent.change(box(), { target: { value: "golds" } });
  await pause(100);
  fireEvent.change(box(), { target: { value: "gold" } });
  expect(asked("local")).toEqual(["go", "gol", "gold"]);
  await pause(TIDAL_SEARCH_DEBOUNCE_MS - 1);
  expect(asked("tidal")).toEqual([]);
  await pause(1);
  expect(asked("tidal")).toEqual(["gold"]);
  expect(asked("local")).toHaveLength(3);
});

const libraryPage = (query: string) => <SearchResults query={query} type="all" onOpenAlbum={vi.fn()} onOpenArtist={vi.fn()} />;

it("library page: shows library results at once and TIDAL's in their place later", async () => {
  render(libraryPage("own"));
  await pause(0);
  expect(text("li, .card-title")).toEqual(["Own album", "Own song"]);
  // Nothing was typed, a link opened the search: TIDAL is asked at once.
  expect(asked("tidal")).toEqual(["own"]);
  await act(async () => { server.tidal({ tracks: [track("tidal:1", "Remote song")], albums: [album("tidal:2", "Remote album")] }); });
  await pause(0);
  expect(text("li, .card-title")).toEqual(["Own album", "Remote album", "Own song", "Remote song"]);
});

it("library page: says nothing matches only once TIDAL has answered", async () => {
  server.library = answer({});
  render(libraryPage("nothing"));
  await pause(5000);
  expect(screen.queryByText("No matching results.")).toBeNull();
  expect(screen.getByText("Searching…")).toBeTruthy();
  await act(async () => { server.tidal({}); });
  await pause(0);
  expect(screen.getByText("No matching results.")).toBeTruthy();
});

it("a server without TIDAL gets one request per search", async () => {
  server.library = answer({ tidal: false });
  // The first answer tells: the server asked before this one had TIDAL.
  const page = render(libraryPage("some"));
  await pause(0);
  server.requests = [];
  page.rerender(libraryPage("nothing"));
  await pause(0);
  expect(screen.getByText("No matching results.")).toBeTruthy();
  await pause(5000);
  expect(server.requests).toHaveLength(1);
});

it("holds the picked row where it is by scrolling, lengthening a list too short for that", () => {
  vi.stubGlobal("innerHeight", 1000);
  const row = createRef<HTMLDivElement>();
  let above = 0; // height of the rows that land above the held one
  let content = 0; // height of the list without HoldRow's own room
  const list = (settling: boolean, search = "a") => (
    <div className="list"><HoldRow search={search} settling={settling} row={() => row.current} scroller=".list"><div ref={row} /></HoldRow></div>
  );
  const view = render(list(true));
  const scroller = view.container.firstElementChild as HTMLElement;
  const room = scroller.lastElementChild as HTMLElement;
  const height = () => content + (parseFloat(room.style.height) || 0);
  let scrolled = 0;
  Object.defineProperties(scroller, {
    clientHeight: { value: 400 },
    scrollHeight: { get: height },
    scrollTop: { get: () => scrolled, set: (top: number) => { scrolled = Math.max(0, Math.min(top, height() - 400)); } },
  });
  row.current!.getBoundingClientRect = () => ({ top: 100 + above - scrolled }) as DOMRect;
  const top = () => row.current!.getBoundingClientRect().top;

  // The rows land where a commit changes the page: after the snapshot.
  const land = (rows: number, total: number) => {
    const before = HoldRow.prototype.getSnapshotBeforeUpdate;
    const snapshot = vi.spyOn(HoldRow.prototype, "getSnapshotBeforeUpdate").mockImplementation(function (this: HoldRow, previous) {
      const held = before.call(this, previous);
      above = rows; content = total;
      return held;
    });
    view.rerender(list(false));
    snapshot.mockRestore();
  };
  content = 2000;
  land(300, 2300);
  expect([top(), scrolled, room.style.height]).toEqual([100, 300, ""]);

  view.rerender(list(true));
  above = 0; content = 200; scrolled = 0;
  land(300, 500);
  expect([top(), scrolled, room.style.height]).toEqual([100, 300, "200px"]);
  // The next search starts from the list as it is.
  view.rerender(list(false, "ab"));
  expect(room.style.height).toBe("");
});
