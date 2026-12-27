import { expect } from "playwright/test";
import { checkUI, go, ready, signedIn, loadedTrack } from "./helpers";
import { test } from "./mock-api";

test.beforeEach(async ({ page }) => {
  await signedIn(page);
});

test("Discover includes mixes and recent radio seeds", async ({ page }, testInfo) => {
  await go(page, "/discover");
  await ready(page, page.getByRole("link", { name: "Daily Mix 1" }));
  await expect(page.getByRole("link", { name: "Release Radar" })).toBeVisible();
  await checkUI(page, testInfo);
});

test("Release Radar opens a playable list", async ({ page }, testInfo) => {
  await go(page, "/discover");
  await page.getByRole("link", { name: "Release Radar" }).click();
  await ready(page, page.locator("tbody tr"));
  await expect(page.getByRole("button", { name: "Play mix" })).toBeEnabled();
  await page.getByRole("button", { name: "Check TIDAL" }).click();
  await expect(page.getByText("1 more release from TIDAL")).toBeVisible();
  await expect(page.locator(".mix-art .cover-art").first()).toBeVisible();
  await checkUI(page, testInfo);
});

test("Song radio opens from the track menu and plays its seed", async ({ page }, testInfo) => {
  await page.locator("tbody tr").first().click({ button: "right" });
  await page.getByRole("menuitem", { name: "Go to song radio" }).click();
  await ready(page, page.getByRole("heading", { name: loadedTrack.title }));
  await checkUI(page, testInfo);
  await page.getByRole("button", { name: "Start radio" }).click();
  await expect(page.locator(".player-bar")).toHaveAttribute("data-playing", "true");
});
