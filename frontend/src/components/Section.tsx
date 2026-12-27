import type { ReactNode } from "react";

export default function Section({
  sub,
  title,
  action,
  className,
  children,
}: {
  sub?: ReactNode;
  title: ReactNode;
  action?: ReactNode;
  className?: string;
  children: ReactNode;
}) {
  return (
    <section className={`section ${className ?? ""}`.trim()}>
      <div className="section-head">
        <div>
          {sub != null && <div className="section-sub">{sub}</div>}
          <div className="section-title">{title}</div>
        </div>
        {action}
      </div>
      {children}
    </section>
  );
}
