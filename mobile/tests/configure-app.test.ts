import { execFileSync } from "node:child_process";
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { expect, it } from "vitest";

function configure(eas: object, ascAppId: string) {
  // The script resolves both config files relative to itself.
  const root = mkdtempSync(join(tmpdir(), "lumen-configure-"));
  try {
    mkdirSync(join(root, "scripts"));
    const script = join(root, "scripts/configure-app.mjs");
    copyFileSync(new URL("../scripts/configure-app.mjs", import.meta.url), script);
    writeFileSync(join(root, "app.json"), JSON.stringify({ expo: {} }));
    writeFileSync(join(root, "eas.json"), JSON.stringify(eas));
    writeFileSync(join(root, "answers.json"), JSON.stringify({ ascAppId }));
    execFileSync(process.execPath, [script, "--from", "answers.json"], { cwd: root });
    return JSON.parse(readFileSync(join(root, "eas.json"), "utf8"));
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
}

it.each([
  ["456", { ascAppId: "456" }],
  ["-", {}],
  ["", {}],
] as const)("changes only the production App Store ID for answer %j", (answer, expected) => {
  const eas = {
    submit: {
      preview: { ios: { ascAppId: "789" } },
      production: {
        android: { track: "internal" },
        ios: { ascAppId: "123", appleTeamId: "TEAM" },
      },
    },
  };
  const result = configure(eas, answer);
  expect(result).toEqual({
    submit: {
      preview: eas.submit.preview,
      production: {
        android: eas.submit.production.android,
        ios: { appleTeamId: "TEAM", ...expected },
      },
    },
  });
});

it("creates missing submission settings only when setting an ID", () => {
  expect(configure({}, "123")).toEqual({ submit: { production: { ios: { ascAppId: "123" } } } });
  expect(configure({}, "-")).toEqual({});
});
