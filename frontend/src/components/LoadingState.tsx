export default function LoadingState({
  label = "Loading…",
  className,
}: {
  label?: string;
  className?: string;
}) {
  return (
    <div className={`loading-state mono${className ? ` ${className}` : ""}`}>
      {label}
    </div>
  );
}
