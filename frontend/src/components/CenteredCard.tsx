import type { ReactNode } from "react";
import BrandMark from "./BrandMark";

interface Props {
  title: string;
  intro?: ReactNode;
  children: ReactNode;
}

export default function CenteredCard({ title, intro, children }: Props) {
  return (
    <div className="auth-wrap">
      <div className="auth-card" data-ui-container="" data-ui-stack="">
        <div
          style={{
            display: "flex",
            flexDirection: "column",
            alignItems: "center",
            gap: 12,
            textAlign: "center",
            marginBottom: 24,
            position: "relative",
          }}
        >
          <BrandMark />
          <div>
            <h1
              style={{
                fontSize: 24,
                fontWeight: 600,
                letterSpacing: "-0.02em",
                margin: 0,
                color: "var(--foreground)",
              }}
            >
              {title}
            </h1>
            {intro && (
              <p
                style={{
                  marginTop: 6,
                  fontSize: 14,
                  color: "var(--muted-foreground)",
                }}
              >
                {intro}
              </p>
            )}
          </div>
        </div>
        <div style={{ position: "relative" }}>{children}</div>
      </div>
    </div>
  );
}
