import { expect } from "playwright/test";
import { tracks } from "./fixtures";
import { checkUI, ready, signedOut } from "./helpers";
import { silentWav, test } from "./mock-api";

test.beforeEach(async ({ page }) => {
  await signedOut(page);
});

test("login", async ({ page }, testInfo) => {
  await page.goto("/login");
  await ready(page, page.getByRole("heading", { name: "Sign in" }));
  await checkUI(page, testInfo);
});

test("register", async ({ page }, testInfo) => {
  await page.goto("/register?token=lmn_7QxV2pKc9RfT4wZb");
  await ready(page, page.getByRole("heading", { name: "Create account" }));
  await checkUI(page, testInfo);
});

test("shared track", async ({ page }, testInfo) => {
  const track = tracks.find((t) => t.id === "t-al-lanterns-3")!;
  await page.goto(`/shared/track/${track.id}?t=42&d=30&sig=4b1d9e`);
  await ready(page, page.getByRole("heading", { name: track.title }));
  await checkUI(page, testInfo);
});

test("Play preview retries a failed public preview without reloading the page", async ({ page }) => {
  let requests = 0;
  await page.route("**/api/public/previews/**", route => ++requests === 1
    ? route.fulfill({ status: 503 })
    : route.fulfill({ contentType: "audio/wav", body: silentWav(30) }));
  await page.goto(`/shared/track/${tracks[0].id}?t=42&d=30&sig=4b1d9e`);
  await expect(page.getByRole("alert")).toContainText("play this preview");
  await page.getByRole("button", { name: "Play preview" }).click();
  await expect(page.getByRole("button", { name: "Pause preview" })).toBeVisible();
  expect(requests).toBe(2);
  await expect(page.getByRole("alert")).toHaveCount(0);
});
