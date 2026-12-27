import type { ReactNode } from "react";
import { AdminSectionTitle } from "../../pages/admin/AdminSectionTitle";

interface AdminSectionProps {
  title: ReactNode;
  titleId?: string;
  children: ReactNode;
  surface?: boolean;
}

/**
 * Admin sections share a heading style and spacing. Use `surface` for forms
 * that need a separate background.
 */
export default function AdminSection({
  title,
  titleId,
  children,
  surface = false,
}: AdminSectionProps) {
  return (
    <section
      className={surface ? "surface" : undefined}
      style={{
        display: "grid",
        gap: 14,
        padding: surface ? 20 : undefined,
      }}
    >
      <AdminSectionTitle id={titleId}>{title}</AdminSectionTitle>
      {children}
    </section>
  );
}
