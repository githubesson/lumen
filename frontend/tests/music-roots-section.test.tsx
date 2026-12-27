import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { advanceAuthGeneration } from "../../core/src/api-transport";
import { api, ApiError, type MusicRoot, type RescanStatus } from "../src/api";
import { libraryChanged } from "../src/lib/events";
import { clearResourceCache } from "../src/lib/resourceCache";
import { useAdminRescan } from "../src/pages/admin/useAdminRescan";
import { MusicRootsSection } from "../src/pages/admin/MusicRootsSection";
import { deferred } from "./deferred";

const primary: MusicRoot = {
  id: "",
  path: "/music",
  label: "Primary (MUSIC_PATH)",
  enabled: true,
  primary: true,
  exists: true,
};
const inner: MusicRoot = {
  id: "8d3c2a52-6c43-4c43-9d55-8d5b0f1f7e10",
  path: "/music/flac",
  label: "",
  enabled: true,
  primary: false,
  exists: true,
  covered_by: "/music",
};

let changed: ReturnType<typeof vi.fn<() => void>>;
let stopListening: () => void;

beforeEach(() => {
  vi.spyOn(api, "musicRootUsage").mockResolvedValue({ roots: [], measured_at: "" });
  vi.spyOn(api, "listIngestErrors").mockResolvedValue({ errors: [], total: 0 });
  vi.spyOn(api, "rescanStatus").mockResolvedValue({ running: false });
  vi.spyOn(api, "startRescan").mockResolvedValue(undefined);
  vi.spyOn(api, "deleteMusicRoot").mockResolvedValue({ deleted_tracks: 0 });
  changed = vi.fn<() => void>();
  stopListening = libraryChanged.on(changed);
});
afterEach(() => {
  stopListening();
  cleanup();
  clearResourceCache();
  vi.restoreAllMocks();
});

function renderSection(roots: MusicRoot[] = [primary, inner]) {
  const reloadRoots = vi.fn().mockResolvedValue(undefined);
  const forgetRoot = vi.fn();
  function FolderTab() {
    const scan = useAdminRescan(true);
    return (
      <>
        {scan.error && <div role="alert">{scan.error}</div>}
        <MusicRootsSection roots={roots} loadingRoots={false} scan={scan} reloadRoots={reloadRoots} forgetRoot={forgetRoot} onError={vi.fn()} />
      </>
    );
  }
  return { ...render(<FolderTab />), reloadRoots, forgetRoot };
}

it("closes and clears the folder form after a successful add", async () => {
  vi.spyOn(api, "addMusicRoot").mockResolvedValue(inner);
  renderSection([primary]);
  fireEvent.click(screen.getByRole("button", { name: "Add folder" }));
  fireEvent.change(screen.getByLabelText("Server path"), { target: { value: inner.path } });
  fireEvent.click(screen.getByRole("button", { name: "Add folder" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Cancel" })).toBeNull());
  expect(api.addMusicRoot).toHaveBeenCalledWith({ path: inner.path });
  fireEvent.click(screen.getByRole("button", { name: "Add folder" }));
  expect((screen.getByLabelText("Server path") as HTMLInputElement).value).toBe("");
});

it("leaves the library alone for the last scan's counts on load", async () => {
  vi.mocked(api.rescanStatus).mockResolvedValue({ running: false, processed: 500 });
  renderSection();
  await screen.findByText("Last scan");
  expect(changed).not.toHaveBeenCalled();
});

/** Starts a rescan whose first status read reports it already finished. */
async function rescanFinishingWith(status: RescanStatus) {
  await waitFor(() => expect(api.rescanStatus).toHaveBeenCalled());
  const read = deferred<RescanStatus>();
  vi.mocked(api.rescanStatus).mockReturnValue(read.promise);
  await act(async () => {
    fireEvent.click(screen.getByRole("button", { name: "Rescan all folders" }));
  });
  expect(screen.getByRole("button", { name: /^Scanning/ })).toBeTruthy();
  await act(async () => { read.resolve(status); });
}

it("refreshes the library once after a scan it saw finish with work done", async () => {
  renderSection();
  await rescanFinishingWith({ running: false, processed: 3 });
  expect(changed).toHaveBeenCalledOnce();
});

it("refreshes the library after a scan that only pruned files", async () => {
  renderSection();
  await rescanFinishingWith({ running: false, processed: 0, pruned: 4 });
  expect(screen.getByText("Last scan")).toBeTruthy();
  expect(screen.getByText("Removed").nextElementSibling?.textContent).toBe("4");
  expect(changed).toHaveBeenCalledOnce();
});

it("says which missing files a scan left in the library", async () => {
  vi.mocked(api.rescanStatus).mockResolvedValue({
    running: false,
    processed: 0,
    kept: [{ folder: "/music/flac", tracks: 12, reason: "away" }],
  });
  renderSection();
  expect(
    await screen.findByText("Not removed: 12 tracks missing from /music/flac. Its drive doesn't seem to be connected."),
  ).toBeTruthy();
});

it("leaves the library alone after a scan that found nothing", async () => {
  renderSection();
  await rescanFinishingWith({ running: false, processed: 0, pruned: 0 });
  // The finish was still seen: the folder sizes are measured again.
  await waitFor(() => expect(api.musicRootUsage).toHaveBeenCalledTimes(2));
  expect(changed).not.toHaveBeenCalled();
});

it("offers no actions on the primary root and no purge for a covered one", async () => {
  renderSection();
  expect(screen.getByText("Primary")).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Remove /music" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Pause /music" })).toBeNull();

  fireEvent.click(screen.getByRole("button", { name: "Remove /music/flac" }));
  const dialog = await screen.findByRole("dialog");
  expect(within(dialog).getByText("Remove flac?")).toBeTruthy();
  expect(within(dialog).queryByRole("button", { name: "Remove tracks" })).toBeNull();
  await act(async () => {
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove folder" }));
  });
  expect(api.deleteMusicRoot).toHaveBeenCalledWith(inner.id, { purge: false });
  expect(changed).not.toHaveBeenCalled();
});

it("follows a scan already running, and stops saying it's scanning after reads keep failing", async () => {
  vi.useFakeTimers();
  try {
    vi.mocked(api.rescanStatus)
      .mockResolvedValueOnce({ running: true, processed: 1, total: 4 })
      .mockResolvedValueOnce({ running: true, processed: 2, total: 4 })
      .mockRejectedValue(new Error("offline"));
    renderSection();
    await act(async () => {});
    expect(screen.getByRole("button", { name: "Scanning 2 / 4" })).toBeTruthy();

    await act(async () => { await vi.advanceTimersByTimeAsync(4_000); });
    expect(screen.getByRole("button", { name: /^Scanning/ })).toBeTruthy();
    await act(async () => { await vi.advanceTimersByTimeAsync(1_000); });
    expect(screen.getByRole("button", { name: "Rescan all folders" })).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toMatch(/Lost track of the rescan/);
    // Gave up: no more reads, and nothing counted as finished.
    const reads = vi.mocked(api.rescanStatus).mock.calls.length;
    await act(async () => { await vi.advanceTimersByTimeAsync(10_000); });
    expect(api.rescanStatus).toHaveBeenCalledTimes(reads);
    expect(changed).not.toHaveBeenCalled();
  } finally {
    vi.useRealTimers();
  }
});

it("locks folder fields until the add finishes and restores them on failure", async () => {
  const request = deferred<MusicRoot>();
  vi.spyOn(api, "addMusicRoot").mockReturnValue(request.promise);
  renderSection([primary]);
  fireEvent.click(screen.getByRole("button", { name: "Add folder" }));
  const path = screen.getByLabelText("Server path");
  const label = screen.getByLabelText("Label");
  fireEvent.change(path, { target: { value: inner.path } });
  fireEvent.click(screen.getByRole("button", { name: "Add folder" }));
  expect(path.matches(":disabled")).toBe(true);
  expect(label.matches(":disabled")).toBe(true);
  await act(async () => { request.reject(new Error()); });
  expect(path.matches(":disabled")).toBe(false);
  expect(screen.getByDisplayValue(inner.path)).toBeTruthy();
});

const usb = { ...inner, id: "usb", path: "/usb", covered_by: undefined };

async function removeUsb(choice: string) {
  fireEvent.click(screen.getByRole("button", { name: "Remove /usb" }));
  const dialog = await screen.findByRole("dialog");
  fireEvent.click(within(dialog).getByRole("button", { name: choice }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
}

it("allows navigation during a purge and updates the current folder list when it finishes", async () => {
  const request = deferred<{ deleted_tracks: number }>();
  vi.mocked(api.deleteMusicRoot).mockReturnValueOnce(request.promise);
  const folders = [primary, usb, inner];
  const first = renderSection(folders);
  await removeUsb("Remove tracks");
  expect(screen.getByText("Removing…")).toBeTruthy();
  expect(screen.getByRole("button", { name: "Pause /usb" }).matches(":disabled")).toBe(true);
  expect(screen.getByRole("button", { name: "Remove /music/flac" }).matches(":disabled")).toBe(false);
  first.unmount();

  const current = renderSection(folders);
  const remove = screen.getByRole("button", { name: "Remove /usb" });
  expect(remove.matches(":disabled")).toBe(true);
  fireEvent.click(remove);
  expect(screen.queryByRole("dialog")).toBeNull();
  expect(api.deleteMusicRoot).toHaveBeenCalledExactlyOnceWith(usb.id, { purge: true });
  await act(async () => request.resolve({ deleted_tracks: 2 }));
  expect(screen.getByRole("status").textContent).toContain("Removed /usb");
  expect(first.reloadRoots).not.toHaveBeenCalled();
  expect(current.forgetRoot).toHaveBeenCalledWith(usb.id);
  expect(current.reloadRoots).toHaveBeenCalledOnce();
  expect(changed).toHaveBeenCalledOnce();
});

it("reports a removal failure after leaving Folders and allows a retry", async () => {
  const request = deferred<never>();
  vi.mocked(api.deleteMusicRoot).mockReturnValueOnce(request.promise);
  const first = renderSection([usb]);
  await removeUsb("Keep tracks");
  first.unmount();
  await act(async () => request.reject(new ApiError(409, "Check the other drive.")));

  const current = renderSection([usb]);
  expect((await screen.findByRole("alert")).textContent).toContain("/usb: Check the other drive.");
  expect(current.forgetRoot).not.toHaveBeenCalled();
  await removeUsb("Keep tracks");
  expect(screen.queryByRole("alert")).toBeNull();
  expect(api.deleteMusicRoot).toHaveBeenCalledTimes(2);
  expect(api.deleteMusicRoot).toHaveBeenLastCalledWith(usb.id, { purge: false });
  expect(current.forgetRoot).toHaveBeenCalledOnce();
  expect(changed).not.toHaveBeenCalled();
});

it("keeps a second removal pending when the first fails", async () => {
  const purge = deferred<never>();
  const keep = deferred<{ deleted_tracks: number }>();
  vi.mocked(api.deleteMusicRoot).mockReturnValueOnce(purge.promise).mockReturnValueOnce(keep.promise);
  const current = renderSection([usb, inner]);
  await removeUsb("Remove tracks");
  fireEvent.click(screen.getByRole("button", { name: "Remove /music/flac" }));
  fireEvent.click(await screen.findByRole("button", { name: "Remove folder" }));
  await act(async () => purge.reject(new ApiError(409, "Check the other drive.")));
  expect(screen.getByRole("alert").textContent).toContain("/usb");
  expect(screen.getByText("Removing…")).toBeTruthy();
  await act(async () => keep.resolve({ deleted_tracks: 0 }));
  expect(screen.queryByText("Removing…")).toBeNull();
  expect(screen.getByRole("alert").textContent).toContain("/usb");
  expect(current.forgetRoot).toHaveBeenCalledExactlyOnceWith(inner.id);
  expect(changed).not.toHaveBeenCalled();
});

it("ignores a previous account's late removal without unlocking the new account's row", async () => {
  const prior = deferred<{ deleted_tracks: number }>();
  const next = deferred<{ deleted_tracks: number }>();
  vi.mocked(api.deleteMusicRoot).mockReturnValueOnce(prior.promise).mockReturnValueOnce(next.promise);
  const first = renderSection([usb]);
  await removeUsb("Remove tracks");
  first.unmount();
  advanceAuthGeneration();
  clearResourceCache();
  const current = renderSection([usb]);
  await removeUsb("Keep tracks");
  await act(async () => prior.resolve({ deleted_tracks: 4 }));
  expect(changed).not.toHaveBeenCalled();
  expect(current.forgetRoot).not.toHaveBeenCalled();
  expect(screen.getByText("Removing…")).toBeTruthy();
  await act(async () => next.resolve({ deleted_tracks: 0 }));
  expect(current.forgetRoot).toHaveBeenCalledExactlyOnceWith(usb.id);
  expect(changed).not.toHaveBeenCalled();
});
