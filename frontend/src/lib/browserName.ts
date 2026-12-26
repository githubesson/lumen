// The first match wins: Edge, Opera and Samsung Internet also call themselves
// Chrome, and nearly every browser calls itself Safari.
const BROWSERS: [RegExp, string][] = [
  [/Edg/, "Edge"],
  [/OPR\/|OPT\//, "Opera"],
  [/SamsungBrowser/, "Samsung Internet"],
  [/Firefox|FxiOS/, "Firefox"],
  [/Chrome|CriOS/, "Chrome"],
  [/Safari/, "Safari"],
];

const SYSTEMS: [RegExp, string][] = [
  [/iPhone/, "iPhone"],
  [/iPad/, "iPad"],
  [/Android.*Mobile/, "Android"],
  [/Android/, "tablet"],
  [/Windows/, "Windows"],
  [/Macintosh/, "Mac"],
  [/CrOS/, "ChromeOS"],
  [/Linux/, "Linux"],
];

/**
 * What other devices call a browser in their device picker, such as "Chrome on
 * Windows". `playbackDeviceKind` picks the icon from it, also in installed apps
 * that can't be changed.
 */
export function browserName(
  { userAgent, maxTouchPoints }: Pick<Navigator, "userAgent" | "maxTouchPoints"> = navigator,
): string {
  const find = (names: [RegExp, string][]) =>
    names.find(([pattern]) => pattern.test(userAgent))?.[1];
  let system = find(SYSTEMS);
  // Safari on an iPad says it is a Mac, but no Mac has a touch screen.
  if (system === "Mac" && maxTouchPoints > 1) system = "iPad";
  return system ? `${find(BROWSERS) ?? "Browser"} on ${system}` : "Web";
}

export const BROWSER_NAME = browserName();
