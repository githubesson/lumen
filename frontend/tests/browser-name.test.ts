import { expect, it } from "vitest";
import { playbackDeviceKind } from "@music-library/core";
import { browserName } from "../src/lib/browserName";

const WEBKIT = "AppleWebKit/605.1.15 (KHTML, like Gecko)";
const BLINK = "AppleWebKit/537.36 (KHTML, like Gecko)";

// Installed apps pick the icon with their own copy of this rule, which can't be
// changed any more.
function installedKind(name: string) {
  if (/ipad|tablet/i.test(name)) return "tablet";
  if (/iphone|android|mobile|phone/i.test(name)) return "phone";
  return /web|browser/i.test(name) ? "web" : "desktop";
}

it.each([
  ["Chrome on Windows", `(Windows NT 10.0; Win64; x64) ${BLINK} Chrome/149.0.0.0 Safari/537.36`, "web", "desktop"],
  ["Edge on Windows", `(Windows NT 10.0; Win64; x64) ${BLINK} Chrome/149.0.0.0 Safari/537.36 Edg/149.0.0.0`, "web", "desktop"],
  ["Opera on Linux", `(X11; Linux x86_64) ${BLINK} Chrome/148.0.0.0 Safari/537.36 OPR/132.0.0.0`, "web", "desktop"],
  ["Firefox on Linux", "(X11; Linux x86_64; rv:150.0) Gecko/20100101 Firefox/150.0", "web", "desktop"],
  ["Safari on Mac", `(Macintosh; Intel Mac OS X 10_15_7) ${WEBKIT} Version/26.1 Safari/605.1.15`, "web", "desktop"],
  ["Chrome on ChromeOS", `(X11; CrOS x86_64 14541.0.0) ${BLINK} Chrome/149.0.0.0 Safari/537.36`, "web", "desktop"],
  ["Browser on Linux", "(X11; Linux x86_64) Something/1.0", "web", "web"],
  ["Safari on iPhone", `(iPhone; CPU iPhone OS 18_7 like Mac OS X) ${WEBKIT} Version/26.1 Mobile/15E148 Safari/604.1`, "phone", "phone"],
  ["Chrome on iPhone", `(iPhone; CPU iPhone OS 18_7 like Mac OS X) ${WEBKIT} CriOS/149.0.0.0 Mobile/15E148 Safari/604.1`, "phone", "phone"],
  ["Firefox on iPhone", `(iPhone; CPU iPhone OS 18_7 like Mac OS X) ${WEBKIT} FxiOS/150.0 Mobile/15E148 Safari/604.1`, "phone", "phone"],
  ["Chrome on Android", `(Linux; Android 10; K) ${BLINK} Chrome/149.0.0.0 Mobile Safari/537.36`, "phone", "phone"],
  ["Samsung Internet on Android", `(Linux; Android 10; K) ${BLINK} SamsungBrowser/29.0 Chrome/136.0.0.0 Mobile Safari/537.36`, "phone", "phone"],
  ["Chrome on tablet", `(Linux; Android 10; K) ${BLINK} Chrome/149.0.0.0 Safari/537.36`, "tablet", "tablet"],
  ["Web", "(PlayStation 5) Something/1.0", "web", "web"],
])("calls the browser %s", (name, userAgent, kind, installed) => {
  expect(browserName({ userAgent: `Mozilla/5.0 ${userAgent}`, maxTouchPoints: 0 })).toBe(name);
  expect(playbackDeviceKind(name)).toBe(kind);
  expect(installedKind(name)).toBe(installed);
});

it("tells an iPad from the Mac it says it is", () => {
  const userAgent = `Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) ${WEBKIT} Version/26.1 Safari/605.1.15`;
  expect(browserName({ userAgent, maxTouchPoints: 5 })).toBe("Safari on iPad");
  expect(playbackDeviceKind("Safari on iPad")).toBe("tablet");
});
