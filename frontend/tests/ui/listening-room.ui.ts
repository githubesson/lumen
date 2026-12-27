import { expect } from "playwright/test";
import { tracks } from "./fixtures";
import { checkUI, signedIn } from "./helpers";
import { test } from "./mock-api";

test("start, end and join a listening room", async ({ page }, testInfo) => {
  await signedIn(page);
  await page.getByRole("button", { name: "Listening room", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Listening room" });
  await expect(dialog.getByLabel("Room code")).toBeVisible();
  await checkUI(page, testInfo);
  await dialog.getByRole("button", { name: "Start a room" }).click();
  await expect(dialog).toContainText("LUMEN234");
  await checkUI(page, testInfo);
  await dialog.getByRole("button", { name: "End room" }).click();
  await dialog.getByLabel("Room code").fill("lumen234");
  await dialog.getByRole("button", { name: "Join" }).click();
  await expect(dialog).toContainText("2 people");
  const bar = page.locator(".player-bar");
  await expect(bar).toContainText(tracks[1].title);
  await expect(bar).toHaveAttribute("data-playing", "true");
  await expect(bar).toContainText(/0:4[0-5]/);
  await checkUI(page, testInfo);
  await dialog.getByRole("button", { name: "Leave room" }).click();
  await expect(dialog.getByLabel("Room code")).toBeVisible();
  await expect(bar).toHaveAttribute("data-playing", "false");
});
