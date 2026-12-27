import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, type ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import ShareTrackScreen from "../app/share-track";
import { qk } from "../lib/query-keys";
import { mountHeadless } from "./fixtures/headless-root";

const h = vi.hoisted(() => ({
  link: vi.fn(),
  alert: vi.fn(),
  copy: vi.fn(),
  share: vi.fn(),
  video: vi.fn(),
  success: vi.fn(),
  change: undefined as ((start: number, duration: number) => void) | undefined,
  actions: {} as Record<string, () => void>,
}));
vi.mock("react-native", () => ({
  View: ({ children }: { children?: ReactNode }) => children,
  ScrollView: ({ children }: { children?: ReactNode }) => children,
  StyleSheet: { create: (styles: unknown) => styles },
  Alert: { alert: h.alert },
  Share: { share: h.share, sharedAction: "sharedAction", dismissedAction: "dismissedAction" },
}));
vi.mock("expo-router", () => ({
  useRouter: () => ({}),
  useLocalSearchParams: () => ({ trackId: "t1" }),
  Stack: { Screen: { Title: () => null }, Toolbar: Object.assign(() => null, { Button: () => null }) },
}));
vi.mock("expo-constants", () => ({ default: { expoConfig: { extra: { instagramAppId: "example" } } } }));
vi.mock("expo-clipboard", () => ({ setStringAsync: h.copy }));
vi.mock("expo-haptics", () => ({ notificationAsync: h.success, NotificationFeedbackType: { Success: "success" } }));
vi.mock("expo-image-picker", () => ({}));
vi.mock("expo-file-system", () => ({
  Paths: {},
  Directory: class { create() {} },
  File: class { static downloadFileAsync = async () => ({ uri: "file:///cache/clip.mp4" }); },
}));
vi.mock("react-native-share", () => ({ default: { open: h.video } }));
vi.mock("react-native-view-shot", () => ({}));
vi.mock("@music-library/core", async (original) => ({
  ...(await original<typeof import("@music-library/core")>()),
  useShareLinkSession: () => ({ ensureUrl: h.link, invalidate: vi.fn() }),
}));
vi.mock("../lib/form-fetch", () => ({}));
vi.mock("../lib/media-files", () => ({}));
vi.mock("../lib/downloads/download-store", () => ({ downloadStore: { subscribe: () => () => {}, trackFor: () => undefined } }));
vi.mock("../lib/offline-mode", () => ({ useIsOffline: () => false }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ color: {}, space: {} }) }));
vi.mock("../components/share/track-header", () => ({ TrackHeader: () => null }));
vi.mock("../components/share/share-link-box", () => ({}));
vi.mock("../components/share/story-background-crop-editor", () => ({}));
vi.mock("../components/share/story-sticker-capture", () => ({ StoryStickerCapture: () => null }));
vi.mock("../components/share/snippet-preview", () => ({
  SnippetPreview: ({ onWindowChange }: { onWindowChange: typeof h.change }) => {
    h.change = onWindowChange;
    return null;
  },
}));
vi.mock("../components/share/story-share-menu-button", () => ({
  StoryShareMenuButton: ({ onGenerated }: { onGenerated: () => void }) => {
    h.actions.story = onGenerated;
    return null;
  },
}));
vi.mock("../components/share/share-action-button", () => ({
  ShareActionButton: ({ label, onPress }: { label: string; onPress: () => void }) => {
    h.actions[label] = onPress;
    return null;
  },
}));

const url = "https://example.invalid/track/t1?t=1&sig=example";
let client: QueryClient;
let unmount: () => Promise<void>;
beforeEach(async () => {
  vi.clearAllMocks();
  h.link.mockResolvedValue(url);
  client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  client.setQueryData(qk.shareTrack("t1"), { id: "t1", title: "Test", duration_ms: 60_000 });
  unmount = await mountHeadless(<QueryClientProvider client={client}><ShareTrackScreen /></QueryClientProvider>);
  await act(async () => h.change!(1, 15));
});
afterEach(async () => {
  await unmount();
  client.clear();
  vi.unstubAllGlobals();
});

it("reports a clipboard failure after a link was created", async () => {
  h.copy.mockRejectedValueOnce(new Error("Unavailable")).mockResolvedValueOnce(false);
  for (let count = 1; count <= 2; count++) {
    await act(async () => h.actions["Copy link"]());
    expect(h.copy).toHaveBeenCalledWith(url);
    expect(h.alert).toHaveBeenCalledTimes(count);
    expect(h.alert.mock.lastCall![0]).toBe("Couldn't copy link");
  }
  expect(h.success).not.toHaveBeenCalled();
});

it("reports an Instagram link failure only once", async () => {
  h.link.mockRejectedValueOnce(new Error("Unavailable"));
  await act(async () => h.actions.story());
  expect(h.alert).toHaveBeenCalledTimes(1);
  expect(h.alert.mock.calls[0][0]).toBe("Couldn't create share link");
});

it.each(["Share link", "Save video"])("acknowledges %s only after confirmation", async (action) => {
  if (action === "Share link") {
    h.share.mockResolvedValueOnce({ action: "dismissedAction" }).mockResolvedValueOnce({ action: "sharedAction" });
  } else {
    h.video.mockResolvedValueOnce({ success: false, dismissedAction: true }).mockResolvedValueOnce({ success: true });
  }
  await act(async () => h.actions[action]());
  expect(h.success).not.toHaveBeenCalled();
  await act(async () => h.actions[action]());
  expect(h.success).toHaveBeenCalledExactlyOnceWith("success");
  expect(h.alert).not.toHaveBeenCalled();
});
