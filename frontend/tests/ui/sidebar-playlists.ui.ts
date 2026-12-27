import { expect, type Page } from "playwright/test";
import { playlists } from "./fixtures";
import { go } from "./helpers";
import { mockApi, test } from "./mock-api";

test("a long playlist sidebar scrolls, resizes and tabs through the whole list", async ({ page }) => {
  const { width, height } = page.viewportSize()!;
  const phone = width <= 760;
  const rows = Array.from({ length: 1_000 }, (_, i) => ({
    ...playlists[0], id: `list-${i}`, name: `Playlist ${i}`, cover: { track_id: `art-${i}` },
  }));
  await mockApi(page, { signedIn: true });
  await page.route("**/api/playlists", (route) => route.fulfill({ json: rows }));
  await page.route("**/api/tracks/art-500/cover*", (route) => route.fulfill({ status: 404 }));
  await page.goto("/library");
  if (phone) await page.getByRole("button", { name: "Open navigation" }).click();

  const sidebar = page.locator(".sidebar");
  const scroller = sidebar.locator(".sidebar-playlists");
  const row = (i: number) => scroller.getByRole("link", { name: `Playlist ${i}`, exact: true });
  const all = scroller.getByRole("link", { name: "All playlists" });
  const after = phone
    ? sidebar.getByRole("button", { name: "Add music" })
    : sidebar.getByRole("link", { name: "Admin" });
  const down = sidebar.locator(".sidebar-scroll-arrow-down");
  const up = sidebar.locator(".sidebar-scroll-arrow-up");
  await expect(row(0)).toBeInViewport();
  await expect(up).toBeDisabled();
  await expect(down).toBeEnabled();
  expect(await scroller.getByRole("listitem").count()).toBeLessThan(50);
  await down.dispatchEvent("click");
  await expect(up).toBeEnabled();
  await up.dispatchEvent("click");
  await expect(up).toBeDisabled();

  // Jump far outside the original window while a link still has focus.
  await all.focus();
  await page.keyboard.press("Tab");
  await expect(row(0)).toBeFocused();
  await row(4).focus();
  await scroller.evaluate((el) => { el.scrollTop = 500 * 32 + 72; });
  await expect(row(500)).toBeInViewport();
  await expect(row(500).locator(".cover-art-letter")).toHaveText("P");
  await expect(scroller.locator('[aria-posinset="501"]')).toHaveAttribute("aria-setsize", "1000");
  await expect(row(4)).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(row(5)).toBeFocused();
  await expect(row(5)).toBeInViewport();

  // The next link in reverse order from outside must be the actual last row.
  await after.focus();
  await page.keyboard.press("Shift+Tab");
  await expect(row(999)).toBeFocused();
  await expect(row(999)).toBeInViewport();
  await page.keyboard.press("Shift+Tab");
  await expect(row(998)).toBeFocused();
  await page.keyboard.press("Tab");
  await page.keyboard.press("Tab");
  await expect(after).toBeFocused();

  await scroller.evaluate((el) => { el.scrollTop = el.scrollHeight; });
  await expect(down).toBeDisabled();
  await page.setViewportSize({ width, height: height + 800 });
  await expect(row(977)).toBeInViewport();
  await expect(row(999)).toBeInViewport();
  await all.focus();
  await page.keyboard.press("Tab");
  await expect(row(0)).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(all).toBeFocused();
});

test("the compact rail exposes the current playlist, then refreshes to a short list", async ({ page }) => {
  test.skip(page.viewportSize()!.width <= 760, "The drawer is always expanded.");
  const current = playlists[0];
  const rows = Array.from({ length: 200 }, (_, i) => ({ ...current, id: `list-${i}`, name: `List ${i}` }));
  rows[100] = current;
  await mockApi(page, { signedIn: true });
  await page.route("**/api/playlists", (route) => route.fulfill({ json: rows }));
  await page.goto(`/playlists/${current.id}`);
  await page.getByRole("button", { name: "Collapse sidebar" }).click();
  const sidebar = page.locator(".sidebar");
  const active = sidebar.getByRole("link", { name: current.name });
  await expect(active).toHaveAttribute("aria-current", "page");
  await expect(active).toHaveClass(/active/);
  await expect(active).toHaveAttribute("title", current.name);
  await active.focus();
  await expect(active).toBeInViewport();
  await page.keyboard.press("Shift+Tab");
  await expect(sidebar.getByRole("link", { name: "List 99", exact: true })).toBeFocused();

  rows.splice(3);
  await go(page, "/");
  await expect(sidebar.getByRole("listitem")).toHaveCount(3);
  await expect(sidebar.locator(".sidebar-scroll-arrow-down")).toBeDisabled();
  await expect(sidebar.locator(".sidebar-scroll-arrow-up")).toBeDisabled();
  await expect(sidebar.getByRole("link", { name: "List 2", exact: true })).toBeInViewport();
});

async function openScrolledSidebar(page: Page, count: number, top: number) {
  const rows = Array.from({ length: count }, (_, i) => ({
    ...playlists[0], id: `list-${i}`, name: `Playlist ${i}`,
  }));
  await mockApi(page, { signedIn: true });
  await page.route("**/api/playlists", (route) => route.fulfill({ json: rows }));
  await page.goto("/library");
  const scroller = page.locator(".sidebar-playlists");
  await expect(scroller.locator("ul")).toHaveAttribute("role", "list");
  await expect(scroller.locator("li").first()).toHaveAttribute("aria-setsize", String(count));
  await scroller.evaluate((el, y) => { el.scrollTop = y; }, top);
  await expect(page.locator(".sidebar-scroll-arrow-up")).toBeEnabled();

  // The top edge cuts through one row. Check the same link below the fade
  // stays at the same offset, including that partial row.
  const link = scroller.locator('a[href="/playlists/list-18"]');
  const position = () => link.evaluate((el) => {
    const list = el.closest(".sidebar-playlists")!;
    return { top: list.scrollTop, offset: el.getBoundingClientRect().top - list.getBoundingClientRect().top };
  });
  return { rows, scroller, link, position };
}

for (const count of [40, 200]) {
  test(`the sidebar keeps its place when ${count} playlists refresh`, async ({ page }) => {
    const { rows, scroller, link, position } = await openScrolledSidebar(page, count, 600);
    const { offset } = await position();
    expect(offset).toBeGreaterThan(0);

    rows.unshift({ ...rows[0], id: "new-list", name: "New list" });
    await go(page, "/");
    await expect(scroller.locator("li").first()).toContainText("New list");
    await expect.poll(position).toEqual({ top: 632, offset });

    // Updating a playlist moves it to the front without changing the count.
    await go(page, "/library");
    await expect(page.locator('.nav-item[href="/library"]')).toHaveAttribute("aria-current", "page");
    const desktop = page.viewportSize()!.width > 760;
    if (desktop) await link.focus();
    rows.unshift(rows.pop()!);
    await go(page, "/");
    await expect(scroller.locator("li").first()).toContainText(`Playlist ${count - 1}`);
    await expect.poll(position).toEqual({ top: 664, offset });
    if (desktop) {
      await expect(link).toBeFocused();
      await page.keyboard.press("Tab");
      await expect(scroller.locator('a[href="/playlists/list-19"]')).toBeFocused();
    }
  });

  test(`moving or deleting the top row leaves its neighbors in place in ${count} playlists`, async ({ page }) => {
    const { rows, scroller, position } = await openScrolledSidebar(page, count, 600);
    const { offset } = await position();
    // List 16 is half visible. Updating it moves just that row to the front.
    rows.unshift(rows.splice(16, 1)[0]);
    await go(page, "/");
    await expect(scroller.locator("li").first()).toContainText("Playlist 16");
    await expect.poll(position).toEqual({ top: 600, offset });

    // Remove the row that took its place at the top of the viewport.
    await go(page, "/library");
    await expect(page.locator('.nav-item[href="/library"]')).toHaveAttribute("aria-current", "page");
    rows.splice(16, 1);
    await go(page, "/");
    await expect(scroller.locator("li").first()).toHaveAttribute("aria-setsize", String(count - 1));
    await expect.poll(position).toEqual({ top: 568, offset });
  });

  test(`moving two neighbors keeps the sidebar in place in ${count} playlists`, async ({ page }) => {
    const { rows, scroller, position } = await openScrolledSidebar(page, count, 600);
    const before = await position();
    // Closing the track menu can promote several recently changed playlists at once.
    rows.unshift(...rows.splice(16, 2).reverse());
    await go(page, "/");
    await expect(scroller.locator("li").first()).toContainText("Playlist 17");
    await expect.poll(position).toEqual(before);
  });

  for (const change of ["rename", "insert"]) {
    test(`a playlist ${change} lets the arrow finish scrolling ${count} playlists`, async ({ page }) => {
      await page.emulateMedia({ reducedMotion: "no-preference" });
      const { rows, scroller } = await openScrolledSidebar(page, count, 300);
      if (change === "insert") rows.unshift({ ...rows[0], id: "new-list", name: "Updated" });
      else rows[0].name = "Updated";
      const target = await scroller.evaluate((el) => {
        // Native anchoring can hide an interrupted scroll in short lists.
        el.style.overflowAnchor = "none";
        return Math.round(el.scrollTop + el.clientHeight * 0.8);
      });
      // Hold the response until the arrow starts moving. Check that the
      // refresh took effect before the browser finished scrolling.
      await page.route("**/api/playlists", async (route) => {
        await scroller.evaluate((el) => new Promise<void>((resolve) => {
          el.addEventListener("scroll", () => resolve(), { once: true });
          el.addEventListener("scrollend", () => {
            el.dataset.firstRowAtScrollEnd = el.querySelector("li")?.textContent ?? "";
          }, { once: true });
          el.parentElement!.querySelector<HTMLButtonElement>(".sidebar-scroll-arrow-down")!.click();
        }));
        await route.fulfill({ json: rows });
      }, { times: 1 });
      await go(page, "/");
      await expect(scroller).toHaveAttribute("data-first-row-at-scroll-end", /Updated/);
      expect(await scroller.evaluate((el) => el.scrollTop)).toBe(target);
    });
  }
}

test("the mobile drawer closes when switching library views", async ({ page }) => {
  test.skip(page.viewportSize()!.width > 760, "The navigation drawer only appears on phones.");
  await mockApi(page, { signedIn: true });
  await page.goto("/library");
  await page.getByRole("button", { name: "Open navigation" }).click();
  await page.locator(".sidebar").getByRole("link", { name: "Albums", exact: true }).click();
  await expect(page).toHaveURL(/\/library\?view=albums/);
  await expect(page.locator(".sidebar")).not.toHaveClass(/mobile-open/);
  await expect(page.locator(".mobile-nav-backdrop")).not.toHaveClass(/visible/);
});
