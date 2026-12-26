import { expect, test, type Page } from "playwright/test";
import { playlists, tracks } from "./fixtures";
import { mockApi } from "./mock-api";

const rows = Array.from({ length: 128 }, (_, i) => ({
  ...playlists[2], id: `mix-${i}`, name: `Mix ${i}`, cover: { track_id: `art-${i}` },
}));

async function openLibrary(page: Page, count = rows.length) {
  await mockApi(page, { signedIn: true });
  await page.route("**/api/playlists", (route) => route.fulfill({
    json: [{ ...playlists[0], effective_role: "viewer" }, ...rows.slice(0, count)],
  }));
  await page.route("**/api/tracks/art-64/cover*", (route) => route.fulfill({ status: 404 }));
  await page.goto("/library");
}

test("playlist focus survives scrolling away and crossing the rendered range", async ({ page }) => {
  await openLibrary(page);
  const track = page.locator(".table-tracks tbody tr").first();
  await track.locator(".track-title").click({ button: "right" });
  const menu = page.getByRole("menu");
  const list = menu.getByRole("group", { name: "Add to playlist" });
  const item = (i: number) => list.locator(`[aria-posinset="${i + 1}"]`);
  await expect(item(0)).toBeEnabled();
  await expect(item(0)).toHaveAttribute("aria-setsize", "128");
  await expect(item(0)).toHaveAccessibleName("Mix 0 jonas");
  expect(await list.getByRole("menuitem").count()).toBeLessThan(50);

  await page.keyboard.press("End");
  await expect(menu.locator(".ctx-foot button").last()).toBeFocused();
  await page.keyboard.press("ArrowUp");
  await expect(item(127)).toBeFocused();
  await expect(item(127)).toBeInViewport();
  for (let n = 0; n < 30; n++) await page.keyboard.press("ArrowUp");
  await expect(item(97)).toBeFocused();
  await list.evaluate((el) => { el.scrollTop = el.scrollHeight / 2; });
  await expect(item(64)).toBeInViewport();
  await expect(item(64).locator(".cover-art-letter")).toHaveText("M");
  await expect(item(65).locator("img")).toHaveAttribute("data-loaded", "true");
  await expect(item(97)).toBeFocused();
  await page.keyboard.press("ArrowDown");
  await expect(item(98)).toBeFocused();
  await expect(item(98)).toBeInViewport();
  await page.keyboard.press("Home");
  await expect(menu.getByRole("menuitem", { name: "Play", exact: true })).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(menu).toHaveCount(0);
  await expect(track.locator(".idx-play")).toBeFocused();
});

test("multiple adds keep their destinations and skip completed rows after scrolling", async ({ page }) => {
  await openLibrary(page);
  const adds: { path: string; ids: string[] }[] = [];
  await page.route("**/api/playlists/*/tracks", (route) => {
    const req = route.request();
    adds.push({ path: new URL(req.url()).pathname, ids: req.postDataJSON().track_ids });
    return route.fulfill({ status: 204 });
  });
  await page.getByRole("button", { name: "Select", exact: true }).click();
  const titles = page.locator(".table-tracks tbody .track-title");
  await titles.nth(0).click();
  await titles.nth(1).click();
  await titles.nth(0).click({ button: "right" });
  const list = page.getByRole("group", { name: "Add 2 tracks to playlist" });
  const item = (i: number) => list.locator(`[aria-posinset="${i + 1}"]`);
  await expect(item(0)).toBeEnabled();
  await list.evaluate((el) => { el.scrollTop = el.scrollHeight / 2; });
  await expect(item(66)).toBeInViewport();
  const top = await list.evaluate((el) => el.scrollTop);
  await item(66).click();
  await expect(item(66).locator(".lucide-check")).toBeVisible();
  expect(await list.evaluate((el) => el.scrollTop)).toBe(top);
  await page.keyboard.press("End");
  await expect(item(127)).toBeFocused();
  await page.keyboard.down("Enter");
  await expect(item(127).locator(".lucide-check")).toBeVisible();
  // Only an explicit ArrowDown should wrap to Play.
  await page.keyboard.down("Enter");
  await page.keyboard.up("Enter");
  await expect(item(127)).toBeFocused();
  await page.keyboard.press("ArrowDown");
  await expect(page.getByRole("menuitem", { name: "Play", exact: true })).toBeFocused();
  await page.keyboard.press("Home");
  await page.keyboard.press("ArrowDown");
  await expect(item(0)).toBeFocused();
  await page.keyboard.press("End");
  await expect(item(126)).toBeFocused();
  await list.evaluate((el) => { el.scrollTop = el.scrollHeight / 2; });
  await expect(item(66)).toBeDisabled();
  await item(65).click();
  await expect(item(65).locator(".lucide-check")).toBeVisible();
  expect(adds).toEqual([66, 127, 65].map((i) => ({
    path: `/api/playlists/mix-${i}/tracks`, ids: [tracks[0].id, tracks[1].id],
  })));
  await page.keyboard.press("Escape");
  await expect(list).toHaveCount(0);
});

async function holdFirstAdd(page: Page, result: "success" | "failure") {
  const adds: string[] = [];
  let release!: () => void;
  const pending = new Promise<void>((resolve) => { release = resolve; });
  await page.route("**/api/playlists/*/tracks", async (route) => {
    adds.push(new URL(route.request().url()).pathname);
    if (adds.length === 1) {
      await pending;
      if (result === "failure") return route.abort("connectionreset");
    }
    return route.fulfill({ status: 204 });
  });
  return { adds, release };
}

for (const { count, index } of [{ count: 5, index: 4 }, { count: 128, index: 1 }]) {
  test(`a second Enter after adding to Mix ${index} of ${count} leaves the menu on that playlist`, async ({ page }) => {
    await openLibrary(page, count);
    const { adds, release } = await holdFirstAdd(page, "success");
    const track = page.locator(".table-tracks tbody tr").first();
    await track.locator(".track-title").click({ button: "right" });
    const menu = page.getByRole("menu");
    const list = menu.getByRole("group", { name: "Add to playlist" });
    const target = list.getByRole("menuitem").filter({ has: page.getByText(`Mix ${index}`, { exact: true }) });
    await expect(target).toBeEnabled();
    await target.focus();
    await page.keyboard.press("Enter");
    await expect(target).toBeDisabled();
    if (count === 128) {
      await list.hover();
      await page.mouse.wheel(0, 800);
      await expect(list.getByText("Mix 30", { exact: true })).toBeInViewport();
    }
    const top = await list.evaluate((el) => el.scrollTop);
    release();
    await expect(target.locator(".lucide-check")).toBeAttached();
    expect(await list.evaluate((el) => el.scrollTop)).toBe(top);
    // A separate press after success must not add to the next playlist or open Edit.
    await page.keyboard.press("Enter");
    await expect(target).toBeFocused();
    await expect(target).toBeDisabled();
    await page.keyboard.press("Tab");
    await expect(menu).toHaveCount(0);
    await expect(track.locator(".idx-play")).toBeFocused();
    expect(adds).toEqual([`/api/playlists/mix-${index}/tracks`]);
  });
}

for (const interruption of ["scroll", "window blur"]) {
  test(`Enter retries the same playlist after a ${interruption} during a failed add`, async ({ page }) => {
    await openLibrary(page, interruption === "scroll" ? 128 : 5);
    const { adds, release } = await holdFirstAdd(page, "failure");
    await page.locator(".table-tracks tbody .track-title").first().click({ button: "right" });
    const menu = page.getByRole("menu");
    const list = menu.getByRole("group", { name: "Add to playlist" });
    const item = (i: number) => list.getByRole("menuitem").filter({ has: page.getByText(`Mix ${i}`, { exact: true }) });
    const target = item(1);
    await expect(target).toBeEnabled();
    await menu.getByRole("menuitem", { name: "Song info" }).focus();
    await page.keyboard.press("ArrowDown");
    await page.keyboard.press("ArrowDown");
    await expect(target).toBeFocused();
    await page.keyboard.press("Enter");
    await expect(target).toBeDisabled();
    await expect(target).toBeFocused();
    if (interruption === "scroll") {
      await list.hover();
      await page.mouse.wheel(0, 800);
      await expect(item(30)).toBeInViewport();
    } else {
      // Switching windows sends focusout and focusin without changing
      // the active element in this document. Headless tabs don't do this.
      await page.evaluate(() => {
        for (const type of ["focusout", "focusin"]) {
          document.activeElement!.dispatchEvent(new FocusEvent(type, { bubbles: true }));
        }
      });
    }
    await expect(target).toBeFocused();
    await page.keyboard.press("Enter");
    release();
    await expect(menu.getByRole("alert")).toBeVisible();
    await expect(target).toBeFocused();
    await expect(target).toBeInViewport();
    await page.keyboard.press("Enter");
    await expect(target.locator(".lucide-check")).toBeVisible();
    await expect(target).toBeFocused();
    await page.keyboard.press("ArrowDown");
    await expect(item(2)).toBeFocused();
    await page.keyboard.press("ArrowUp");
    await expect(item(0)).toBeFocused();
    expect(adds).toEqual(["/api/playlists/mix-1/tracks", "/api/playlists/mix-1/tracks"]);
  });
}

test("a refresh that starts windowing keeps the scrolled playlists visible", async ({ page }) => {
  await openLibrary(page, 50);
  await expect(page.locator(".sidebar-playlist").first()).toBeAttached();
  let release!: () => void;
  const refresh = new Promise<void>((resolve) => { release = resolve; });
  await page.route("**/api/playlists", async (route) => {
    await refresh;
    await route.fulfill({ json: rows.slice(0, 51) });
  });

  await page.locator(".table-tracks tbody .track-title").first().click({ button: "right" });
  const list = page.getByRole("group", { name: "Add to playlist" });
  const middle = list.getByRole("menuitem").filter({ hasText: "Mix 28" });
  await expect(middle).toBeDisabled();
  await list.evaluate((el) => { el.scrollTop = 750; });
  await expect(middle).toBeInViewport();
  release();
  await expect(list.getByRole("menuitem").first()).toBeEnabled();
  await expect(middle).toBeInViewport();
  await expect(middle).toHaveAttribute("aria-setsize", "51");
  expect(await list.evaluate((el) => el.scrollTop)).toBe(750);
});
