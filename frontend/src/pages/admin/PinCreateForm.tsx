import { useState, type FormEvent, type ReactNode } from "react";
import { Link as LinkIcon } from "lucide-react";
import { errorMessage } from "../../api";
import { Button } from "../../components/Button";
import { Field, TextInput } from "../../components/Field";
import { Select } from "../../components/Select";

export type RootOption = { value: string; label: string; disabled: boolean };
interface CommonPinInput {
  root_path: string;
  destination_subdir: string;
  label: string;
  scan_interval_seconds: number;
}

export function usePinForm({
  rootOptions,
  create,
  reset,
  reload,
  onError,
  failureMessage,
}: {
  rootOptions: RootOption[];
  create: (input: CommonPinInput) => Promise<unknown>;
  reset: () => void;
  reload: () => Promise<unknown>;
  onError: (message: string) => void;
  failureMessage: string;
}) {
  const [rootPath, setRootPath] = useState("");
  const [destinationSubdir, setDestinationSubdir] = useState("");
  const [label, setLabel] = useState("");
  const [scanMinutes, setScanMinutes] = useState("60");
  const [open, setOpen] = useState(false);
  const [adding, setAdding] = useState(false);
  const effectiveRootPath = rootOptions.some((o) => !o.disabled && o.value === rootPath) ? rootPath : "";

  // Folders may arrive after opening. Keep the first choice even if it
  // disappears, so writing to another folder requires explicit selection.
  if (open && !rootPath) {
    const first = rootOptions.find((o) => !o.disabled);
    if (first?.value) setRootPath(first.value);
  }

  const close = () => {
    reset();
    setOpen(false);
    setDestinationSubdir("");
    setLabel("");
    setScanMinutes("60");
  };

  const toggle = () => {
    if (open) {
      close();
      setRootPath("");
    } else {
      setRootPath(effectiveRootPath);
      setOpen(true);
    }
  };

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (adding || !effectiveRootPath) return;
    onError("");
    setAdding(true);
    try {
      await create({
        root_path: effectiveRootPath,
        destination_subdir: destinationSubdir.trim(),
        label: label.trim(),
        scan_interval_seconds:
          Math.max(5, Number.parseInt(scanMinutes, 10) || 60) * 60,
      });
      close();
      await reload();
    } catch (error) {
      onError(errorMessage(error, failureMessage));
    } finally {
      setAdding(false);
    }
  };

  return {
    open,
    toggle,
    rootOptions,
    effectiveRootPath,
    setRootPath,
    destinationSubdir,
    setDestinationSubdir,
    label,
    setLabel,
    scanMinutes,
    setScanMinutes,
    adding,
    submit,
  };
}

export function PinCreateForm({
  form,
  sourceField,
  beforeDestination,
  children,
  submitLabel,
  hasSource,
  fieldMinWidth = 160,
}: {
  form: ReturnType<typeof usePinForm>;
  sourceField: ReactNode;
  beforeDestination?: ReactNode;
  children?: ReactNode;
  submitLabel: string;
  hasSource: boolean;
  fieldMinWidth?: number;
}) {
  if (!form.open) return null;
  return (
    <form onSubmit={form.submit}>
      <fieldset
        disabled={form.adding}
        className="surface"
        style={{ margin: 0, minWidth: 0, padding: 20, display: "grid", gap: 14 }}
      >
        <div
          style={{
            display: "grid",
            gridTemplateColumns: "repeat(auto-fit, minmax(min(100%, 240px), 1fr))",
            gap: 12,
          }}
        >
          {sourceField}
          <Field label="Source folder">
            <Select
              value={form.effectiveRootPath}
              onChange={form.setRootPath}
              options={form.rootOptions}
              placeholder="Select source folder"
              disabled={form.adding || !form.rootOptions.some((o) => !o.disabled)}
            />
          </Field>
        </div>
        <div
          style={{
            display: "grid",
            gridTemplateColumns: `repeat(auto-fit, minmax(${fieldMinWidth}px, 1fr))`,
            gap: 12,
          }}
        >
          {beforeDestination}
          <Field label="Destination subfolder">
            <TextInput
              value={form.destinationSubdir}
              onChange={(e) => form.setDestinationSubdir(e.target.value)}
              placeholder="Relative to source"
            />
          </Field>
          {children}
          <Field label="Every (minutes)">
            <TextInput
              type="number"
              min={5}
              step={5}
              value={form.scanMinutes}
              onChange={(e) => form.setScanMinutes(e.target.value)}
            />
          </Field>
        </div>
        <div
          style={{
            display: "flex",
            alignItems: "end",
            gap: 12,
            flexWrap: "wrap",
          }}
        >
          <div style={{ flex: "1 1 260px" }}>
            <Field label="Label">
              <TextInput
                value={form.label}
                onChange={(e) => form.setLabel(e.target.value)}
                placeholder="Optional display name"
              />
            </Field>
          </div>
          <Button
            type="submit"
            variant="primary"
            leadingIcon={<LinkIcon className="size-4" />}
            disabled={form.adding || !hasSource || !form.effectiveRootPath}
          >
            {form.adding ? "Pinning..." : submitLabel}
          </Button>
        </div>
      </fieldset>
    </form>
  );
}

export function TrackerFields({
  tab,
  setTab,
  primaryArtist,
  setPrimaryArtist,
  tabPlaceholder = "Optional",
}: {
  tab: string;
  setTab: (value: string) => void;
  primaryArtist: string;
  setPrimaryArtist: (value: string) => void;
  tabPlaceholder?: string;
}) {
  return (
    <>
      <Field label="Tab">
        <TextInput
          value={tab}
          onChange={(e) => setTab(e.target.value)}
          placeholder={tabPlaceholder}
        />
      </Field>
      <Field label="Primary artist">
        <TextInput
          value={primaryArtist}
          onChange={(e) => setPrimaryArtist(e.target.value)}
          placeholder="Optional override"
        />
      </Field>
    </>
  );
}
