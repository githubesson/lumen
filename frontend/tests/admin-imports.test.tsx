import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type FilenDownload, type FilenPin, type TidalAutoDownloadStatus } from "../src/api";
import { ConfirmProvider } from "../src/context/Confirm";
import { libraryChanged } from "../src/lib/events";
import { clearResourceCache } from "../src/lib/resourceCache";
import { FilenPinsSection } from "../src/pages/admin/FilenPinsSection";
import { TidalAutoDownloadCard } from "../src/pages/admin/TidalAutoDownloadCard";
import { deferred } from "./deferred";
import { stubDialogLayout } from "./dialog-layout";

const pin: FilenPin = {
  id: "8d3c2a52-6c43-4c43-9d55-8d5b0f1f7e10",
  label: "Mix", share_url: "https://example.org/share", password_set: false, enabled: true,
  root_exists: true, root_path: "/music", destination_subdir: "", destination_path: "/music",
  scan_interval_seconds: 3600, created_at: "", updated_at: "",
};
const otherPin = { ...pin, id: "8d3c2a52-6c43-4c43-9d55-8d5b0f1f7e11", label: "Other" };
const music = { value: "/music", label: "Music", disabled: false };
const missing = { value: "/away", label: "Offline", disabled: true };
const extra = { value: "/new", label: "Other source", disabled: false };
const row: FilenDownload = {
  id: 1, pin_id: pin.id, status: "downloaded", size_bytes: 10, updated_at: "", first_seen_at: "", source_path: "song.wav",
};
const button = (name: string) => screen.getByRole("button", { name });
const click = (name: string) => act(async () => { fireEvent.click(button(name)); });
const section = (rootOptions = [music]) =>
  <FilenPinsSection rootOptions={rootOptions} onError={vi.fn()} />;

beforeEach(() => {
  vi.spyOn(api, "listFilenPins").mockResolvedValue([pin]);
  vi.spyOn(api, "listFilenDownloads").mockResolvedValue([]);
});
afterEach(() => {
  cleanup();
  clearResourceCache();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

it("defaults to the first available folder when it arrives, without replacing a lost selection", async () => {
  const view = render(section([]), { wrapper: ConfirmProvider });
  await click("Add Filen share");
  fireEvent.change(screen.getByLabelText("Filen share URL"), { target: { value: pin.share_url } });
  const source = screen.getByRole("combobox");
  view.rerender(section([missing]));
  expect(source.textContent).toBe("Select source folder");
  view.rerender(section([missing, music, extra]));
  expect(source.textContent).toBe("Music");
  expect(button("Pin share").matches(":disabled")).toBe(false);
  view.rerender(section([extra, music]));
  expect(source.textContent).toBe("Music");
  view.rerender(section([extra]));
  expect(source.textContent).toBe("Select source folder");
  expect(button("Pin share").matches(":disabled")).toBe(true);
});

it("requires an available source and freezes all pin inputs while creating", async () => {
  stubDialogLayout();
  const request = deferred<FilenPin>();
  const create = vi.spyOn(api, "createFilenPin").mockReturnValue(request.promise);
  const view = render(section([missing, music, extra]), { wrapper: ConfirmProvider });
  await click("Add Filen share");
  fireEvent.change(screen.getByLabelText("Filen share URL"), { target: { value: pin.share_url } });
  const source = screen.getByRole("combobox");
  expect(source.textContent).toBe("Music");
  view.rerender(section([missing, extra]));
  expect(source.textContent).toBe("Select source folder");
  expect(button("Pin share").matches(":disabled")).toBe(true);
  const form = source.closest("form")!;
  fireEvent.submit(form);
  expect(create).not.toHaveBeenCalled();
  fireEvent.click(source);
  fireEvent.click(await screen.findByRole("option", { name: "Other source" }));
  await click("Pin share");
  expect(create).toHaveBeenCalledWith(expect.objectContaining({ root_path: "/new" }));
  expect([...form.querySelectorAll("input,button")].every((field) => field.matches(":disabled"))).toBe(true);
  await act(async () => { request.resolve(pin); });
  expect(screen.queryByLabelText("Filen share URL")).toBeNull();
});

it("rejects disabled sources even on a direct form submission", async () => {
  const create = vi.spyOn(api, "createFilenPin").mockResolvedValue(pin);
  render(section([missing]), { wrapper: ConfirmProvider });
  await click("Add Filen share");
  fireEvent.change(screen.getByLabelText("Filen share URL"), { target: { value: pin.share_url } });
  fireEvent.submit(button("Pin share").closest("form")!);
  expect(create).not.toHaveBeenCalled();
});

it("treats a failed pin read and a failed history read independently", async () => {
  vi.mocked(api.listFilenPins).mockRejectedValueOnce(new Error());
  vi.mocked(api.listFilenDownloads).mockRejectedValueOnce(new Error()).mockResolvedValueOnce([row]);
  vi.spyOn(api, "updateFilenPin").mockResolvedValue(pin);
  render(section(), { wrapper: ConfirmProvider });
  await screen.findByText(/Failed to load Filen shares/);
  expect(screen.queryByText(/^Loading/)).toBeNull();
  await click("Try again");
  expect(screen.queryByRole("alert")).toBeNull();
  await click("Download history for Mix");
  expect(screen.getByText(/Failed to load Filen share downloads/)).toBeTruthy();
  expect(screen.queryByText(/^Loading/)).toBeNull();
  vi.mocked(api.listFilenPins).mockRejectedValueOnce(new Error());
  await click("Pause Mix");
  expect(screen.getAllByRole("alert")).toHaveLength(2);
  await click("Refresh");
  expect(screen.getByText("song.wav")).toBeTruthy();
  expect(screen.getByText(/Failed to load Filen shares/)).toBeTruthy();
  await click("Try again");
  expect(screen.queryByRole("alert")).toBeNull();
});

it("ignores an older list read that finishes after another pin is removed", async () => {
  const stale = deferred<FilenPin[]>();
  vi.mocked(api.listFilenPins).mockResolvedValueOnce([pin, otherPin]).mockReturnValueOnce(stale.promise)
    .mockResolvedValueOnce([pin]);
  vi.spyOn(api, "updateFilenPin").mockResolvedValue(pin);
  vi.spyOn(api, "deleteFilenPin").mockResolvedValue(undefined);
  render(section(), { wrapper: ConfirmProvider });
  await screen.findByText("Mix");
  await click("Pause Mix");
  await click("Remove Other");
  const dialog = await screen.findByRole("alertdialog");
  await act(async () => { fireEvent.click(within(dialog).getByRole("button", { name: "Remove" })); });
  expect(screen.queryByRole("button", { name: "Remove Other" })).toBeNull();
  await act(async () => { stale.resolve([pin, otherPin]); });
  expect(screen.queryByRole("button", { name: "Remove Other" })).toBeNull();
});

it.each(["success", "failure"])("ignores a stale history %s after a newer refresh", async (result) => {
  const stale = deferred<FilenDownload[]>();
  vi.mocked(api.listFilenDownloads).mockReturnValueOnce(stale.promise).mockResolvedValueOnce([row]);
  const onError = vi.fn();
  render(<FilenPinsSection rootOptions={[music]} onError={onError} />, { wrapper: ConfirmProvider });
  await screen.findByText("Mix");
  await click("Download history for Mix");
  await click("Refresh");
  expect(screen.getByText("song.wav")).toBeTruthy();
  await act(async () => {
    if (result === "success") stale.resolve([]);
    else stale.reject(new Error());
  });
  expect(screen.getByText("song.wav")).toBeTruthy();
  expect(screen.queryByRole("alert")).toBeNull();
  expect(onError).not.toHaveBeenCalled();
});

it("keeps polling for a completed scan until the section closes", async () => {
  vi.useFakeTimers();
  vi.spyOn(api, "scanFilenPin").mockResolvedValue(undefined);
  const changes = vi.spyOn(libraryChanged, "emit");
  const view = render(section(), { wrapper: ConfirmProvider });
  await act(async () => {});
  await click("Scan Mix now");
  await act(async () => { await vi.advanceTimersByTimeAsync(2500); });
  expect(changes).toHaveBeenCalledOnce();
  expect(api.listFilenDownloads).toHaveBeenCalledWith(pin.id, 80);
  view.unmount();
  await act(async () => { await vi.advanceTimersByTimeAsync(8000); });
  expect(changes).toHaveBeenCalledOnce();
});

it.each(["scan", "reload"])("schedules no follow-ups after leaving during %s", async (stage) => {
  vi.useFakeTimers();
  const scan = deferred<void>();
  const reload = deferred<FilenPin[]>();
  vi.spyOn(api, "scanFilenPin").mockReturnValue(scan.promise);
  vi.mocked(api.listFilenPins).mockResolvedValueOnce([pin]).mockReturnValueOnce(reload.promise);
  const changes = vi.spyOn(libraryChanged, "emit");
  const view = render(section(), { wrapper: ConfirmProvider });
  await act(async () => {});
  await click("Scan Mix now");
  if (stage === "reload") await act(async () => { scan.resolve(); });
  view.unmount();
  const reads = vi.mocked(api.listFilenPins).mock.calls.length;
  await act(async () => {
    scan.resolve();
    reload.resolve([pin]);
    await vi.advanceTimersByTimeAsync(10_000);
  });
  expect(changes).not.toHaveBeenCalled();
  expect(api.listFilenPins).toHaveBeenCalledTimes(reads);
  expect(api.listFilenDownloads).not.toHaveBeenCalled();
});

it("freezes both download destination fields during save", async () => {
  const status: TidalAutoDownloadStatus = {
    subdir: "Old", ffmpeg: true, summary: { playlists: 0, queued: 0, failed: 0, saved: 0 }, recent: [],
  };
  vi.spyOn(api, "tidalAutoDownload").mockResolvedValue(status);
  const save = deferred<TidalAutoDownloadStatus>();
  vi.spyOn(api, "saveTidalAutoDownloadSettings").mockReturnValue(save.promise);
  render(<TidalAutoDownloadCard roots={[{
    id: "", label: "Music", primary: true, path: "/music", enabled: true, exists: true,
  }]} />);
  const field = await screen.findByDisplayValue("Old");
  fireEvent.change(field, { target: { value: "New" } });
  await click("Save");
  expect(field.matches(":disabled")).toBe(true);
  expect(screen.getByRole("combobox").matches(":disabled")).toBe(true);
  await act(async () => { save.reject(new Error()); });
  expect(field.matches(":disabled")).toBe(false);
  expect(screen.getByDisplayValue("New")).toBeTruthy();
});
