import { createRequire } from "node:module";
import { expect, it } from "vitest";

const require = createRequire(import.meta.url);
type Podfile = { modResults: { contents: string } };
type Workaround = (config: object) => {
  mods: { ios: { podfile: (input: Podfile) => Promise<Podfile> } };
};
const swift = require("../plugins/withExpoModulesCoreSwiftWorkaround") as Workaround;
const mmkv = require("../plugins/withMMKVCoreAnnexKWorkaround") as Workaround;

it.each([
  { name: "Swift", first: swift, second: mmkv },
  { name: "MMKV", first: mmkv, second: swift },
])("preserves both Podfile fixes across prebuilds with $name registered first", async ({ first, second }) => {
  const postInstall = "react_native_post_install(\n  installer,\n  config[:reactNativePath],\n)";
  const { podfile } = second(first({})).mods.ios;
  const apply = async (contents: string) =>
    (await podfile({ modResults: { contents } })).modResults.contents;
  const result = await apply(postInstall);
  expect(result.startsWith(postInstall)).toBe(true);
  expect(result).toContain("build_settings['SWIFT_VERSION'] = '5.10'");
  expect(result).toContain("__STDC_WANT_LIB_EXT1__=1");
  expect(await apply(result)).toBe(result);
});

it.each([
  { name: "ExpoModulesCore Swift", plugin: swift },
  { name: "MMKVCore Annex K", plugin: mmkv },
])("reports the missing insertion point for $name", async ({ name, plugin }) => {
  const { podfile } = plugin({}).mods.ios;
  await expect(podfile({ modResults: { contents: "unknown" } })).rejects.toThrow(
    `Cannot add ${name} workaround`,
  );
});
