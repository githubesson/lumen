import { vi } from "vitest";

// jsdom reports no client rects, which makes the Tab trap skip every control.
export function stubDialogLayout() {
  Element.prototype.scrollIntoView = vi.fn();
  vi.spyOn(HTMLElement.prototype, "getClientRects").mockReturnValue([new DOMRect()] as unknown as DOMRectList);
}
