import { createRequire } from "node:module";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

const require = createRequire(import.meta.url);
const plugin = require("../plugins/withCarPlay.js") as {
  transformAppDelegate(contents: string): string;
  applyCarPlayInfoPlist(
    infoPlist: Record<string, unknown>,
  ): Record<string, any>;
  applyCarPlayPodfileProperties(
    properties: Record<string, unknown>,
  ): Record<string, unknown>;
};

const fixturePath = fileURLToPath(
  new URL("./fixtures/AppDelegate.expo-sdk-57.swift", import.meta.url),
);
const expoAppDelegate = readFileSync(fixturePath, "utf8");

describe("withCarPlay AppDelegate transform", () => {
  it("creates one retained, scene-independent Expo runtime host", () => {
    const transformed = plugin.transformAppDelegate(expoAppDelegate);

    expect(transformed).toContain("internal import LumenCarPlay");
    expect(transformed).toContain(
      "class AppDelegate: ExpoAppDelegate, LumenReactRuntimeHosting",
    );
    expect(transformed).toContain("private var reactRootViewController");
    expect(transformed).toContain("guard !reactRuntimeStarted else { return }");
    expect(transformed).toMatch(
      /func connectPhoneScene\([^{]+\{\s+dispatchPrecondition\(.*\)\s+ensureReactRuntimeStarted\(\)/,
    );
    expect(transformed).toContain("in: nil");
    expect(transformed).toContain("rootView.frame = UIScreen.main.bounds");
    expect(transformed).toContain('NSSelectorFromString("synchronouslyWaitFor:")');
    expect(transformed).toContain("surfaceProtocol.stage.rawValue & 8");
    expect(transformed).toContain("UIWindow(windowScene: windowScene)");
    expect(transformed).not.toContain("UIWindow(frame:");
    expect(transformed).toContain(
      "let controller = super.createRootViewController()",
    );
    expect(transformed).toContain("override func bundleURL() -> URL?");
    expect(transformed).toContain("RCTLinkingManager.application");
    expect(
      transformed.match(/ExpoReactNativeFactory\(delegate:/g),
    ).toHaveLength(1);
  });

  it("writes complete generated markers and is idempotent", () => {
    const transformed = plugin.transformAppDelegate(expoAppDelegate);

    expect(transformed).toContain(
      "// @generated begin withCarPlay runtime state",
    );
    expect(transformed).toContain(
      "// @generated end withCarPlay runtime launch",
    );
    expect(transformed).toContain(
      "// @generated end withCarPlay runtime host delegate hook",
    );
    expect(plugin.transformAppDelegate(transformed)).toBe(transformed);
  });

  it("fails clearly when Expo's template is unknown", () => {
    const unknown = expoAppDelegate.replace(
      "factory.startReactNative(",
      "factory.launchReactNative(",
    );

    expect(() => plugin.transformAppDelegate(unknown)).toThrow(
      /could not recognize Expo's React startup block.*template may have changed/i,
    );
  });

  it("rejects partial generated output instead of compounding it", () => {
    expect(() =>
      plugin.transformAppDelegate(
        `${expoAppDelegate}\n// @generated begin withCarPlay runtime host`,
      ),
    ).toThrow(/incomplete generated runtime-host block/i);
  });

  it("does not mistake the delegate hook for a removed runtime host", () => {
    const output = plugin.transformAppDelegate(expoAppDelegate);
    const missingHost = output.replace(
      /^  \/\/ @generated begin withCarPlay runtime host$[\s\S]*?^  \/\/ @generated end withCarPlay runtime host$/m,
      "",
    );
    expect(missingHost).toContain("runtime host delegate hook");
    expect(missingHost).not.toContain("func ensureReactRuntimeStarted()");
    expect(() => plugin.transformAppDelegate(missingHost)).toThrow(/incomplete generated/i);
  });

  it.each([
    "  var reactNativeFactory: RCTReactNativeFactory?",
    "import ReactAppDependencyProvider",
    "class ReactNativeDelegate: ExpoReactNativeFactoryDelegate {",
    "  // Linking API",
  ])("rejects a changed or duplicated insertion point %s", (anchor) => {
    const changed = expoAppDelegate.replace(anchor, anchor.startsWith(" ") ? anchor.slice(1) : anchor + " ");
    const duplicated = expoAppDelegate.replace(anchor, anchor + "\n" + anchor);
    expect(() => plugin.transformAppDelegate(changed)).toThrow(/template may have changed/i);
    expect(() => plugin.transformAppDelegate(duplicated)).toThrow(/template may have changed/i);
  });

  it("rejects missing generated markers and preserves the import upgrade", () => {
    const output = plugin.transformAppDelegate(expoAppDelegate);
    const legacy = output.replace("internal import LumenCarPlay", "import LumenCarPlay");
    expect(plugin.transformAppDelegate(legacy)).toBe(output);
    for (const marker of output.split("\n").filter((line) => line.includes("withCarPlay"))) {
      expect(() => plugin.transformAppDelegate(output.replace(marker + "\n", ""))).toThrow(/incomplete generated/i);
    }
  });

  it.each([
    "    ensureReactRuntimeStarted()",
    "  var reactNativeFactory: RCTReactNativeFactory?",
    "internal import LumenCarPlay",
  ])("rejects a missing %s even when generated markers remain", (line) => {
    const output = plugin.transformAppDelegate(expoAppDelegate);
    const incomplete = output.replace(line + "\n", "");
    expect(() => plugin.transformAppDelegate(incomplete)).toThrow(/incomplete generated/i);
  });
});

describe("withCarPlay Podfile properties", () => {
  it("builds React Native from source so CarPlay scene safety patches are compiled", () => {
    const result = plugin.applyCarPlayPodfileProperties({
      "ios.deploymentTarget": "16.4",
      "ios.buildReactNativeFromSource": "false",
    });

    expect(result).toEqual({
      "ios.deploymentTarget": "16.4",
      "ios.buildReactNativeFromSource": "true",
    });
  });
});

describe("withCarPlay scene manifest", () => {
  it("preserves unrelated scenes and emits exactly one Lumen scene per role", () => {
    const CARPLAY_ROLE = "CPTemplateApplicationSceneSessionRoleApplication";
    const PHONE_ROLE = "UIWindowSceneSessionRoleApplication";
    const existingCarScene = {
      UISceneConfigurationName: "Another-CarPlay-Configuration",
    };
    const existingPhoneScene = {
      UISceneConfigurationName: "Another-Phone-Configuration",
    };
    const original = {
      UIApplicationSceneManifest: {
        UISceneConfigurations: {
          [CARPLAY_ROLE]: [existingCarScene],
          [PHONE_ROLE]: [existingPhoneScene],
          OtherRole: [{ UISceneConfigurationName: "Keep-Me" }],
        },
      },
    };

    const once = plugin.applyCarPlayInfoPlist(original);
    const twice = plugin.applyCarPlayInfoPlist(once);
    const manifest = twice.UIApplicationSceneManifest;
    const configurations = manifest.UISceneConfigurations;

    expect(manifest.UIApplicationSupportsMultipleScenes).toBe(true);
    expect(configurations.OtherRole).toEqual([
      { UISceneConfigurationName: "Keep-Me" },
    ]);
    expect(configurations[CARPLAY_ROLE]).toEqual([
      existingCarScene,
      {
        UISceneClassName: "CPTemplateApplicationScene",
        UISceneConfigurationName: "Lumen-CarPlay",
        UISceneDelegateClassName: "LumenCarPlaySceneDelegate",
      },
    ]);
    expect(configurations[PHONE_ROLE]).toEqual([
      existingPhoneScene,
      {
        UISceneClassName: "UIWindowScene",
        UISceneConfigurationName: "Lumen-Phone",
        UISceneDelegateClassName: "LumenPhoneSceneDelegate",
      },
    ]);
  });

  it("injects the optional build variable as Expo Dev Client's default URL", () => {
    expect(plugin.applyCarPlayInfoPlist({}).DEV_CLIENT_DEFAULT_LAUNCHER_URL).toBe(
      "$(LUMEN_DEV_LAUNCH_URL)",
    );
    expect(
      plugin.applyCarPlayInfoPlist({
        DEV_CLIENT_DEFAULT_LAUNCHER_URL: "http://metro.example:8081",
      }).DEV_CLIENT_DEFAULT_LAUNCHER_URL,
    ).toBe("http://metro.example:8081");
  });
});
