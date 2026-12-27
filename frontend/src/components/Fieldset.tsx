import type { CSSProperties, ReactNode } from "react";

interface FieldsetProps {
  legend: ReactNode;
  children: ReactNode;
  style?: CSSProperties;
}

/**
 * Borderless fieldset with the project's standard eyebrow legend.
 * Used for grouped radio/card options like visibility or upload scope.
 */
export default function Fieldset({
  legend,
  children,
  style,
}: FieldsetProps) {
  return (
    <fieldset
      style={{
        border: 0,
        padding: 0,
        margin: 0,
        display: "grid",
        gap: 8,
        ...style,
      }}
    >
      <legend
        className="eyebrow"
        style={{
          padding: 0,
          marginBottom: 4,
        }}
      >
        {legend}
      </legend>
      {children}
    </fieldset>
  );
}
