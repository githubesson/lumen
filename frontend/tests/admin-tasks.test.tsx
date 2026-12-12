import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type RescanStatus, type TidalAuthPoll, type TidalAuthStart } from "../src/api";
import { ConfirmProvider } from "../src/context/Confirm";
import { libraryChanged } from "../src/lib/events";
import { clearResourceCache } from "../src/lib/resourceCache";
import Admin from "../src/pages/Admin";

vi.mock("../src/pages/admin/TidalAutoDownloadCard", () => ({ TidalAutoDownloadCard: () => null }));
vi.mock("../src/lib/platform", async (importOriginal) => ({
  ...await importOriginal<typeof import("../src/lib/platform")>(),
  reserveExternalWindow: () => null,
  openExternal: async () => ({ ok: true }),
}));

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((res) => { resolve = res; });
  return { promise, resolve };
}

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
