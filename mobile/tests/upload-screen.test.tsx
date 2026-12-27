import { act, type ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import UploadScreen from "../app/(tabs)/(library,browse)/upload";
import { mountHeadless } from "./fixtures/headless-root";

const h = vi.hoisted(() => ({
  actions: {} as Record<string, () => void>,
  text: [] as string[],
  send: vi.fn(),
  feedback: vi.fn(),
}));
vi.mock("react-native", () => ({
  FlatList: ({ ListHeaderComponent }: { ListHeaderComponent: ReactNode }) => {
    h.text = [];
    return ListHeaderComponent;
  },
  View: ({ children }: { children?: ReactNode }) => children,
  Text: ({ children }: { children: string }) => { h.text.push(children); return null; },
  Pressable: ({ accessibilityLabel, onPress }: { accessibilityLabel?: string; onPress: () => void }) => {
    if (accessibilityLabel) h.actions[accessibilityLabel] = onPress;
    return null;
  },
}));
vi.mock("expo-router", () => ({ Stack: { Screen: () => null }, useRouter: () => ({}) }));
vi.mock("expo-document-picker", () => ({
  getDocumentAsync: async () => ({ canceled: false, assets: [{ uri: "file:///test.mp3", name: "test.mp3" }] }),
}));
vi.mock("expo-haptics", () => ({
  selectionAsync: vi.fn(), notificationAsync: h.feedback,
  NotificationFeedbackType: { Success: "success", Error: "error" },
}));
vi.mock("expo-file-system", () => ({ Paths: { cache: { uri: "file:///cache/" } } }));
vi.mock("expo-file-system/legacy", () => ({}));
vi.mock("@music-library/core", async (original) => ({
  ...(await original<typeof import("@music-library/core")>()),
  useAuth: () => ({ me: { role: "user" } }),
  api: { uploadMusic: h.send },
}));
vi.mock("../lib/offline-mode", () => ({ useIsOffline: () => false }));
vi.mock("../components/buttons", () => ({
  PrimaryButton: ({ onPress }: { onPress: () => void }) => { h.actions.upload = onPress; return null; },
}));
vi.mock("../components/empty-state", () => ({ EmptyState: () => null }));
vi.mock("../components/form-field", () => ({}));
vi.mock("../components/segmented-control", () => ({}));
vi.mock("../components/dock/dock-context", () => ({ useBottomDockInset: () => 0 }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ color: {}, radius: {}, space: {} }) }));

let unmount: () => Promise<void>;
beforeEach(async () => {
  vi.clearAllMocks();
  unmount = await mountHeadless(<UploadScreen />);
  await act(async () => h.actions["Pick audio files"]());
});
afterEach(async () => {
  await unmount();
  vi.unstubAllGlobals();
});

it("cancels a mounted upload without reporting completion or buzzing", async () => {
  h.send.mockImplementationOnce((_, __, { signal }: { signal: AbortSignal }) =>
    new Promise((_, reject) => signal.addEventListener("abort", () => reject(new Error("Canceled")))),
  );
  await act(async () => h.actions.upload());
  await act(async () => h.actions["Cancel upload"]());
  expect(h.text).toContain("Upload canceled");
  expect(h.text).not.toContain("Upload complete");
  expect(h.feedback).not.toHaveBeenCalled();
});

it("reports an individual failure even when uploadMusic resolves", async () => {
  h.send.mockResolvedValueOnce([{ file: "test.mp3", inserted: false, error: "quota" }]);
  await act(async () => h.actions.upload());
  expect(h.feedback).toHaveBeenCalledExactlyOnceWith("error");
  expect(h.text).toContain("Upload failed");
  expect(h.text).toContain("1 failed");
});
