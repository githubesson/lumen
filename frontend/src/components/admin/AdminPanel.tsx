import type { ReactNode } from "react";

export default function AdminPanel({ children }: { children: ReactNode }) {
  return <div className="admin-section-wrap">{children}</div>;
}
