import { expect, type Locator, type Page } from "playwright/test";
import { listItem, tracks } from "./fixtures";
import { mockApi, test } from "./mock-api";

async function loadGrid(page: Page) {
  await mockApi(page, { signedIn: true });
  const track = listItem(tracks[0]);
  const items = Array.from({ length: 303 }, (_, i) => ({
    ...track,
    id: i === 151 ? track.id : `item-${i}`,
    title: `Song ${i}`,
    source: i % 30 === 0 ? "tidal" : "local",
    has_cover: false,
  }));
  await page.route(/\/api\/tracks\?/, route => {
    const params = new URL(route.request().url()).searchParams;
    const start = Number(params.get("offset"));
    const sorted = params.get("sort") === "title" ? [...items].reverse() : items;
    return route.fulfill({
      json: sorted.slice(start, start + Number(params.get("limit"))),
      headers: { "X-Total-Count": String(items.length) },
    });
  });
  await page.goto("/library");
  await page.getByRole("tab", { name: "Grid" }).click();
  const grid = page.locator(".grid-cards");
  const cards = grid.getByRole("listitem");
  const play = (i: number) => grid.getByRole("button", { name: `Play Song ${i}`, exact: true });
  const scroller = page.locator(".content");
  await expect(cards).toHaveCount(100);
  for (const count of [200, 300, 303]) {
    const top = await scroller.evaluate(el => {
      el.scrollTop = el.scrollHeight;
      return el.scrollTop;
    });
    await expect(cards.last()).toHaveAttribute("aria-setsize", String(count));
    // The sentinel mustn't pull the viewport down to the end of the new page.
    expect(await scroller.evaluate(el => el.scrollTop)).toBe(top);
  }
  return { items, grid, cards, scroller, play };
}

test("the track grid pages through mixed rows and keeps Tab and playback in library order", async ({ page }) => {
  const { items, grid, cards, scroller, play } = await loadGrid(page);
  expect(await cards.count()).toBeLessThan(100);
  await expect(cards.last()).toHaveAttribute("aria-posinset", "303");

  // Compare to full rows with and without a badge. Include the partial last
  // row, and count rows with a badge even when no card in them is mounted.
  await scroller.evaluate(el => { el.scrollTop = 0; });
  const columns = () => grid.evaluate(el => getComputedStyle(el).gridTemplateColumns.split(" ").length);
  // On a phone, switching to airy changes only the gaps between rows.
  for (const density of ["balanced", "airy"]) {
    await page.evaluate(value => { document.documentElement.dataset.density = value; }, density);
    await expect(play(await columns())).toBeAttached();
    const delta = await grid.evaluate((el, total) => {
      const css = getComputedStyle(el);
      const cols = css.gridTemplateColumns.split(" ").length;
      const rows = Math.ceil(total / cols);
      const badges = Math.ceil(total / 30);
      const cells = el.querySelectorAll(".card");
      const height = badges * cells[0].getBoundingClientRect().height +
        (rows - badges) * cells[cols].getBoundingClientRect().height +
        (rows - 1) * parseFloat(css.rowGap);
      return Math.abs(el.getBoundingClientRect().height - height);
    }, items.length);
    expect(delta).toBeLessThan(1);
  }

  // Hold a button well away from the first and last rows while its
  // neighbours scroll out of view. Tab should still reach the next song.
  await scroller.evaluate(el => { el.scrollTop = el.scrollHeight / 2; });
  await expect(play(150)).toBeAttached();
  await play(150).focus();
  await scroller.evaluate(el => { el.scrollTop = 0; });
  await expect(play(await columns())).toBeAttached();
  await expect(play(150)).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(play(151)).toBeFocused();
  await page.keyboard.press("Enter");
  await page.locator(".player-bar").getByRole("button", { name: "Queue", exact: true }).dispatchEvent("click");
  await expect(page.locator(".queue-pop-pos")).toHaveText("152 / 303");
});

async function scrollToMiddleRow(scroller: Locator, target: Locator) {
  await scroller.evaluate(el => { el.scrollTop = el.scrollHeight / 2; });
  await target.evaluate(async button => {
    const scroller = button.closest(".content")!;
    const card = button.closest(".card")!;
    scroller.scrollTop += card.getBoundingClientRect().top - scroller.getBoundingClientRect().top + 40;
    await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
  });
}

async function expectRowInPlace(target: Locator) {
  const y = await target.evaluate(button =>
    button.closest(".card")!.getBoundingClientRect().top - button.closest(".content")!.getBoundingClientRect().top,
  );
  expect(Math.abs(y + 40)).toBeLessThan(2);
}

test("the track grid keeps the same song in place before each resize paints", async ({ page }) => {
  const { items, grid, scroller, play } = await loadGrid(page);
  const target = play(150);
  await scrollToMiddleRow(scroller, target);

  // Registered after the grid's observer, this sees the layout left for
  // paint. Waiting for the resize to settle would miss a blank frame.
  const log = await scroller.evaluateHandle(el => {
    const frames: { width: number; covers: number; y?: number }[] = [];
    const errors: string[] = [];
    window.addEventListener("error", event => errors.push(event.message));
    // A scroll queued by the previous resize can arrive before ResizeObserver
    // measures the new columns and the taller phone toolbar.
    window.addEventListener("resize", () => {
      if (innerWidth <= 760) el.dispatchEvent(new Event("scroll"));
    });
    new ResizeObserver(() => {
      const viewport = el.getBoundingClientRect();
      const covers = [...el.querySelectorAll(".grid-cards .card-art")].filter(cover => {
        const rect = cover.getBoundingClientRect();
        return rect.bottom > viewport.top && rect.top < viewport.bottom;
      });
      const card = el.querySelector('[aria-label="Play Song 150"]')?.closest(".card");
      frames.push({
        width: innerWidth,
        covers: covers.length,
        y: card ? card.getBoundingClientRect().top - viewport.top : undefined,
      });
    }).observe(el);
    return { frames, errors };
  });
  const original = page.viewportSize()!;
  for (const width of [1280, 1200, 1000, 1200, original.width]) {
    await page.setViewportSize({ width, height: original.height });
    await expect.poll(() => log.evaluate(({ frames }) => frames.at(-1)?.width)).toBe(width);
  }
  for (const frame of await log.evaluate(({ frames }) => frames)) {
    expect(frame.covers, `covers at ${frame.width}px`).toBeGreaterThan(1);
    expect(frame.y, `song position at ${frame.width}px`).toBeGreaterThan(-42);
    expect(frame.y, `song position at ${frame.width}px`).toBeLessThan(-38);
  }

  // A refresh changes the index of the anchor even at a fixed width.
  items.unshift(...items.slice(0, 12).map((track, i) => ({ ...track, id: `new-${i}`, title: `New ${i}` })));
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await expect(grid.getByText("New 0", { exact: true })).toBeAttached();
  await expect(target).toBeInViewport();
  await expectRowInPlace(target);
  expect(await log.evaluate(({ errors }) => errors)).toEqual([]);
});

test("the track grid uses the new width when paging after a sort", async ({ page }) => {
  const { cards, scroller } = await loadGrid(page);
  await scroller.evaluate(el => { el.scrollTop = 0; });
  await page.getByRole("combobox", { name: "Sort" }).click();
  await page.getByRole("option", { name: "Title", exact: true }).click();
  await expect(cards.first()).toHaveAttribute("aria-setsize", "100");
  await expect(cards.first()).toContainText("Song 302");

  await page.setViewportSize({ width: 1000, height: 829 });
  const top = await scroller.evaluate(el => {
    el.scrollTop = el.scrollHeight - el.clientHeight - 350;
    return el.scrollTop;
  });
  await expect(cards.first()).toHaveAttribute("aria-setsize", "200");
  expect(await scroller.evaluate(el => el.scrollTop)).toBe(top);
});

test("the track grid stays with nearby songs when an edit moves the first visible song", async ({ page }) => {
  const { items, cards, scroller, play } = await loadGrid(page);
  await scrollToMiddleRow(scroller, play(150));
  const [edited] = items.splice(150, 1);
  items.splice(275, 0, { ...edited, title: "Zed" });
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await expect(cards.filter({ hasText: "Song 151" })).toHaveAttribute("aria-posinset", "151");
  await expectRowInPlace(play(151));
});

test("the track grid holds its position while a refresh error appears and clears", async ({ page }) => {
  const { scroller, play } = await loadGrid(page);
  await scrollToMiddleRow(scroller, play(150));
  await page.route(/\/api\/tracks\?/, route =>
    route.fulfill({ status: 503, json: { error: "Server unavailable" } }), { times: 1 });
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await expect(page.locator(".error-banner")).toBeVisible();
  await expectRowInPlace(play(150));
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  await expect(page.locator(".error-banner")).toBeHidden();
  await expectRowInPlace(play(150));
});
