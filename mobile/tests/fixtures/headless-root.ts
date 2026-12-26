import { act, type ReactNode } from "react";
import { createRoot } from "react-dom/client";
import { vi } from "vitest";

/**
 * Mounts components that render no elements, with their effects and state, on
 * a container that only has to exist. Stubs globals: undo with
 * `vi.unstubAllGlobals` once unmounted.
 */
export async function mountHeadless(ui: ReactNode): Promise<() => Promise<void>> {
  vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
  vi.stubGlobal("window", { HTMLIFrameElement: class {} });
  const listeners = { addEventListener() {}, removeEventListener() {} };
  const container = {
    nodeType: 1, nodeName: "DIV", tagName: "DIV", namespaceURI: "http://www.w3.org/1999/xhtml",
    ownerDocument: { nodeType: 9, ...listeners }, ...listeners,
  };
  const root = createRoot(container as unknown as HTMLElement);
  await act(async () => root.render(ui));
  return () => act(async () => root.unmount());
}

/** Waits for `check` to pass, letting React and React Query run in between. */
export function until(check: () => void) {
  return vi.waitFor(async () => {
    await act(async () => { await new Promise((resolve) => setTimeout(resolve, 1)); });
    check();
  });
}
