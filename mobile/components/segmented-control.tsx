import { useCallback } from "react";
import NativeSegmentedControl from "@react-native-segmented-control/segmented-control";

interface Option<T extends string> {
  label: string;
  value: T;
}

interface Props<T extends string> {
  options: Option<T>[];
  value: T;
  onChange: (v: T) => void;
  disabled?: boolean;
}

/** The native control provides its own selection haptics. */
export function SegmentedControl<T extends string>({
  options,
  value,
  onChange,
  disabled = false,
}: Props<T>) {
  const values = options.map((o) => o.label);
  const selectedIndex = Math.max(
    0,
    options.findIndex((o) => o.value === value),
  );
  const handleChange = useCallback(
    (e: { nativeEvent: { selectedSegmentIndex: number } }) => {
      const next = options[e.nativeEvent.selectedSegmentIndex];
      if (next) onChange(next.value);
    },
    [options, onChange],
  );

  return (
    <NativeSegmentedControl
      values={values}
      selectedIndex={selectedIndex}
      onChange={handleChange}
      enabled={!disabled}
    />
  );
}
