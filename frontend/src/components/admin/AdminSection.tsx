import type { CSSProperties, ReactNode } from "react";
import clsx from "clsx";
import { AdminSectionTitle } from "../../pages/admin/AdminSectionTitle";

interface AdminSectionProps {
  title?: ReactNode;
  titleId?: string;
  children: ReactNode;
  className?: string;
  style?: CSSProperties;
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
  className,
  style,
  surface = false,
}: AdminSectionProps) {
  return (
    <section
      className={clsx(surface ? "surface" : undefined, className)}
      style={{
        display: "grid",
        gap: 14,
        ...(surface ? { padding: 20 } : null),
        ...style,
      }}
    >
      {title != null && (
        <AdminSectionTitle id={titleId} style={{ margin: 0 }}>
          {title}
        </AdminSectionTitle>
      )}
      {children}
    </section>
  );
}
