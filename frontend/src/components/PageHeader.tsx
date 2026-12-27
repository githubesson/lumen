import type { ReactNode } from "react";

export default function PageHeader({
  title,
  count,
  actions,
}: {
  title: ReactNode;
  count?: ReactNode;
  actions?: ReactNode;
}) {
  return (
    <header className="page-header">
      <h1 className="page-title">{title}</h1>
      {count != null && <div className="mono page-count">{count}</div>}
      <div style={{ flex: 1 }} />
      {actions}
    </header>
  );
}
