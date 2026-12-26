import { act, useState } from "react";
import { beforeEach, expect, it, vi } from "vitest";
import { callById, callableCount, useCallFromUI } from "../lib/use-call-from-ui";
import { mountHeadless } from "./fixtures/headless-root";

const sent = vi.hoisted(() => ({ calls: [] as { fn: (...args: unknown[]) => void; args: unknown[] }[] }));
vi.mock("react-native-worklets", () => ({
  // Like the real one, runs later than the worklet that asked.
  scheduleOnRN: (fn: (...args: unknown[]) => void, ...args: unknown[]) => sent.calls.push({ fn, args }),
}));

const deliver = () => sent.calls.splice(0).forEach(({ fn, args }) => fn(...args));

beforeEach(() => {
  sent.calls = [];
});

it("calls the latest function, and nothing once the component is gone", async () => {
  const heard: string[] = [];
  let fromUI: (word: string) => void = () => {};
  const seen = new Set<unknown>();
  let rename: (name: string) => void = () => {};
  function Row() {
    const [name, setName] = useState("first");
    rename = setName;
    fromUI = useCallFromUI((word: string) => heard.push(name + ":" + word));
    seen.add(fromUI);
    return null;
  }
  const unmount = await mountHeadless(<Row />);
  expect(callableCount()).toBe(1);
  fromUI("a");
  // What crosses over is the shared function, never the component's own.
  expect(sent.calls[0].fn).toBe(callById);
  deliver();

  await act(async () => rename("second"));
  fromUI("b");
  deliver();
  expect(heard).toEqual(["first:a", "second:b"]);
  // The worklet itself stays the same, so gestures aren't rebuilt.
  expect(seen.size).toBe(1);

  fromUI("late");
  await unmount();
  vi.unstubAllGlobals();
  deliver();
  expect(heard).toHaveLength(2);
  expect(callableCount()).toBe(0);
});
