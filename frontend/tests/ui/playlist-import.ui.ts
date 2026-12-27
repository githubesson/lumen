import { expect } from "playwright/test";
import { checkUI, go, loadedTrack, ready, signedIn } from "./helpers";
import { test } from "./mock-api";
import { playlists } from "./fixtures";

test("import a playlist and review skipped tracks", async ({ page }, testInfo) => {
  await signedIn(page);
  await go(page, "/playlists");
  await page.getByRole("link", { name: "Import playlist" }).click();
  await ready(page, page.getByLabel("Playlist link"));
  await checkUI(page, testInfo);
  await page.getByLabel("Playlist link").fill("https://music.apple.com/us/playlist/pl.test");
  await page.getByRole("switch", { name: "Search TIDAL for missing tracks" }).click();
  await page.getByRole("button", { name: "Preview playlist" }).click();
  await ready(page, page.getByText("1 in library · 0 on TIDAL · 2 skipped"));
  await checkUI(page, testInfo);
  await page.getByRole("button", { name: "Review skipped" }).click();
  await page.getByRole("button", { name: "Include", exact: true }).click();
  await page.getByRole("button", { name: "Find track" }).click();
  await page.getByLabel("Search tracks", { exact: true }).fill(loadedTrack.title);
  await page.getByRole("button", { name: "Search", exact: true }).last().click();
  await ready(page, page.getByRole("button", { name: "Use track" }));
  await checkUI(page, testInfo);
  await page.getByRole("button", { name: "Use track" }).first().click();
  await expect(page.getByText("All tracks included.")).toBeVisible();
  await page.getByRole("button", { name: "Import 3 tracks" }).click();
  await expect(page).toHaveURL(new RegExp("/playlists/" + playlists[0].id + "$"));
});
