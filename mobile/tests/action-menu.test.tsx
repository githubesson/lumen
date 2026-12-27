import { type ReactNode } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, expect, it, vi } from "vitest";
import { showActionMenu } from "../lib/action-menu";
import * as swiftUI from "../components/optional-swift-ui";
import { PlaylistMoreMenu, SortMenuButton } from "../components/playlists/playlist-detail-header";
import type { ThemeTokens } from "../theme/theme";

const h = vi.hoisted(() => ({
  probe: vi.fn(),
  alert: vi.fn(),
  dialog: vi.fn(),
  press: () => {},
  save: vi.fn(),
  remove: vi.fn(),
  auto: vi.fn(),
  autoEnabled: false,
  offline: false,
  retained: 0,
  onDelete: vi.fn(),
}));
vi.mock("expo-modules-core", () => ({ requireOptionalNativeModule: h.probe }));
vi.mock("react-native", () => ({
  Platform: { OS: "android" },
  Alert: { alert: h.alert },
  TurboModuleRegistry: {
    getEnforcing(name: string) {
      expect(name).toBe("DialogManagerAndroid");
      return { getConstants: () => ({ buttonClicked: "buttonClicked" }), showAlert: h.dialog };
    },
  },
  Pressable: ({ onPress }: { onPress: () => void }) => {
    h.press = onPress;
    return null;
  },
  View: ({ children }: { children: ReactNode }) => children,
}));
vi.mock("expo-haptics", () => ({ impactAsync: vi.fn(), ImpactFeedbackStyle: { Medium: "medium" } }));
vi.mock("expo-symbols", () => ({ SymbolView: () => null }));
vi.mock("../components/cached-artwork", () => ({}));
vi.mock("../components/cover-art", () => ({}));
vi.mock("../lib/offline-mode", () => ({ useIsOffline: () => h.offline }));
vi.mock("../lib/downloads", () => ({
  autoDownloadStore: { removePlaylist: h.remove, setEnabled: h.auto },
  downloadStore: { downloadPlaylist: h.save },
  useAutoDownload: () => h.autoEnabled,
  usePlaylistDownload: (tracks: unknown[], id: string) => {
    expect(id).toBe("p");
    return { status: "downloaded", downloaded: tracks.length, total: tracks.length, retained: h.retained };
  },
}));

const theme = { scheme: "light", color: {} } as ThemeTokens;
const tracks = ["a", "b"].map((id) => ({ id, title: id, duration_ms: 10 }));
const menu = (rows = tracks) => renderToStaticMarkup(
  <PlaylistMoreMenu
    theme={theme} playlistId="p" playlistName="Road" tracks={rows} trigger={<span />}
    canSeeCollaborators canEditDetails canEdit canDelete deletePending={false}
    reorderActive={false} onToggleReorder={vi.fn()} onOpenCollaborators={vi.fn()}
    onDelete={h.onDelete} onEdit={vi.fn()}
  />,
);

function choose(label: string) {
  const [dialog, , select] = h.dialog.mock.lastCall!;
  const index = dialog.items.indexOf(label);
  expect(index).toBeGreaterThanOrEqual(0);
  select("buttonClicked", index);
}

beforeEach(() => {
  vi.clearAllMocks();
  h.offline = false;
  h.retained = 0;
  h.autoEnabled = false;
});

it("skips the SwiftUI probe on Android even when ExpoUI is installed", () => {
  h.probe.mockReturnValue({});
  expect(swiftUI.getOptionalSwiftUI()).toBeNull();
  expect(h.probe).not.toHaveBeenCalled();
});

it.each([3, 4])("shows all %i enabled Android versions and ignores Cancel and dismissal", (count) => {
  const picked = vi.fn();
  const items = ["a", "b", "c", "d", "e"].slice(0, count + 1).map((label) => ({
    label, disabled: label === "b", onPress: () => picked(label),
  }));
  showActionMenu({ title: "Version", message: "Mix", items });
  expect(h.alert).not.toHaveBeenCalled();
  const [dialog, , select] = h.dialog.mock.lastCall!;
  const enabled = ["a", "c", "d", "e"].slice(0, count);
  expect(dialog).toMatchObject({ items: enabled, buttonNegative: "Cancel" });
  expect(dialog).not.toHaveProperty("message");
  expect(dialog.title).toContain("Mix");
  select("dismissed");
  select("buttonClicked", -2);
  expect(picked).not.toHaveBeenCalled();
  choose(enabled[count - 1]);
  expect(picked).toHaveBeenCalledWith(enabled[count - 1]);
});

it("keeps a short alert when the enabled Android choices fit with Cancel", () => {
  showActionMenu({ title: "Version", items: [
    { label: "A", onPress: vi.fn() },
    { label: "B", onPress: vi.fn(), disabled: true },
    { label: "C", onPress: vi.fn() },
  ] });
  expect(h.dialog).not.toHaveBeenCalled();
  expect(h.alert.mock.lastCall![2]).toMatchObject([{ text: "A" }, { text: "C" }, { text: "Cancel" }]);
});

it("keeps Plays, collaborators and Delete reachable on Android", () => {
  const onSelect = vi.fn();
  renderToStaticMarkup(
    <SortMenuButton theme={theme} sortKey="custom" sortAsc onSelect={onSelect} onToggleDirection={vi.fn()} />,
  );
  h.press();
  choose("Plays");
  expect(onSelect).toHaveBeenCalledWith("plays");
  menu();
  h.press();
  expect(h.dialog.mock.lastCall![0].items).toContain("Collaborators");
  choose("Delete playlist");
  expect(h.onDelete).toHaveBeenCalledOnce();
});

it.each([0, 1])("offers a local save with %i of two shared tracks retained", (retained) => {
  h.retained = retained;
  h.offline = true;
  menu();
  h.press();
  choose("Download playlist");
  expect(h.save).toHaveBeenCalledWith("p", tracks, { playlistName: "Road" });
  expect(h.remove).not.toHaveBeenCalled();
});

it("confirms removal and stops automatic downloads for the playlist", () => {
  h.retained = 2;
  h.autoEnabled = true;
  menu();
  h.press();
  choose("Remove download…");
  const [, message, buttons] = h.alert.mock.lastCall!;
  expect(message).toMatch(/auto-download/i);
  expect(h.remove).not.toHaveBeenCalled();
  buttons[1].onPress();
  expect(h.remove).toHaveBeenCalledWith("p");
});

it.each(["fallback", "SwiftUI"])("allows disabling auto-download for an empty offline playlist in %s", (kind) => {
  h.offline = true;
  h.autoEnabled = true;
  const button = vi.fn();
  if (kind === "SwiftUI") {
    const container = ({ children }: { children: ReactNode }) => children;
    vi.spyOn(swiftUI, "getOptionalSwiftUI").mockReturnValue({
      Menu: container, Host: container, Divider: () => null, RNHostView: container,
      Button: (props: unknown) => { button(props); return null; },
    } as unknown as swiftUI.SwiftUIComponents);
  }
  try {
    menu([]);
    if (kind === "SwiftUI") {
      const auto = button.mock.calls.find(([props]) => props.label === "Auto-download new tracks")![0];
      expect(auto.modifiers).toEqual([swiftUI.swiftDisabled(false)]);
      auto.onPress();
    } else {
      h.press();
      choose("Turn off auto-download");
    }
    expect(h.auto).toHaveBeenCalledWith("p", false, expect.anything());
  } finally {
    vi.restoreAllMocks();
  }
});
