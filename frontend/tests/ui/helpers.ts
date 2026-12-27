import { mkdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { expect, type Locator, type Page, type TestInfo } from "playwright/test";
import { expectUI } from "lintapple/playwright";
import { mockApi } from "./mock-api";
import { tracks } from "./fixtures";

/** The track the signed-in screens show in the player bar. */
export const loadedTrack = tracks[0];

/** Signed-out visitor: the API answers /me with 401. */
export async function signedOut(page: Page): Promise<void> {
  await mockApi(page, { signedIn: false });
}

/**
 * Signs in as the admin fixture user and leaves a track loaded and paused in
 * the player bar. The player keeps no queue across reloads, so this plays a
 * library row (the stream is generated silence) and later screens are reached
 * with client-side navigation (`go`) rather than `page.goto`.
 */
export async function signedIn(page: Page): Promise<void> {
  await mockApi(page, { signedIn: true });
  await page.goto("/library");
  const title = page.locator(".track-title").and(page.getByTitle(loadedTrack.title, { exact: true }));
  await title.dispatchEvent("click");
  const bar = page.locator(".player-bar");
  await expect(bar).toHaveAttribute("data-has-track", "true");
  // Wait for the stream's length to land, then pause so the clock stands still.
  await expect(bar).toContainText(formatDuration(loadedTrack.duration_ms));
  if ((await bar.getAttribute("data-playing")) === "true") {
    await bar.getByRole("button", { name: "Pause", exact: true }).dispatchEvent("click");
  }
  await expect(bar).toHaveAttribute("data-playing", "false");
  await expect(bar.locator(".np-error")).toHaveCount(0);
}

export async function clickSettings(page: Page) {
  // Below 760px Settings lives in the navigation drawer.
  const topbar = page.locator(".topbar").getByRole("button", { name: "Settings", exact: true });
  if (!(await topbar.isVisible())) {
    await page.getByRole("button", { name: "Open navigation" }).dispatchEvent("click");
  }
  await page.getByRole("button", { name: "Settings", exact: true }).first().dispatchEvent("click");
}

/** In-app navigation that keeps the player's state, like following a link. */
export async function go(page: Page, path: string): Promise<void> {
  await page.evaluate((to) => {
    history.pushState(null, "", to);
    dispatchEvent(new PopStateEvent("popstate"));
  }, path);
}

/**
 * Waits for `content` and for every loading placeholder to go. Content only
 * has to be attached: on a squeezed layout real text can have no width.
 */
export async function ready(page: Page, content: Locator): Promise<void> {
  await content.first().waitFor({ state: "attached" });
  await expect(page.locator(".loading-state, [aria-busy='true']")).toHaveCount(0);
}

/**
 * Waits for the frame to stop changing: covers in view decoded (they fade in
 * once loaded) and every finite animation and transition finished, so
 * opacity and contrast are measured at their resting values.
 */
export async function settle(page: Page): Promise<void> {
  await page.evaluate(async () => {
    const frame = () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    await frame();
    const inView = [...document.images].filter((img) => {
      const r = img.getBoundingClientRect();
      return r.bottom > 0 && r.top < innerHeight && r.right > 0 && r.left < innerWidth;
    });
    await Promise.all(inView.map((img) => img.decode().catch(() => {})));
    await frame();
    await Promise.all(
      document
        .getAnimations()
        .filter((a) => a.effect?.getTiming().iterations !== Infinity)
        .map((a) => a.finished.catch(() => {})),
    );
    await frame();
  });
}

/** A lintapple policy exception, with the reason it is safe. */
export interface PolicyException {
  selector: string;
  rules: string[];
  reason: string;
}

const policy = JSON.parse(readFileSync(new URL("../../ui-policy.json", import.meta.url), "utf8")) as {
  exceptions: PolicyException[];
};

const verifiedTableHeaders: PolicyException = {
  selector: ".table-scroll thead th[data-verified-contrast]",
  rules: ["text-contrast"],
  reason: "Axe errors on sticky headers in scrolling tables. Only labels with verified AA contrast are exempt.",
};

// Axe also errors on fully visible Title cells in a horizontally scrolling table.
// Check their flat colors directly and leave unsupported styles to the audit.
async function checkTableHeaderContrast(page: Page) {
  await page.locator(".table-scroll thead th").evaluateAll((headers) => {
    const canvas = document.createElement("canvas").getContext("2d")!;
    const luminance = (color: string) => {
      // Let the browser convert the theme's OKLCH colors to sRGB.
      canvas.clearRect(0, 0, 1, 1);
      canvas.fillStyle = color;
      canvas.fillRect(0, 0, 1, 1);
      const [r, g, b, alpha] = canvas.getImageData(0, 0, 1, 1).data;
      if (alpha !== 255) return NaN;
      const linear = (v: number) => v <= 0.04045 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4;
      return 0.2126 * linear(r / 255) + 0.7152 * linear(g / 255) + 0.0722 * linear(b / 255);
    };
    for (const header of headers) {
      const scroller = header.closest(".table-scroll")!;
      header.removeAttribute("data-verified-contrast");
      if (scroller.scrollWidth <= scroller.clientWidth || !header.textContent?.trim()) continue;
      const style = getComputedStyle(header);
      const fg = luminance(style.color);
      const bg = luminance(style.backgroundColor);
      const ratio = (Math.max(fg, bg) + 0.05) / (Math.min(fg, bg) + 0.05);
      if (ratio >= 4.5 && style.opacity === "1" && style.backgroundImage === "none") {
        header.setAttribute("data-verified-contrast", "");
      }
    }
  });
}

/**
 * Settles the page, saves a screenshot when LINT_UI_SHOTS names a directory
 * (1440px projects only), then runs lintapple against ui-policy.json plus
 * any `exceptions` this one check needs.
 */
export async function checkUI(
  page: Page,
  testInfo: TestInfo,
  { exceptions = [], state }: { exceptions?: PolicyException[]; state?: string } = {},
): Promise<void> {
  await settle(page);
  const shots = process.env.LINT_UI_SHOTS;
  if (shots && page.viewportSize()?.width === 1440) {
    mkdirSync(shots, { recursive: true });
    const scheme = testInfo.project.name.split(" ").pop();
    const title = state ? `${testInfo.title}-${state}` : testInfo.title;
    const name = `${title.replace(/[^a-z0-9]+/gi, "-").toLowerCase()}-${scheme}.png`;
    await page.screenshot({ path: join(shots, name) });
  }
  const phone = (page.viewportSize()?.width ?? Infinity) <= 760;
  if (phone) await checkTableHeaderContrast(page);
  await expectUI(page, testInfo, {
    ...policy,
    exceptions: [...policy.exceptions, ...exceptions, ...(phone ? [verifiedTableHeaders] : [])],
  });
}

function formatDuration(ms: number): string {
  const total = Math.floor(ms / 1000);
  return `${Math.floor(total / 60)}:${String(total % 60).padStart(2, "0")}`;
}
