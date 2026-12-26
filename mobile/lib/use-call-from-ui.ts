import { useCallback, useLayoutEffect, useState } from "react";
import { scheduleOnRN } from "react-native-worklets";

type Call = (...args: unknown[]) => void;

const calls = new Map<number, Call>();
let lastId = 0;

/** Exported for tests. */
export function callById(id: number, args: unknown[]) {
  calls.get(id)?.(...args);
}

/** How many mounted components can be called. For tests. */
export function callableCount() {
  return calls.size;
}

/**
 * Lets a gesture or animation call a component's function. Returns a worklet
 * that calls the latest `call`, and does nothing once the component is gone.
 *
 * Use it instead of `scheduleOnRN(call)` in anything that mounts more than
 * once. The library holds a function passed that way for as long as the
 * worklet using it exists. A component's own function leads back to that
 * worklet, so neither is ever freed, and a closed list stays in memory with
 * all its views. Here the worklet knows only a number and `callById`.
 * https://github.com/software-mansion/react-native-reanimated/issues/11145
 */
export function useCallFromUI<Args extends unknown[]>(
  call: (...args: Args) => void,
): (...args: Args) => void {
  const [id] = useState(() => (lastId += 1));
  useLayoutEffect(() => {
    calls.set(id, call as unknown as Call);
    return () => {
      calls.delete(id);
    };
  }, [call, id]);
  return useCallback(
    (...args: Args) => {
      "worklet";
      scheduleOnRN(callById, id, args);
    },
    [id],
  );
}
