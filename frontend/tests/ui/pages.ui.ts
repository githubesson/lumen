import { expect, type Page } from "playwright/test";
import {
  albums,
  artists,
  pendingInvites,
  playlistTracks,
  playlists,
  tidalAlbum,
  tidalAlbumPartlySaved,
  tidalAlbumSaved,
  tidalArtist,
  tidalArtistId,
} from "./fixtures";
import { deferred } from "../deferred";
import { checkUI, go, ready, signedIn } from "./helpers";
import { fixReplayDate, test } from "./mock-api";

// Every signed-in screen, reached in-app so the player bar keeps its track.
test.beforeEach(async ({ page }) => {
  await signedIn(page);
});

/** Clicks without moving the mouse, so no hover state or tooltip is left behind. */
const press = (page: Page, role: "tab" | "button", name: string | RegExp) =>
  page.getByRole(role, { name }).first().dispatchEvent("click");

const rows = (page: Page) => page.locator("tbody tr");

test("home", async ({ page }, testInfo) => {
  await go(page, "/");
  await ready(page, page.locator(".hero-title"));
  // The whole board, down to Top artists (from the Replay fixture).
  await ready(page, page.locator('[data-panel="artists"] .board-artist').getByText("The Velvet Meridian"));
  await checkUI(page, testInfo);
});

test("home, customizing", async ({ page }, testInfo) => {
  await go(page, "/?customize");
  await ready(page, page.locator('[data-panel="artists"] .board-artist').getByText("The Velvet Meridian"));
  // One panel picked with Move, so both tile states are checked.
  await press(page, "button", "Move Albums");
  await ready(page, page.getByRole("button", { name: "Swap here" }));
  await checkUI(page, testInfo);
});

test("home, panels in roomier slots", async ({ page }, testInfo) => {
  // Jump back in swapped into On repeat's tall slot, where the album's
  // tracks fill the room under its cover; On repeat takes the wide one.
  await go(page, "/?customize");
  await ready(page, page.locator('[data-panel="artists"] .board-artist').getByText("The Velvet Meridian"));
  await press(page, "button", "Move Jump back in");
  await press(page, "button", "Swap here with On repeat (Last 30 days)");
  // Leaving by link rather than Done, which hands focus (and its tooltip)
  // to the top bar's Customize button.
  await go(page, "/");
  await ready(page, page.locator('[data-panel="repeat"] .board-row'));
  // Phones stack the board, so every panel is as tall as it needs.
  if ((page.viewportSize()?.width ?? 0) > 760) {
    await ready(page, page.locator('[data-panel="resume"] .board-row:not(.board-placeholder)'));
  }
  await checkUI(page, testInfo);
});

test("library tracks", async ({ page }, testInfo) => {
  await ready(page, rows(page));
  await checkUI(page, testInfo);
});

test("library tracks grid", async ({ page }, testInfo) => {
  await press(page, "tab", "Grid");
  await ready(page, page.locator(".grid-cards .card"));
  await checkUI(page, testInfo);
});

test("library albums", async ({ page }, testInfo) => {
  await go(page, "/library?view=albums");
  await ready(page, page.getByText(albums[2].title));
  await checkUI(page, testInfo);
});

test("library artists", async ({ page }, testInfo) => {
  await go(page, "/library?view=artists");
  await ready(page, page.getByText(artists[3].name));
  await checkUI(page, testInfo);
});

test("album detail", async ({ page }, testInfo) => {
  const album = albums.find((a) => a.id === "al-postcard")!;
  await go(page, `/library?album=${album.id}`);
  await ready(page, page.getByRole("heading", { name: album.title }));
  await ready(page, rows(page));
  await checkUI(page, testInfo);
});

test("TIDAL album detail", async ({ page }, testInfo) => {
  await go(page, `/library?tidalAlbum=${tidalAlbum.id}`);
  await ready(page, page.getByRole("heading", { name: tidalAlbum.title }));
  await ready(page, rows(page));
  await checkUI(page, testInfo);
});

// TIDAL lists the album explicit, clean and in Dolby Atmos: one tile on the
// artist's page, and a switcher on the album's when opened from there.
test("TIDAL artist detail", async ({ page }, testInfo) => {
  await go(page, `/library?tidalArtist=${tidalArtistId}`);
  await ready(page, page.getByRole("heading", { name: tidalArtist.artist!.name }));
  await ready(page, page.locator(".card").filter({ hasText: "3 versions" }));
  await checkUI(page, testInfo);
});

test("TIDAL album detail, versions", async ({ page }, testInfo) => {
  await go(page, `/library?tidalArtist=${tidalArtistId}&tidalAlbum=${tidalAlbum.id}`);
  await ready(page, page.getByRole("heading", { name: tidalAlbum.title }));
  await ready(page, rows(page));
  await ready(page, page.getByRole("tablist", { name: "Version" }));
  await checkUI(page, testInfo);
});

// The library copy: a quiet link in Details while there's more to download,
// then the actions row's one control once all of it is saved.
test("TIDAL album detail, partly saved", async ({ page }, testInfo) => {
  await go(page, `/library?tidalAlbum=${tidalAlbumPartlySaved.id}`);
  await ready(page, page.getByRole("heading", { name: tidalAlbumPartlySaved.title }));
  await ready(page, rows(page));
  await ready(page, page.locator(".album-sleeve-details").getByRole("button", { name: "Open in library" }));
  await checkUI(page, testInfo);
});

test("TIDAL album detail, saved", async ({ page }, testInfo) => {
  await go(page, `/library?tidalAlbum=${tidalAlbumSaved.id}`);
  await ready(page, page.getByRole("heading", { name: tidalAlbumSaved.title }));
  await ready(page, rows(page));
  await ready(page, page.locator(".album-sleeve-more").getByRole("button", { name: "Open in library" }));
  await checkUI(page, testInfo);
});

test("artist detail", async ({ page }, testInfo) => {
  const artist = artists.find((a) => a.id === "ar-lucien")!;
  await go(page, `/library?artist=${artist.id}`);
  await ready(page, page.getByRole("heading", { name: artist.name }));
  await ready(page, rows(page));
  await checkUI(page, testInfo);
});

test("search results", async ({ page }, testInfo) => {
  await go(page, "/library?q=night&type=all");
  await ready(page, page.getByRole("heading", { name: "Songs" }));
  await expect(page.getByText("Loading more…")).toBeHidden();
  await checkUI(page, testInfo);
});

test("favorites", async ({ page }, testInfo) => {
  await go(page, "/favorites");
  await ready(page, rows(page));
  await checkUI(page, testInfo);
});

test("recent", async ({ page }, testInfo) => {
  await go(page, "/recent");
  await ready(page, rows(page));
  await checkUI(page, testInfo);
});

async function openReplay(page: Page) {
  await fixReplayDate(page);
  await go(page, "/replay");
  await ready(page, page.getByRole("heading", { name: "Also on repeat" }));
}

test("replay", async ({ page }, testInfo) => {
  await openReplay(page);
  await checkUI(page, testInfo);
});

// "Show all" brings back the full table of top tracks across the panel.
test("replay all top tracks", async ({ page }, testInfo) => {
  await openReplay(page);
  await press(page, "button", /^Show all \d+$/);
  await ready(page, page.getByRole("button", { name: "Show fewer" }));
  await ready(page, rows(page));
  await checkUI(page, testInfo);
});

// A month: one bar and one strip cell per day, rather than months and a bar.
test("replay this month", async ({ page }, testInfo) => {
  await openReplay(page);
  await press(page, "tab", "This month");
  await ready(page, page.getByRole("heading", { name: "Every day" }));
  await checkUI(page, testInfo);
});

test("playlists", async ({ page }, testInfo) => {
  await go(page, "/playlists");
  await ready(page, page.locator(".view").getByText(playlists[2].name));
  await checkUI(page, testInfo);
});

const shared = playlists.find((p) => p.id === "pl-sunday-coffee")!;

test("playlist tracks", async ({ page }, testInfo) => {
  await go(page, `/playlists/${shared.id}`);
  // The library table can still be mounted while this route loads. Wait for
  // the playlist's own columns before measuring the sticky header.
  await ready(page, page.getByRole("columnheader", { name: "Added", exact: true }));
  await ready(page, rows(page));
  await checkUI(page, testInfo);
});

test("playlist collaborators", async ({ page }, testInfo) => {
  await go(page, `/playlists/${shared.id}`);
  await ready(page, rows(page));
  await press(page, "tab", /^Collaborators/);
  await ready(page, page.getByText("theo", { exact: true }));
  await checkUI(page, testInfo);
});

test("playlist settings", async ({ page }, testInfo) => {
  await go(page, `/playlists/${shared.id}`);
  await ready(page, rows(page));
  await press(page, "tab", "Settings");
  await ready(page, page.getByRole("textbox", { name: "Name" }));
  await checkUI(page, testInfo);
});

// Confirmations show what they act on as a card: here the playlist's cover,
// name and size.
test("delete playlist confirmation", async ({ page }, testInfo) => {
  await go(page, `/playlists/${shared.id}`);
  // Its own count, not the library rows still showing as it loads: the card
  // is drawn from what has loaded when Delete is pressed.
  const count = `${playlistTracks(shared.id).length} tracks`;
  await ready(page, page.getByText(count, { exact: true }));
  await press(page, "tab", "Settings");
  await press(page, "button", /^Delete$/);
  const dialog = page.getByRole("alertdialog", { name: "Delete this playlist?" });
  await ready(page, dialog.getByText(`${count} · Collaborative`, { exact: true }));
  await checkUI(page, testInfo);
});

test("new playlist", async ({ page }, testInfo) => {
  await go(page, "/playlists/new");
  await ready(page, page.getByRole("heading", { name: "New playlist" }));
  await checkUI(page, testInfo);
});

test("pending invites", async ({ page }, testInfo) => {
  await go(page, "/invites");
  await ready(page, page.getByText(pendingInvites[1].playlist_name));
  await checkUI(page, testInfo);
});

// /admin/library redirects to /admin, whose default section is the library.
test("admin library", async ({ page }, testInfo) => {
  await go(page, "/admin/library");
  await ready(page, page.getByText("/mnt/nas/uploads/lossless").first());
  await expect(page.getByText("Enabled", { exact: true })).toHaveCount(2);
  await checkUI(page, testInfo);
});

test("admin library stays usable while a folder removal checks copies", async ({ page }, testInfo) => {
  const request = deferred<void>();
  await page.route("**/api/admin/library/roots/root-2", async (route) => {
    await request.promise;
    await route.fulfill({ status: 409, json: { error: "Could not verify the backup." } });
  });
  await go(page, "/admin");
  const remove = page.getByRole("button", { name: "Remove /mnt/nas/uploads/lossless" });
  await remove.click();
  await page.getByRole("button", { name: "Remove tracks" }).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(page.getByText("Removing…")).toBeVisible();
  const tabs = page.getByRole("navigation", { name: "Admin section" });
  await tabs.getByText("Users").click();
  await expect(page.getByRole("heading", { name: "Music folders" })).toHaveCount(0);
  await tabs.getByText("Folders").click();
  await expect(remove).toBeDisabled();
  await expect(page.getByRole("button", { name: "Pause /mnt/nas/uploads/lossless" })).toBeDisabled();
  await checkUI(page, testInfo);
  request.resolve();
  await expect(page.getByRole("alert")).toContainText("Could not verify the backup.");
  await expect(remove).toBeEnabled();
});

test("admin audio analysis estimates a run before opting in", async ({ page }) => {
  await go(page, "/admin");
  const section = page.getByRole("region", { name: "Audio analysis" });
  await expect(section.getByRole("status")).toContainText("Test up to 16 tracks");
  await section.getByRole("button", { name: "Test sample" }).click();
  await expect(section.getByRole("button", { name: "Stop test" })).toBeVisible();
  await expect(section.getByRole("status")).toContainText("Testing up to 16 tracks");
  await expect(section.getByRole("status")).toContainText("1 hr 53 min");
  await section.getByRole("button", { name: "Enable analysis" }).click();
  await expect(section.getByRole("status")).toContainText("Analyzing up to 4 tracks at a time · about 1 hr 53 min left");
  await section.getByRole("button", { name: "Pause analysis" }).click();
  await expect(section.getByRole("button", { name: "Resume analysis" })).toBeVisible();
  await expect(section.getByRole("alert")).toHaveCount(0);
});

test("admin TIDAL", async ({ page }, testInfo) => {
  await go(page, "/admin?section=tidal");
  await ready(page, page.getByText("proxy online"));
  await checkUI(page, testInfo);
});

test("admin imports", async ({ page }, testInfo) => {
  await go(page, "/admin?section=imports");
  await ready(page, page.getByText("Velvet Meridian demos"));
  await checkUI(page, testInfo);
});

test("admin table details stay aligned with the value on narrow screens", async ({ page }) => {
  const expectAligned = async (label: string, value: string, detail: string) => {
    const cell = page.locator(`td[data-label="${label}"]`).filter({ hasText: detail });
    const [first, second] = await Promise.all([value, detail].map(async (text) => {
      const line = cell.getByText(text, { exact: true });
      await expect(line).toBeVisible();
      return line.evaluate((el) => el.getBoundingClientRect().left);
    }));
    expect(second).toBe(first);
  };
  await go(page, "/admin");
  await press(page, "button", /Files that failed to import/);
  await expectAligned("Error", "flac: invalid STREAMINFO block", "Failed 4 times");
  await page.getByRole("navigation", { name: "Admin section" }).getByText("TIDAL").click();
  await press(page, "button", /Recent downloads/);
  await expectAligned("Track", "Night Ferry (Live From the Union Chapel, Islington)", "Saint Lucien & The Harbour Lights");
});

test("admin forms clear drafts on cancel", async ({ page }) => {
  await go(page, "/admin");
  await press(page, "button", "Add folder");
  await page.getByLabel("Server path").fill("/music/draft");
  await press(page, "button", "Cancel");
  await press(page, "button", "Add folder");
  await expect(page.getByLabel("Server path")).toHaveValue("");
  await page.getByRole("navigation", { name: "Admin section" }).getByText("Imports").click();
  await press(page, "button", "Add Filen share");
  await page.getByLabel("Filen share URL").fill("https://example.org/share");
  await page.getByLabel("Password", { exact: true }).fill("draft");
  await press(page, "button", "Cancel");
  await press(page, "button", "Add Filen share");
  await expect(page.getByLabel("Filen share URL")).toHaveValue("");
  await expect(page.getByLabel("Password", { exact: true })).toHaveValue("");
});

test("admin tabs support direct links and browser history", async ({ page }) => {
  await go(page, "/admin?section=users");
  const tabs = page.getByRole("navigation", { name: "Admin section" });
  const tab = (name: string) => tabs.getByRole("link", { name, exact: true });
  await expect(tab("Users")).toHaveAttribute("aria-current", "page");
  await tab("Invites").click();
  await expect(page).toHaveURL(/\/admin\?section=invites$/);
  await expect(page.getByRole("heading", { name: "Active invites" })).toBeVisible();
  await tab("Folders").click();
  await expect(page).toHaveURL(/\/admin$/);
  await expect(page.getByRole("heading", { name: "Music folders" })).toBeVisible();
  await page.goBack();
  await expect(tab("Invites")).toHaveAttribute("aria-current", "page");
  await page.goBack();
  await expect(tab("Users")).toHaveAttribute("aria-current", "page");
  await page.goForward();
  await expect(tab("Invites")).toHaveAttribute("aria-current", "page");
});

test("admin users", async ({ page }, testInfo) => {
  await go(page, "/admin/users");
  await ready(page, page.getByText("oskar.lindqvist"));
  await checkUI(page, testInfo);
});

// A person without a picture shows their initials.
test("disable user confirmation", async ({ page }, testInfo) => {
  await go(page, "/admin/users");
  await ready(page, page.getByText("oskar.lindqvist"));
  await press(page, "button", "Disable jonas");
  const dialog = page.getByRole("alertdialog", { name: "Disable this account?" });
  await ready(page, dialog.getByText("jonas", { exact: true }));
  await checkUI(page, testInfo, {
    exceptions: [
      {
        // axe compares the stack under each line of text, the page beneath
        // the modal included. At 1440px the message's two lines sit over
        // different table rows, so it gives up; the same text is measured
        // over other pages in the other confirmation specs.
        selector: ".confirm-message",
        rules: ["text-contrast"],
        reason: "Two lines of modal text over different table rows behind the scrim, which axe can't resolve. The same style is measured in the other confirmation specs.",
      },
    ],
  });
});

test("admin invites", async ({ page }, testInfo) => {
  await go(page, "/admin/invites");
  await ready(page, page.getByRole("heading", { name: "Active invites" }));
  await expect(page.getByRole("button", { name: /^Revoke / })).toBeVisible();
  await checkUI(page, testInfo);
});

// Things without a picture of their own get an icon.
test("revoke invite confirmation", async ({ page }, testInfo) => {
  await go(page, "/admin/invites");
  await ready(page, page.getByRole("heading", { name: "Active invites" }));
  await press(page, "button", /^Revoke /);
  const dialog = page.getByRole("alertdialog", { name: "Revoke this invite?" });
  await ready(page, dialog.getByText("User invite", { exact: true }));
  await checkUI(page, testInfo);
});
