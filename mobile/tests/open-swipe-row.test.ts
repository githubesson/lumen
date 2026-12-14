import { expect, it, vi } from "vitest";
import { closeOpenSwipeRow, registerOpenSwipeRow } from "../lib/open-swipe-row";

it("closes only the current open row on a scroll or another row's touch", () => {
  const a = vi.fn();
  const b = vi.fn();
  const detachA = registerOpenSwipeRow(a);
  closeOpenSwipeRow(a);
  expect(a).not.toHaveBeenCalled();
  registerOpenSwipeRow(b);
  expect(a).toHaveBeenCalledOnce();
  detachA();
  closeOpenSwipeRow();
  closeOpenSwipeRow();
  expect(b).toHaveBeenCalledOnce();
});

it("does not close a recycled cell which no longer owns the swipe", () => {
  const close = vi.fn();
  const unregister = registerOpenSwipeRow(close);
  unregister();
  closeOpenSwipeRow();
  expect(close).not.toHaveBeenCalled();
});
