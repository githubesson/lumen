import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api, type TrackListItem } from "../src/api";
import { createFavoritesStore } from "../src/favorites/favorites-store";

/**
 * Random edits here and on other devices, refreshes, scrolling and full loads,
 * with answers that take their time, overtake each other or never come. Once
 * it's quiet, the store has to hold what the server does.
 */

const row = (id: string): TrackListItem => ({ id, title: id, duration_ms: 1 });

function randomFrom(seed: number) {
  let state = seed;
  return () => {
    state = (Math.imul(state, 1664525) + 1013904223) >>> 0;
    return state / 4294967296;
  };
}

function world(seed: number) {
  const random = randomFrom(seed);
  const below = (n: number) => Math.floor(random() * n);
  const later = (ms: number) => new Promise<void>((done) => setTimeout(done, random() * ms));
  let list = Array.from({ length: below(900) }, (_, i) => `f${i}`);
  let online = true;
  let elsewhere = 0;

  // The server acts somewhere between the request and its response. A request
  // may fail on its way there, and a read on its way back too.
  async function request<T>(act: () => T, write: boolean): Promise<T> {
    await later(300);
    if (!online && random() < 0.15) throw new TypeError("Failed to fetch");
    const answer = act();
    await later(300);
    if (!online && !write && random() < 0.1) throw new TypeError("Failed to fetch");
    return answer;
  }
  // What's been changed here and not confirmed yet.
  const out = new Map<string, boolean>();
  function change(id: string, favorited: boolean) {
    out.set(id, favorited);
    return request(() => (favorited ? add(id) : remove(id)), true).finally(() => out.delete(id));
  }
  const add = (id: string) => { list = [id, ...list.filter((other) => other !== id)]; };
  const remove = (id: string) => { list = list.filter((other) => other !== id); };
  vi.spyOn(api, "favoriteSummary").mockImplementation(() => request(() => ({ ids: [...list], tracks: [] }), false));
  vi.spyOn(api, "listFavoritesPage").mockImplementation((limit, offset) => request(() => list.slice(offset, offset + limit).map(row), false));
  vi.spyOn(api, "favorite").mockImplementation((id) => change(id, true));
  vi.spyOn(api, "unfavorite").mockImplementation((id) => change(id, false));

  const store = createFavoritesStore();
  const stop = store.start();
  const likedHere = new Set<string>();
  /** Mostly tracks near the top, so edits meet each other. */
  const someTrack = () =>
    random() < 0.6 ? `f${below(12)}` : random() < 0.6 ? `new${below(30)}` : (list[below(list.length)] ?? "f0");

  /** Rows are in the ids' order, and beyond the newest there's none without the one before it. */
  function checkRows() {
    const { ids, tracks } = store.getSnapshot();
    const order = [...ids];
    const shown = new Set(tracks.map((track) => track.id));
    expect(tracks.map((track) => track.id), `seed ${seed}`).toEqual(order.filter((id) => shown.has(id)));
    const first = order.findIndex((id) => shown.has(id));
    const last = Math.max(0, order.findLastIndex((id) => shown.has(id)));
    const gaps = order.slice(Math.max(first, 100), last).filter((id) => !shown.has(id) && !likedHere.has(id));
    expect(gaps, `seed ${seed}`).toEqual([]);
  }

  /** What full loads lacked once they finished, which they always do. Tracks still being favorited needn't be there. */
  let loads: Promise<string[]>[] = [];
  function loadAll() {
    loads.push(store.loadAll().then((tracks) => {
      const got = new Set(tracks.map((track) => track.id));
      return [...store.getSnapshot().ids].filter((id) => !got.has(id) && !out.get(id));
    }));
  }

  return {
    stop,
    random,
    setOnline: (value: boolean) => { online = value; },
    editHere() {
      const id = someTrack();
      const favorited = random() < 0.6;
      if (favorited) likedHere.add(id);
      void store.setFavorite(id, favorited);
    },
    editElsewhere() {
      if (random() < 0.15) for (let i = below(150); i >= 0; i--) add(`other${elsewhere++}`);
      else {
        const id = someTrack();
        // One that's unfavorited here at the same moment may only be back with
        // the next refresh, so there are none.
        if (random() < 0.5) remove(id);
        else if (out.get(id) !== false) add(id);
      }
    },
    scroll() {
      if (random() < 0.6) store.loadTo(below(700));
      else loadAll();
    },
    /** One that joins a refresh already running may bring what the server had before, so that isn't enough. */
    async refresh() {
      const sent = () => vi.mocked(api.favoriteSummary).mock.calls.length;
      for (let before = sent(); sent() === before;) {
        void store.refresh();
        if (sent() === before) await vi.advanceTimersByTimeAsync(100);
      }
    },
    async pass(ms: number) {
      await vi.advanceTimersByTimeAsync(ms);
      checkRows();
    },
    async expectInStep(when: string) {
      const { ids, tracks, error, total } = store.getSnapshot();
      expect([...ids], `seed ${seed}, ${when}`).toEqual(list);
      expect(tracks.map((track) => track.id), `seed ${seed}, ${when}`).toEqual(list.slice(0, tracks.length));
      expect({ error, total }).toEqual({ error: null, total: list.length });
      loadAll();
      await vi.advanceTimersByTimeAsync(20_000);
      expect((await Promise.all(loads)).flat(), `seed ${seed}, ${when}`).toEqual([]);
      loads = [];
      expect(store.getSnapshot().tracks.map((track) => track.id), `seed ${seed}, ${when}`).toEqual(list);
    },
  };
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.spyOn(console, "warn").mockImplementation(() => {});
});
afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

const seeds = Array.from({ length: 150 }, (_, i) => i + 1);

describe("favorites store against a model of the server", () => {
  it("follows edits made here without a refresh", async () => {
    for (const seed of seeds) {
      const { stop, random, setOnline, ...w } = world(seed);
      await w.pass(random() < 0.5 ? 5_000 : random() * 600);
      for (let round = 0; round < 3; round++) {
        setOnline(false);
        for (let step = 0; step < 12; step++) {
          if (random() < 0.7) w.editHere();
          else w.scroll();
          if (random() < 0.6) await w.pass(random() * 400);
        }
        setOnline(true);
        await w.pass(200_000);
        await w.expectInStep(`round ${round}`);
      }
      stop();
    }
  }, 30_000);

  it("takes over what other devices changed before a refresh, whatever else is out", async () => {
    for (const seed of seeds) {
      const { stop, random, setOnline, ...w } = world(seed);
      await w.pass(5_000);
      for (let round = 0; round < 3; round++) {
        setOnline(false);
        for (let step = 0; step < 8; step++) {
          const kind = random();
          if (kind < 0.45) w.editHere();
          else if (kind < 0.7) w.scroll();
          else w.editElsewhere();
          if (random() < 0.5) await w.pass(random() * 400);
        }
        await w.refresh();
        for (let step = 0; step < 4; step++) {
          if (random() < 0.6) w.editHere();
          else w.scroll();
          await w.pass(random() * 300);
        }
        setOnline(true);
        await w.pass(200_000);
        await w.expectInStep(`round ${round}`);
      }
      stop();
    }
  }, 30_000);
});
