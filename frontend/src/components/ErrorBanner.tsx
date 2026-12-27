import type { ReactNode } from "react";
import { Button } from "./Button";

/** The error banner uses the --destructive and related theme tokens. */
export default function ErrorBanner({
  message,
  children,
  className,
  onRetry,
}: {
  message?: string;
  children?: ReactNode;
  className?: string;
  onRetry?: () => void;
}) {
  return (
    <div role="alert" className={`error-banner${className ? ` ${className}` : ""}`}>
      {children ?? message}
      {onRetry && (
        <>
          {" "}
          <Button size="sm" onClick={() => onRetry()}>Try again</Button>
        </>
      )}
    </div>
  );
}
