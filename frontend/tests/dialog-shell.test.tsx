import { useState } from "react";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { DialogShell, isDialogShellOpen } from "../src/components/DialogShell";
import { Select } from "../src/components/Select";
import { stubDialogLayout } from "./dialog-layout";

beforeEach(stubDialogLayout);
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

function Harness({ nested = false }: { nested?: boolean }) {
  const [open, setOpen] = useState(false);
  const [innerOpen, setInnerOpen] = useState(false);
  return (
    <>
      <button type="button" onClick={() => setOpen(true)}>
        Open
      </button>
      <DialogShell open={open} title="Outer" onClose={() => setOpen(false)}>
        <div>
          <button type="button">First</button>
          <button type="button" onClick={() => setInnerOpen(true)}>
            Last
          </button>
          {/* Tab skips it, so it mustn't count as the end of the cycle. */}
          <button type="button" tabIndex={-1}>
            Skipped
          </button>
        </div>
      </DialogShell>
      {nested && (
        <DialogShell open={innerOpen} title="Inner" onClose={() => setInnerOpen(false)}>
          <div>
            <button type="button">Inner button</button>
          </div>
        </DialogShell>
      )}
    </>
  );
}

it("takes focus on open, keeps Tab inside, and hands focus back on Escape", async () => {
  render(<Harness />);
  const opener = screen.getByRole("button", { name: "Open" });
  opener.focus();
  fireEvent.click(opener);

  const dialog = await screen.findByRole("dialog");
  await waitFor(() => expect(dialog.contains(document.activeElement)).toBe(true));

  // Tab from the last control wraps to the first (the header's close button).
  screen.getByRole("button", { name: "Last" }).focus();
  fireEvent.keyDown(document.activeElement!, { key: "Tab" });
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Close" }));

  fireEvent.keyDown(document.activeElement!, { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(document.activeElement).toBe(opener);
});

it("closes only the innermost dialog on Escape", async () => {
  render(<Harness nested />);
  fireEvent.click(screen.getByRole("button", { name: "Open" }));
  await screen.findByRole("dialog");
  const last = screen.getByRole("button", { name: "Last" });
  last.focus();
  fireEvent.click(last);
  await waitFor(() => expect(screen.getAllByRole("dialog")).toHaveLength(2));
  await waitFor(() =>
    expect(document.activeElement?.closest('[role="dialog"]')).toBe(
      screen.getAllByRole("dialog")[1],
    ),
  );

  fireEvent.keyDown(document.activeElement!, { key: "Escape" });
  await waitFor(() => expect(screen.getAllByRole("dialog")).toHaveLength(1));
  expect(screen.getByRole("dialog")).toHaveProperty("textContent", expect.stringContaining("Outer"));
  // Focus goes back to the control in the outer dialog that opened the inner one.
  expect(document.activeElement).toBe(last);
});

it("keeps Tab inside when it leaves an open Select that is the last control", async () => {
  function WithSelect() {
    const [value, setValue] = useState("a");
    return (
      <DialogShell open title="Outer" onClose={() => {}}>
        <div>
          <button type="button">First</button>
          <Select
            aria-label="Pick"
            value={value}
            onChange={setValue}
            options={[
              { value: "a", label: "A" },
              { value: "b", label: "B" },
            ]}
          />
        </div>
      </DialogShell>
    );
  }
  render(<WithSelect />);
  fireEvent.click(await screen.findByRole("combobox", { name: "Pick" }));
  const list = await screen.findByRole("listbox");
  await waitFor(() => expect(document.activeElement).toBe(list));

  // Tab closes the list and wraps round instead of leaving the dialog.
  fireEvent.keyDown(list, { key: "Tab" });
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Close" }));
  await waitFor(() => expect(screen.queryByRole("listbox")).toBeNull());

  // Short of the end, Tab still carries on from the trigger.
  fireEvent.click(screen.getByRole("combobox", { name: "Pick" }));
  const again = await screen.findByRole("listbox");
  await waitFor(() => expect(document.activeElement).toBe(again));
  fireEvent.keyDown(again, { key: "Tab", shiftKey: true });
  expect(document.activeElement).toBe(screen.getByRole("combobox", { name: "Pick" }));
});

// SettingsDialog has its own scaffold and steps aside while one is open.
it("reports whether a dialog is open", async () => {
  render(<Harness />);
  expect(isDialogShellOpen()).toBe(false);
  fireEvent.click(screen.getByRole("button", { name: "Open" }));
  await screen.findByRole("dialog");
  await waitFor(() => expect(isDialogShellOpen()).toBe(true));
  fireEvent.keyDown(window, { key: "Escape" });
  await waitFor(() => expect(isDialogShellOpen()).toBe(false));
});

it("closes Width on a mousedown in Height in the same dialog", async () => {
  const options = [{ value: "1", label: "One" }];
  render(
    <DialogShell open title="Size" onClose={() => {}}>
      {["Width", "Height"].map((name) => (
        <Select key={name} aria-label={name} value="1" options={options} onChange={() => {}} />
      ))}
    </DialogShell>,
  );
  const width = await screen.findByRole("combobox", { name: "Width" });
  const height = screen.getByRole("combobox", { name: "Height" });
  fireEvent.click(width);
  const old = await screen.findByRole("listbox");
  fireEvent.mouseDown(height);
  fireEvent.click(height);
  expect(width.getAttribute("aria-expanded")).toBe("false");
  expect(old.hasAttribute("inert")).toBe(true);
  expect(height.getAttribute("aria-expanded")).toBe("true");
});

it("keeps focus on the trigger after a selection and restores it on rapid reopen", async () => {
  const options = [{ value: "a", label: "A" }, { value: "b", label: "B" }];
  function Pick() {
    const [value, setValue] = useState("a");
    return <Select aria-label="Pick" value={value} onChange={setValue} options={options} />;
  }
  render(<Pick />);
  const trigger = screen.getByRole("combobox");
  fireEvent.click(trigger);
  const list = await screen.findByRole("listbox");
  fireEvent.click(screen.getByRole("option", { name: "B" }));
  expect(document.activeElement).toBe(trigger);
  expect(list.hasAttribute("inert")).toBe(true);
  fireEvent.click(trigger);
  expect(document.activeElement).toBe(list);
  expect(list.hasAttribute("inert")).toBe(false);
});
