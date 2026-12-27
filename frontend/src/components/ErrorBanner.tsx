import type { ReactNode } from "react";

/** The error banner uses the --destructive and related theme tokens. */
export default function ErrorBanner({
  message,
  children,
  className,
}: {
  message?: string;
  children?: ReactNode;
  className?: string;
}) {
  return (
    <div role="alert" className={`error-banner${className ? ` ${className}` : ""}`}>
      {children ?? message}
    </div>
  );
}
