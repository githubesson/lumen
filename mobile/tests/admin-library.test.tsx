import { act, Fragment, useLayoutEffect, type ReactElement, type ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ApiError, type MusicRoot } from "@music-library/core";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import AdminLibraryScreen from "../app/(tabs)/(settings)/admin-library";
import { qk } from "../lib/query-keys";
import { mountHeadless, until } from "./fixtures/headless-root";

type Control = {
  accessibilityLabel: string;
  disabled: boolean;
  onPress: () => void;
  children: ReactElement<{ children: string }>;
};
const h = vi.hoisted(() => ({
  user: "admin",
  controls: new Map<string, Control>(),
  alert: vi.fn(),
  remove: vi.fn(),
  list: vi.fn(),
  changed: vi.fn(),
}));

vi.mock("react-native", () => {
  function Control(props: Control) {
    useLayoutEffect(() => {
      h.controls.set(props.accessibilityLabel, props);
      return () => { h.controls.delete(props.accessibilityLabel); };
    });
    return null;
  }
  return {
    FlatList: ({ data, renderItem }: {
      data: MusicRoot[];
      renderItem: (row: { item: MusicRoot }) => ReactNode;
    }) => data.map((item) => <Fragment key={item.path}>{renderItem({ item })}</Fragment>),
    Alert: { alert: h.alert },
    Platform: { select: () => "monospace" },
    Pressable: Control,
    Switch: Control,
    StyleSheet: { create: (styles: unknown) => styles },
    Text: () => null,
    View: ({ children }: { children: ReactNode }) => children,
  };
});
vi.mock("expo-router", () => ({ Stack: { Screen: () => null }, useRouter: () => ({}) }));
vi.mock("expo-haptics", () => ({}));
vi.mock("../components/empty-state", () => ({ EmptyState: () => null }));
vi.mock("../components/header-buttons", () => ({}));
vi.mock("../components/primitives", () => ({ Card: ({ children }: { children: ReactNode }) => children }));
vi.mock("../theme/theme", () => ({ useTheme: () => ({ color: {}, space: {} }) }));
vi.mock("@music-library/core", async (original) => ({
  ...(await original<typeof import("@music-library/core")>()),
  api: { listMusicRoots: h.list, deleteMusicRoot: h.remove, rescanStatus: async () => ({ running: false }) },
  libraryChanged: { emit: h.changed },
  useAuth: () => ({ me: { id: h.user } }),
  watchSession: () => {
    const user = h.user;
    return () => user !== h.user;
  },
}));

const roots: MusicRoot[] = ["Jazz", "Rock"].map((label) => ({
  id: label.toLowerCase(), path: "/" + label, label, enabled: true, exists: true, primary: false,
}));
let client: QueryClient;
let unmount: () => Promise<void>;
function mount() {
  return mountHeadless(<QueryClientProvider client={client}><AdminLibraryScreen /></QueryClientProvider>);
}

beforeEach(async () => {
  vi.resetAllMocks();
  h.user = "admin";
  client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(qk.adminMusicRoots, roots);
  unmount = await mount();
});
afterEach(async () => {
  await unmount();
  client.clear();
  vi.unstubAllGlobals();
});

function confirm(name: string, choice: string) {
  const button = h.controls.get(`Remove ${name}`)!;
  expect(button.disabled).toBe(false);
  button.onPress();
  const options: { text: string; onPress: () => void }[] = h.alert.mock.lastCall![2];
  return options.find(({ text }) => text === choice)!.onPress;
}

function expectRemoving(name: string) {
  const button = h.controls.get(`Removing ${name}`)!;
  expect(button.disabled).toBe(true);
  expect(button.children.props.children).toBe("Removing…");
  expect(h.controls.get(`Watch ${name}`)?.disabled).toBe(true);
}

it("keeps each removal disabled across navigation and suppresses duplicate confirmations", async () => {
  const jazz = Promise.withResolvers<{ deleted_tracks: number }>();
  const rock = Promise.withResolvers<{ deleted_tracks: number }>();
  h.remove.mockReturnValueOnce(jazz.promise).mockReturnValueOnce(rock.promise);
  const purge = confirm("Jazz", "Remove and purge");
  await act(async () => { purge(); purge(); });
  await until(() => expectRemoving("Jazz"));
  expect(h.remove).toHaveBeenCalledExactlyOnceWith("jazz", { purge: true });
  expect(h.controls.get("Watch Rock")?.disabled).toBe(false);

  await unmount();
  unmount = await mount();
  expectRemoving("Jazz");
  h.controls.get("Removing Jazz")!.onPress();
  expect(h.alert).toHaveBeenCalledOnce();
  await act(async () => confirm("Rock", "Keep tracks")());
  await until(() => expectRemoving("Rock"));
  expectRemoving("Jazz");
  expect(h.remove).toHaveBeenLastCalledWith("rock", { purge: false });

  // A slow list refresh should never bring back an enabled Remove button.
  const refresh = Promise.withResolvers<MusicRoot[]>();
  h.list.mockReturnValueOnce(refresh.promise).mockResolvedValueOnce([]);
  await act(async () => jazz.resolve({ deleted_tracks: 4 }));
  await until(() => expect(h.controls.has("Watch Jazz")).toBe(false));
  expect(h.list).toHaveBeenCalledOnce();
  expect(h.changed).toHaveBeenCalledOnce();
  expectRemoving("Rock");
  await act(async () => refresh.resolve([roots[1]]));
  await act(async () => rock.resolve({ deleted_tracks: 0 }));
  await until(() => expect(h.controls.size).toBe(0));
  expect(h.changed).toHaveBeenCalledOnce();
});

it("reports failure and lets the admin retry after returning to the screen", async () => {
  const removal = Promise.withResolvers<never>();
  h.remove.mockReturnValueOnce(removal.promise).mockResolvedValueOnce({ deleted_tracks: 0 });
  h.list.mockResolvedValueOnce([roots[1]]);
  await act(async () => confirm("Jazz", "Keep tracks")());
  await unmount();
  unmount = await mount();
  expectRemoving("Jazz");
  await act(async () => removal.reject(new ApiError(503, "Drive unavailable")));
  await until(() => expect(h.controls.get("Watch Jazz")?.disabled).toBe(false));
  expect(h.alert).toHaveBeenLastCalledWith("Couldn't remove music root", "Drive unavailable");
  await act(async () => confirm("Jazz", "Keep tracks")());
  await until(() => expect(h.controls.has("Watch Jazz")).toBe(false));
  expect(h.remove).toHaveBeenCalledTimes(2);
  expect(h.changed).not.toHaveBeenCalled();
});

it("ignores a late failure after the account's query cache was cleared", async () => {
  const removal = Promise.withResolvers<never>();
  h.remove.mockReturnValueOnce(removal.promise);
  await act(async () => confirm("Jazz", "Remove and purge")());
  await unmount();
  client.clear();
  client.setQueryData(qk.adminMusicRoots, roots);
  unmount = await mount();
  await act(async () => removal.reject(new ApiError(503, "Drive unavailable")));
  expect(h.alert).toHaveBeenCalledOnce();
  expect(h.controls.get("Remove Jazz")?.disabled).toBe(false);
});

it("does not carry a pending removal or late result into another account", async () => {
  const removal = Promise.withResolvers<{ deleted_tracks: number }>();
  h.remove.mockReturnValueOnce(removal.promise);
  await act(async () => confirm("Jazz", "Remove and purge")());
  await unmount();
  h.user = "second-admin";
  unmount = await mount();
  expect(h.controls.get("Remove Jazz")?.disabled).toBe(false);
  await act(async () => removal.resolve({ deleted_tracks: 4 }));
  expect(client.getQueryData(qk.adminMusicRoots)).toEqual(roots);
  expect(h.list).not.toHaveBeenCalled();
  expect(h.changed).not.toHaveBeenCalled();
});
