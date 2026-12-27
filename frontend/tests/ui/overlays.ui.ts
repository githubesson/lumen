import { expect, type Page } from "playwright/test";
import { linkedTrackId, tidalAlbum, tidalTrack, tracks } from "./fixtures";
import { checkUI, clickSettings, go, loadedTrack, ready, settle, signedIn } from "./helpers";
import { test } from "./mock-api";

// Overlays open over the library's track list (where `signedIn` leaves the
// app), so their reports also include that page's findings.
test.beforeEach(async ({ page }) => {
  await signedIn(page);
  await ready(page, page.locator("tbody tr"));
  await settle(page);
});

const menuTrack = tracks.find((t) => t.id === "t-al-weather-4")!;
const linkedTrack = tracks.find((t) => t.id === linkedTrackId)!;

async function openContextMenu(page: Page, track: { title: string } = menuTrack) {
  await page.locator("tbody tr").filter({ has: page.getByTitle(track.title, { exact: true }) }).click({ button: "right" });
  const menu = page.getByRole("menu");
  await menu.waitFor();
  return menu;
}

test("dismissing an offscreen Sort menu keeps the scroll position and plays the clicked track", async ({ page }) => {
  const sort = page.getByRole("combobox", { name: "Sort" });
  await sort.click();
  await expect(page.getByRole("listbox")).toBeFocused();
  const scroller = page.locator(".content");
  const target = tracks[15];
  const title = page.locator(".track-title").and(page.getByTitle(target.title, { exact: true }));
  await title.evaluate(el => el.scrollIntoView({ block: "center" }));
  await expect(sort).not.toBeInViewport();
  const scrollTop = await scroller.evaluate(el => el.scrollTop);
  await title.click();
  await expect(sort).toHaveAttribute("aria-expanded", "false");
  expect(await scroller.evaluate(el => el.scrollTop)).toBe(scrollTop);
  await expect(page.locator(".player-bar .np-title")).toHaveText(target.title);
  await expect(page.locator(".player-bar")).toHaveAttribute("data-playing", "true");
});

test("track context menu", async ({ page }, testInfo) => {
  await openContextMenu(page);
  await checkUI(page, testInfo);
});

// Right-clicking a row inside a selection opens the menu for all of it.
test("track selection menu", async ({ page }, testInfo) => {
  await page.getByRole("button", { name: "Select", exact: true }).click();
  const rows = page.locator("tbody tr");
  for (const index of [1, 3, 5]) await rows.nth(index).locator(".track-title").click();
  await rows.nth(3).locator(".track-title").click({ button: "right" });
  const menu = page.getByRole("menu", { name: "3 tracks" });
  await menu.waitFor();
  await expect(menu.getByRole("menuitem", { name: "Export" })).toBeVisible();
  await checkUI(page, testInfo);
});

test("Play preview retries a failed library stream in the share dialog", async ({ page }) => {
  const stream = `**/api/tracks/${menuTrack.id}/stream`;
  await page.route(stream, route => route.fulfill({ status: 503 }), { times: 1 });
  const menu = await openContextMenu(page);
  await menu.getByRole("menuitem", { name: "Share", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Share track" });
  await expect(dialog.getByRole("alert")).toContainText("play this preview");
  const retry = page.waitForRequest(stream);
  await dialog.getByRole("button", { name: "Play preview" }).click();
  await retry;
  await expect(dialog.getByRole("button", { name: "Pause preview" })).toBeVisible();
  await expect(dialog.getByRole("alert")).toHaveCount(0);
});

test("Play preview reloads a TIDAL playlist after a fatal HLS error", async ({ page }) => {
  const track = `**/api/tracks/${encodeURIComponent(tidalTrack.id)}`;
  await page.route(track, route => route.fulfill({
    json: { ...tidalTrack, artists: [], format: "AAC", file_size: 0, favorited: false, has_cover: false },
  }));
  let requests = 0;
  await page.route(`${track}/stream`, route => {
    // A 404 exhausts hls.js retries immediately.
    if (++requests === 1) return route.fulfill({ status: 404 });
    return route.fulfill({
      contentType: "application/vnd.apple.mpegurl",
      body: "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\n/silence.aac\n#EXT-X-ENDLIST\n",
    });
  });
  // 431 silent stereo AAC frames, 1024 samples each at 44.1 kHz.
  await page.route("**/silence.aac", route => route.fulfill({
    contentType: "audio/aac", body: Buffer.from("fff1508001bffc211004608c1c".repeat(431), "hex"),
  }));
  await go(page, `/library?tidalAlbum=${tidalAlbum.id}`);
  const menu = await openContextMenu(page, tidalTrack);
  await menu.getByRole("menuitem", { name: "Share", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Share track" });
  await expect(dialog.getByRole("alert")).toContainText("play this preview");
  await dialog.getByRole("button", { name: "Play preview" }).click();
  await expect(dialog.getByRole("button", { name: "Pause preview" })).toBeVisible();
  expect(requests).toBe(2);
  await expect(dialog.getByRole("alert")).toHaveCount(0);
});

test("share controls fit inside the dialog after adjusting the clip", async ({ page }) => {
  const menu = await openContextMenu(page);
  await menu.getByRole("menuitem", { name: "Share", exact: true }).click();
  const dialog = page.getByRole("dialog", { name: "Share track" });
  await dialog.getByRole("slider", { name: "Move clip window" }).press("ArrowRight");
  const copy = dialog.getByRole("button", { name: "Copy share link" });
  await expect(copy).toBeEnabled();
  await expect(dialog.getByRole("group", { name: "Clip window" })).toBeInViewport({ ratio: 1 });
  for (const button of await dialog.getByRole("button").all()) {
    await expect(button).toBeInViewport({ ratio: 1 });
  }
  let release!: () => void;
  const wait = new Promise<void>((resolve) => { release = resolve; });
  await page.route((url) => url.pathname.endsWith("/share"), async (route) => {
    await wait;
    await route.fallback();
  });
  const buttonColor = await copy.evaluate((el) => getComputedStyle(el).color);
  await copy.click();
  const spinner = dialog.getByRole("status", { name: "Generating" });
  try {
    await expect(spinner).toHaveCSS("width", "14px");
    await expect(spinner).toHaveCSS("color", buttonColor);
  } finally {
    release();
  }
  await expect(spinner).toHaveCount(0);
});

test("track info dialog", async ({ page }, testInfo) => {
  const menu = await openContextMenu(page);
  await menu.getByRole("menuitem", { name: "Song info" }).click();
  const dialog = page.getByRole("dialog");
  await ready(page, dialog.getByText("flac", { exact: false }));
  await expect(dialog).toContainText(menuTrack.title);
  await expect(dialog.getByText("Bit depth", { exact: true })).toBeVisible();
  await expect(dialog.getByText("16-bit", { exact: true })).toBeVisible();
  await checkUI(page, testInfo);
});

// The track and the studio WAV linked with it: the WAV plays, and the two
// files' tags and audio sit side by side.
test("track info dialog with linked files", async ({ page }, testInfo) => {
  const menu = await openContextMenu(page, linkedTrack);
  await menu.getByRole("menuitem", { name: "Song info" }).click();
  const dialog = page.getByRole("dialog");
  await ready(page, dialog.getByRole("button", { name: /^Unlink / }));
  await expect(dialog.getByRole("columnheader")).toHaveText([/Shown/, /Plays/]);
  await expect(dialog.getByText("24-bit", { exact: true })).toBeVisible();
  await checkUI(page, testInfo);
});

// An admin looks for another file of the song in the library.
test("track info link search", async ({ page }, testInfo) => {
  const menu = await openContextMenu(page);
  await menu.getByRole("menuitem", { name: "Song info" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByRole("button", { name: "Link a file" }).click();
  await dialog.getByRole("searchbox", { name: "Find another file of this song" }).fill("a");
  await ready(page, dialog.locator(".version-linker-item").first());
  await checkUI(page, testInfo);
});

// Destructive actions ask in the app's own dialog, never the browser's. The
// menu closes as it opens.
test("confirm dialog", async ({ page }, testInfo) => {
  let nativeDialogs = 0;
  page.on("dialog", (native) => {
    nativeDialogs += 1;
    void native.dismiss();
  });
  const menu = await openContextMenu(page);
  await menu.getByRole("menuitem", { name: "Remove from library" }).click();
  const dialog = page.getByRole("alertdialog", { name: "Remove for everyone?" });
  await ready(page, dialog.getByRole("button", { name: "Remove" }));
  await expect(dialog).toContainText(menuTrack.title);
  await expect(dialog.getByRole("button", { name: "Cancel" })).toBeFocused();
  await expect(page.getByRole("menu")).toHaveCount(0);
  expect(nativeDialogs).toBe(0);
  await checkUI(page, testInfo);
});

// The palette is a Radix modal whose focus trap would pull focus straight
// back out of a dialog opened over it, leaving Enter to run the palette's
// highlighted item underneath. The confirmation must hold the keyboard.
test("confirm dialog over the command palette", async ({ page }) => {
  await page.keyboard.press("ControlOrMeta+k");
  const input = page.locator("[cmdk-input]");
  await input.fill(menuTrack.title);
  const result = page.locator(".cmdk-list [cmdk-item]").filter({ hasText: menuTrack.title }).first();
  await result.click({ button: "right" });
  await page.getByRole("menu").getByRole("menuitem", { name: "Remove from library" }).click();
  const dialog = page.getByRole("alertdialog", { name: "Remove for everyone?" });
  const cancel = dialog.getByRole("button", { name: "Cancel" });
  await expect(cancel).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(dialog.getByRole("button", { name: "Remove" })).toBeFocused();
  await page.keyboard.press("Shift+Tab");
  await expect(cancel).toBeFocused();
  // Answers the dialog. The palette stays up with the search as it was, and
  // focus goes back into it.
  await page.keyboard.press("Enter");
  await expect(dialog).toBeHidden();
  await expect(page.locator("[cmdk-dialog]")).toBeVisible();
  await expect.poll(() => page.evaluate(() => !!document.activeElement?.closest("[cmdk-dialog]"))).toBe(true);
  await expect(input).toHaveValue(menuTrack.title);
  await expect(page.locator(".player-bar")).not.toContainText(menuTrack.title);
});

async function openSettings(page: Page) {
  await clickSettings(page);
  await ready(page, page.getByRole("dialog").getByText("Appearance").first());
  return page.getByRole("dialog");
}

test("settings dialog", async ({ page }, testInfo) => {
  await openSettings(page);
  await checkUI(page, testInfo);
});

test("settings playback section", async ({ page }, testInfo) => {
  const dialog = await openSettings(page);
  await dialog.getByRole("button", { name: "Playback" }).click();
  await ready(page, dialog.getByText("Smooth mix", { exact: true }));
  await checkUI(page, testInfo);
});

test("settings API keys section", async ({ page }, testInfo) => {
  const dialog = await openSettings(page);
  await dialog.getByRole("button", { name: "Connections" }).click();
  await ready(page, dialog.getByText("Home Assistant", { exact: true }));
  await dialog.getByLabel("Key name").fill("Stats script");
  await dialog.getByRole("button", { name: "Create" }).click();
  await ready(page, dialog.getByLabel("New key “Stats script”"));
  await checkUI(page, testInfo);
});

// The key is shown only once: it survives other sections and searches while
// Settings is open, and goes when Settings closes.
test("settings keeps a new key until it closes", async ({ page }) => {
  let dialog = await openSettings(page);
  await dialog.getByRole("button", { name: "Connections" }).click();
  await dialog.getByLabel("Key name").fill("Stats script");
  await dialog.getByRole("button", { name: "Create" }).click();
  const key = dialog.getByLabel("New key “Stats script”");
  await expect(key).toBeVisible();
  await dialog.getByRole("button", { name: "Appearance" }).click();
  await expect(key).toBeHidden();
  await dialog.getByRole("button", { name: "Connections" }).click();
  await expect(key).toHaveValue(/^lumen_/);
  await dialog.getByRole("searchbox").fill("bearer");
  await expect(key).toBeVisible();
  await page.keyboard.press("Escape");
  await page.keyboard.press("Escape");
  await expect(dialog).toBeHidden();
  dialog = await openSettings(page);
  await dialog.getByRole("button", { name: "Connections" }).click();
  await expect(dialog.getByText("Home Assistant", { exact: true })).toBeVisible();
  await expect(dialog.getByLabel("New key “Stats script”")).toHaveCount(0);
});

// A confirm opened from Settings takes Escape and Tab; Settings stays open
// behind it, on the same section.
test("settings confirm keys", async ({ page }) => {
  const dialog = await openSettings(page);
  await dialog.getByRole("button", { name: "Connections" }).click();
  await dialog.getByRole("button", { name: "Revoke" }).first().click();
  const confirm = page.getByRole("alertdialog", { name: "Revoke this API key?" });
  const cancel = confirm.getByRole("button", { name: "Cancel" });
  await expect(cancel).toBeFocused();
  await page.keyboard.press("Tab");
  await expect(confirm.getByRole("button", { name: "Revoke" })).toBeFocused();
  await page.keyboard.press("Tab");
  await expect.poll(() => page.evaluate(() => !!document.activeElement?.closest('[role="alertdialog"]'))).toBe(true);
  await page.keyboard.press("Escape");
  await expect(confirm).toBeHidden();
  await expect(dialog.getByText("Home Assistant", { exact: true })).toBeVisible();
  await expect(dialog.getByRole("button", { name: "Revoke" }).first()).toBeFocused();
  // Revoking moves focus to the next key's button, the opener being gone.
  await dialog.getByRole("button", { name: "Revoke" }).first().click();
  await confirm.getByRole("button", { name: "Revoke" }).click();
  await expect(confirm).toBeHidden();
  await expect(dialog.getByText("Home Assistant", { exact: true })).toBeHidden();
  await expect(dialog.getByRole("button", { name: "Revoke" }).first()).toBeFocused();
  // Settings answers Escape again once the confirm is gone.
  await page.keyboard.press("Escape");
  await expect(dialog).toBeHidden();
});

test("playback error details", async ({ page }, testInfo) => {
  // A library file the server no longer has.
  await page.route(`**/api/tracks/${menuTrack.id}/stream`, (route) =>
    route.fulfill({ status: 410, contentType: "text/plain", body: "file missing on disk" }),
  );
  await page.locator(".track-title").and(page.getByTitle(menuTrack.title, { exact: true })).dispatchEvent("click");
  // A real click: the line must take the pointer, not just the event.
  await page.locator(".player-bar").getByRole("button", { name: "Couldn't play this track." }).click();
  const dialog = page.getByRole("dialog", { name: "Playback error" });
  await ready(page, dialog.getByText("HTTP 410 · file missing on disk"));
  await checkUI(page, testInfo, {
    exceptions: [
      {
        // axe compares the stack under each line of text, the page beneath
        // the popover included. The track's two lines sit over the sidebar
        // and the list's rows, so it gives up.
        selector: '.error-pop-line[data-label="Track"] dd',
        rules: ["text-contrast"],
        reason: "A wrapped line of popover text over the sidebar and the track list, which axe can't resolve. The popover's other lines, in the same style, are measured.",
      },
    ],
  });
});

test("queue popover", async ({ page }, testInfo) => {
  await page.locator(".player-bar").getByRole("button", { name: "Queue", exact: true }).dispatchEvent("click");
  await ready(page, page.locator(".queue-pop").getByText(loadedTrack.title).first());
  await checkUI(page, testInfo);
});

// Rows are placed by a fixed height (ROW_HEIGHT in QueuePopover.tsx) that the
// CSS has to agree with, or they overlap or leave gaps.
test("queue rows sit edge to edge", async ({ page }) => {
  await page.locator(".player-bar").getByRole("button", { name: "Queue", exact: true }).dispatchEvent("click");
  const rows = page.locator(".queue-pop-list .queue-pop-row");
  await ready(page, rows);
  await settle(page);
  const [first, second] = [await rows.nth(0).boundingBox(), await rows.nth(1).boundingBox()];
  expect(first!.height).toBe(40);
  expect(second!.y).toBe(first!.y + first!.height);
});

test("command palette", async ({ page }, testInfo) => {
  await page.keyboard.press("ControlOrMeta+k");
  await ready(page, page.locator(".cmdk-list [cmdk-item]"));
  await checkUI(page, testInfo);
});

test("command palette results with TIDAL down", async ({ page }, testInfo) => {
  const warnings = ["track", "album", "artist"].map((kind) => `TIDAL ${kind} search is unavailable. Try again later.`);
  await page.route(/\/api\/search\?.*sources=tidal/, (route) =>
    route.fulfill({ json: { tracks: [], albums: [], artists: [], sources: ["tidal"], next_offsets: {}, tidal: true, warnings } }));
  await page.keyboard.press("ControlOrMeta+k");
  await page.getByRole("dialog").getByRole("combobox").fill("night");
  await ready(page, page.locator(".cmdk-notice"));
  await expect(page.locator('.cmdk-list [cmdk-item][data-value^="track "]').first()).toBeVisible();
  await checkUI(page, testInfo);
});

// The app is inert while the palette is open; closing it must still return
// focus to whatever opened it.
test("command palette returns focus", async ({ page }) => {
  const search = page.locator(".topbar-search");
  await search.click();
  await page.locator(".cmdk-list [cmdk-item]").first().waitFor();
  await expect(page.locator(".app")).toHaveAttribute("inert", "");
  await page.keyboard.press("Escape");
  await expect(page.locator(".app")).not.toHaveAttribute("inert");
  await expect(search).toBeFocused();
});

test("lyrics panel", async ({ page }, testInfo) => {
  await page.locator(".topbar").getByRole("button", { name: "Toggle lyrics panel" }).click();
  await ready(page, page.locator(".lyrics-sidebar").getByText("the kettle's still warm", { exact: false }));
  await checkUI(page, testInfo);
});

test("phone lyrics drawer closes on Escape and outside taps", async ({ page }) => {
  test.skip(page.viewportSize()!.width > 760, "The panel is a drawer only on phones.");
  const toggle = page.locator(".topbar").getByRole("button", { name: "Toggle lyrics panel" });
  const panel = page.locator(".lyrics-sidebar");
  await toggle.click();
  await expect(panel).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(panel).toBeHidden();
  await toggle.click();
  await expect(panel).toBeVisible();
  // The backdrop, left of the drawer.
  await page.mouse.click(16, page.viewportSize()!.height / 2);
  await expect(panel).toBeHidden();
});
