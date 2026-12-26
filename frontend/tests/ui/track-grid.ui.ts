import { expect, test } from "playwright/test";
import { listItem, tracks } from "./fixtures";
import { expectAllMocked, mockApi } from "./mock-api";

test("the track grid pages through mixed rows and keeps Tab and playback in library order", async ({ page }, testInfo) => {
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
    return route.fulfill({
      json: items.slice(start, start + Number(params.get("limit"))),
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
    await scroller.evaluate(el => { el.scrollTop = el.scrollHeight; });
    await expect(cards.last()).toHaveAttribute("aria-setsize", String(count));
  }
  expect(await cards.count()).toBeLessThan(100);
  await expect(cards.last()).toHaveAttribute("aria-posinset", "303");

  // Compare to full rows with and without a badge. Include the partial last
  // row, and count rows with a badge even when no card in them is mounted.
  await scroller.evaluate(el => { el.scrollTop = 0; });
  const columns = await grid.evaluate(el => getComputedStyle(el).gridTemplateColumns.split(" ").length);
  await expect(play(columns)).toBeAttached();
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

  // Hold a button well away from the first and last rows while its
  // neighbours scroll out of view. Tab should still reach the next song.
  await scroller.evaluate(el => { el.scrollTop = el.scrollHeight / 2; });
  await expect(play(150)).toBeAttached();
  await play(150).focus();
  await scroller.evaluate(el => { el.scrollTop = 0; });
  await expect(play(columns)).toBeAttached();
  await expect(play(150)).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(play(151)).toBeFocused();
  await page.keyboard.press("Enter");
  await page.locator(".player-bar").getByRole("button", { name: "Queue", exact: true }).dispatchEvent("click");
  await expect(page.locator(".queue-pop-pos")).toHaveText("152 / 303");
  expectAllMocked(page, testInfo);
});
