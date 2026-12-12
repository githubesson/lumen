import { Plus } from "lucide-react";
import { Button } from "../../components/Button";
import type { usePinForm } from "./PinCreateForm";
import type { CSSProperties, ReactNode } from "react";

export function AdminSectionTitle({
  as: Tag = "h2",
  id,
  className,
  style,
  children,
}: {
  as?: "h2" | "div";
  id?: string;
  className?: string;
  style?: CSSProperties;
  children: ReactNode;
}) {
  return (
    <Tag
      id={id}
      className={`admin-title ${className ?? ""}`.trim()}
      style={{
        margin: 0,
        ...style,
      }}
    >
      {children}
    </Tag>
  );
}

export function AdminSectionIntro({
  id,
  title,
  description,
  action,
  form,
}: {
  id: string;
  title: string;
  description: string;
  action: string;
  form: ReturnType<typeof usePinForm>;
}) {
  return (
    <div>
      <div className="admin-tools">
        <AdminSectionTitle id={id}>{title}</AdminSectionTitle>
        <Button
          size="sm"
          aria-expanded={form.open}
          disabled={form.adding}
          onClick={form.toggle}
          leadingIcon={!form.open && <Plus className="size-3.5" />}
        >
          {form.open ? "Cancel" : action}
        </Button>
      </div>
      <p className="admin-hint">{description}</p>
    </div>
  );
}
