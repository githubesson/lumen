import { AppState } from "react-native";
import { scheduleOnUI } from "react-native-worklets";

/**
 * Animations run in a JavaScript engine of their own, and a closed screen's
 * views are freed only once that engine collects garbage. Left alone it
 * hardly ever does: it counts its own small objects, not the native memory
 * behind them, so every closed song list stayed in memory (several MB each).
 * This asks it to collect after a screen closes, when the app goes to the
 * background, and when iOS is short of memory.
 * https://github.com/software-mansion/react-native-reanimated/issues/11501
 */

/** Long enough for the closing animation and a quick second "back". */
export const COLLECT_AFTER_MS = 1000;

interface NavState {
  routes: readonly { key?: string; state?: unknown }[];
}

/** The keys of every open screen, nested ones too. */
export function openScreens(state: unknown, keys = new Set<string>()): Set<string> {
  for (const route of (state as NavState | undefined)?.routes ?? []) {
    if (route.key) keys.add(route.key);
    openScreens(route.state, keys);
  }
  return keys;
}

function collect() {
  scheduleOnUI(() => {
    "worklet";
    (globalThis as { gc?: () => void }).gc?.();
  });
}

interface Navigation {
  addListener: (type: "state", listener: () => void) => () => void;
  isReady: () => boolean;
  getRootState: () => unknown;
}

/** Starts collecting for as long as the app runs. Returns the stop. */
export function freeClosedScreens(navigation: Navigation): () => void {
  // Not ready while the app starts; then the first change fills it in.
  let open = openScreens(navigation.isReady() ? navigation.getRootState() : undefined);
  let timer: ReturnType<typeof setTimeout> | undefined;
  const stopListening = navigation.addListener("state", () => {
    const before = open;
    open = openScreens(navigation.getRootState());
    if ([...before].every((key) => open.has(key))) return;
    clearTimeout(timer);
    timer = setTimeout(collect, COLLECT_AFTER_MS);
  });
  const background = AppState.addEventListener("change", (status) => {
    if (status === "background") collect();
  });
  const shortOfMemory = AppState.addEventListener("memoryWarning", collect);
  return () => {
    clearTimeout(timer);
    stopListening();
    background.remove();
    shortOfMemory.remove();
  };
}
