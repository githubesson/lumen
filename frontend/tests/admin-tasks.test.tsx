import { act, cleanup, fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type RescanStatus, type TidalAuthPoll, type TidalAuthStart } from "../src/api";
import { ConfirmProvider } from "../src/context/Confirm";
import { libraryChanged } from "../src/lib/events";
import { clearResourceCache } from "../src/lib/resourceCache";
import Admin from "../src/pages/Admin";
import { useTidalAccounts } from "../src/pages/admin/TidalSection";
import { deferred } from "./deferred";

vi.mock("../src/pages/admin/TidalAutoDownloadCard", () => ({ TidalAutoDownloadCard: () => null }));
vi.mock("../src/lib/platform", async (importOriginal) => ({
  ...await importOriginal<typeof import("../src/lib/platform")>(),
  reserveExternalWindow: () => null,
  openExternal: async () => ({ ok: true }),
}));

function openAdmin(path = "/admin") {
  return render(
    <MemoryRouter initialEntries={[path]}>
      <ConfirmProvider><Admin /></ConfirmProvider>
    </MemoryRouter>,
  );
}

function tab(name: string) {
  fireEvent.click(screen.getByRole("link", { name }));
}

beforeEach(() => {
  vi.spyOn(api, "analysisStatus").mockResolvedValue({
    ffmpeg: true, mode: "off", total: 100, completed: 0, failed: 0,
    sample_limit: 16, sample_left: 0, estimate_seconds: 0,
  });
  vi.spyOn(api, "listMusicRoots").mockResolvedValue([]);
  vi.spyOn(api, "musicRootUsage").mockResolvedValue({ roots: [], measured_at: "" });
  vi.spyOn(api, "listIngestErrors").mockResolvedValue({ errors: [], total: 0 });
  vi.spyOn(api, "rescanStatus").mockResolvedValue({ running: false });
  vi.spyOn(api, "tidalStatus").mockResolvedValue({ connected: true, management_supported: true, accounts: [] });
});

afterEach(() => {
  cleanup();
  clearResourceCache();
  vi.restoreAllMocks();
});

it("reports a failed status refresh separately from a committed analysis action", async () => {
  const post = vi.spyOn(api, "controlAnalysis").mockResolvedValue(undefined);
  openAdmin();
  const enable = await screen.findByRole("button", { name: "Enable analysis" });
  vi.mocked(api.analysisStatus).mockRejectedValueOnce(new Error("Status temporarily unavailable"));
  fireEvent.click(enable);
  expect(await screen.findByText("Couldn’t load audio analysis.")).toBeTruthy();
  expect(post).toHaveBeenCalledExactlyOnceWith("enable");
  vi.mocked(api.analysisStatus).mockResolvedValueOnce({
    ffmpeg: true, mode: "running", total: 100, completed: 0, failed: 0,
    sample_limit: 16, sample_left: 0, estimate_seconds: 0,
  });
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
  expect(await screen.findByRole("button", { name: "Pause analysis" })).toBeTruthy();
  expect(screen.getByText("Analyzing one track at a time…")).toBeTruthy();
  expect(screen.queryByText("Couldn’t load audio analysis.")).toBeNull();
  expect(post).toHaveBeenCalledTimes(1);
});

const flow = { flow_id: "one", verification_url: "https://example.org", expires_at: "", user_code: "ABCD" };

it("finishes a TIDAL sign-in across tab switches, including a late start reply", async () => {
  const start = deferred<TidalAuthStart>();
  const poll = deferred<TidalAuthPoll>();
  vi.spyOn(api, "startTidalAuth").mockReturnValue(start.promise);
  const wait = vi.spyOn(api, "waitForTidalAuthorization").mockReturnValue(poll.promise);
  openAdmin("/admin?section=tidal");
  await screen.findByText("proxy online");
  expect(api.rescanStatus).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Link account" }));
  tab("Folders");
  await act(async () => { start.resolve(flow); });
  expect(wait).toHaveBeenCalledOnce();
  tab("TIDAL");
  expect(screen.getByText(flow.user_code)).toBeTruthy();
  tab("Folders");
  expect(wait.mock.calls[0][1]?.signal?.aborted).toBe(false);
  await act(async () => { poll.resolve({ state: "linked" }); });
  const reads = vi.mocked(api.tidalStatus).mock.calls.length;
  tab("TIDAL");
  expect(await screen.findByText("TIDAL account linked.")).toBeTruthy();
  expect(api.tidalStatus).toHaveBeenCalledTimes(reads + 1);
  expect(wait).toHaveBeenCalledOnce();
  tab("Folders");
  tab("TIDAL");
  expect(screen.queryByText("TIDAL account linked.")).toBeNull();
});

it("shows a sign-in failure that arrived off-tab only on the first return", async () => {
  const poll = deferred<TidalAuthPoll>();
  vi.spyOn(api, "startTidalAuth").mockResolvedValue(flow);
  vi.spyOn(api, "waitForTidalAuthorization").mockReturnValue(poll.promise);
  openAdmin("/admin?section=tidal");
  await screen.findByText("proxy online");
  fireEvent.click(screen.getByRole("button", { name: "Link account" }));
  await screen.findByText(flow.user_code);
  tab("Folders");
  await act(async () => { poll.resolve({ state: "expired" }); });
  tab("TIDAL");
  await screen.findByText("TIDAL sign-in expired.");
  tab("Folders");
  tab("TIDAL");
  expect(screen.queryByText("TIDAL sign-in expired.")).toBeNull();
});

it("drops a removed account before a slow status read on returning to TIDAL", async () => {
  const account = { id: "a", user_id: "1", removable: true };
  const other = { id: "b", user_id: "2", removable: true };
  const removed = deferred<void>();
  vi.spyOn(api, "removeTidalAccount").mockReturnValue(removed.promise);
  vi.mocked(api.tidalStatus)
    .mockResolvedValueOnce({ connected: true, management_supported: true, accounts: [account, other] })
    .mockReturnValueOnce(new Promise(() => {}));
  const { result, rerender } = renderHook((active: boolean) => useTidalAccounts(active), { initialProps: true });
  await waitFor(() => expect(result.current.status.data?.accounts).toHaveLength(2));
  act(() => { void result.current.login.unlink(account); });
  rerender(false);
  await act(async () => { removed.resolve(); });
  expect(api.tidalStatus).toHaveBeenCalledOnce();
  rerender(true);
  expect(result.current.status.loading).toBe(true);
  expect(result.current.status.data?.accounts).toEqual([other]);
  expect(result.current.login.notice).toBe("TIDAL account unlinked.");
  rerender(false);
  rerender(true);
  expect(result.current.login.notice).toBeNull();
});

it("clears a previous scan error after discovering the finished scan", async () => {
  vi.spyOn(api, "startRescan").mockRejectedValue(new Error("offline"));
  openAdmin();
  fireEvent.click(screen.getByRole("button", { name: "Rescan all folders" }));
  await screen.findByText("Failed to start rescan.");
  tab("TIDAL");
  vi.mocked(api.rescanStatus).mockResolvedValue({ running: false, processed: 1 });
  tab("Folders");
  await screen.findByText("Last scan");
  expect(screen.queryByText("Failed to start rescan.")).toBeNull();
});

it("refreshes the library once and remeasures on return when a scan finishes off-tab", async () => {
  const start = deferred<void>();
  const read = deferred<RescanStatus>();
  vi.spyOn(api, "startRescan").mockReturnValue(start.promise);
  const emit = vi.spyOn(libraryChanged, "emit");
  openAdmin();
  await waitFor(() => expect(api.rescanStatus).toHaveBeenCalledOnce());
  expect(api.tidalStatus).not.toHaveBeenCalled();
  vi.mocked(api.rescanStatus).mockReturnValueOnce(read.promise);
  fireEvent.click(screen.getByRole("button", { name: "Rescan all folders" }));
  tab("TIDAL");
  await act(async () => { start.resolve(); });
  expect(api.rescanStatus).toHaveBeenCalledTimes(2);
  await act(async () => { read.resolve({ running: false, pruned: 1 }); });
  expect(emit).toHaveBeenCalledOnce();
  expect(api.musicRootUsage).toHaveBeenCalledTimes(1);
  tab("Folders");
  await waitFor(() => expect(api.musicRootUsage).toHaveBeenLastCalledWith({ refresh: true }, expect.anything()));
  expect(api.listIngestErrors).toHaveBeenCalledTimes(2);
  expect(emit).toHaveBeenCalledOnce();
});

it("retries a forced measurement interrupted by a tab switch", async () => {
  const usage = vi.mocked(api.musicRootUsage);
  vi.spyOn(api, "startRescan").mockResolvedValue(undefined);
  openAdmin();
  await waitFor(() => expect(usage).toHaveBeenCalledOnce());
  const first = deferred<Awaited<ReturnType<typeof api.musicRootUsage>>>();
  usage.mockReturnValueOnce(first.promise);
  fireEvent.click(screen.getByRole("button", { name: "Rescan all folders" }));
  await waitFor(() => expect(usage).toHaveBeenLastCalledWith({ refresh: true }, expect.anything()));
  tab("TIDAL");
  expect(usage.mock.calls[1][1]?.signal?.aborted).toBe(true);
  await act(async () => { first.resolve({ roots: [], measured_at: "" }); });
  tab("Folders");
  await waitFor(() => expect(usage).toHaveBeenCalledTimes(3));
  expect(usage).toHaveBeenLastCalledWith({ refresh: true }, expect.anything());
  tab("TIDAL");
  tab("Folders");
  expect(usage).toHaveBeenLastCalledWith({ refresh: false }, expect.anything());
});

it("cancels both watches on leaving Admin", async () => {
  const read = deferred<RescanStatus>();
  vi.mocked(api.rescanStatus).mockResolvedValueOnce({ running: true }).mockReturnValueOnce(read.promise);
  vi.spyOn(api, "startTidalAuth").mockResolvedValue(flow);
  const wait = vi.spyOn(api, "waitForTidalAuthorization").mockReturnValue(deferred<TidalAuthPoll>().promise);
  const view = openAdmin();
  await screen.findByRole("button", { name: /^Scanning/ });
  tab("TIDAL");
  await screen.findByText("proxy online");
  fireEvent.click(screen.getByRole("button", { name: "Link account" }));
  await screen.findByText(flow.user_code);
  const scanSignal = vi.mocked(api.rescanStatus).mock.calls[1][0]?.signal;
  expect(scanSignal?.aborted).toBe(false);
  view.unmount();
  expect(scanSignal?.aborted).toBe(true);
  expect(wait.mock.calls[0][1]?.signal?.aborted).toBe(true);
});

it("retries a failed folder list without claiming that the first read is still loading", async () => {
  vi.mocked(api.listMusicRoots).mockRejectedValueOnce(new Error());
  openAdmin();
  await screen.findByText("Failed to load roots.");
  expect(screen.queryByText(/^Loading/)).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Try again" }));
  await screen.findByText(/No folders yet/);
  expect(screen.queryByText("Failed to load roots.")).toBeNull();
});
