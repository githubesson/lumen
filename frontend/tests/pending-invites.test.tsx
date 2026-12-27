import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, expect, it, vi } from "vitest";
import { api } from "../src/api";
import Shell from "../src/components/Shell";
import PendingInvites from "../src/pages/PendingInvites";

const me = vi.hoisted(() => ({ id: "me" }));
const reload = vi.hoisted(() => vi.fn());
vi.mock("../src/context/Auth", () => ({ useAuth: () => ({ me }) }));
vi.mock("../src/context/Playlists", () => ({ usePlaylists: () => ({ reload }) }));
vi.mock("../src/context/LyricsPanel", () => ({ useLyricsPanel: () => ({ open: false }) }));
vi.mock("../src/components/shell/useSidebarToggle", () => ({ useSidebarToggle: () => vi.fn() }));
vi.mock("../src/components/shell/Sidebar", () => ({
  default: ({ pendingCount }: { pendingCount: number }) => <span>Badge {pendingCount}</span>,
}));
vi.mock("../src/components/shell/Topbar", () => ({
  default: ({ onOpenPalette }: { onOpenPalette: () => void }) => <button onClick={onOpenPalette}>Commands</button>,
}));
vi.mock("../src/components/CommandPalette", () => ({
  default: ({ pendingInvites }: { pendingInvites: number }) => <span>Commands {pendingInvites}</span>,
}));
vi.mock("../src/components/LyricsSidebar", () => ({ default: () => null }));
vi.mock("../src/components/MiniPlayer", () => ({ default: () => null }));

afterEach(() => {
  cleanup();
  localStorage.clear();
  vi.restoreAllMocks();
  reload.mockClear();
});

function openInvites() {
  const list = vi.spyOn(api, "listPendingInvites").mockResolvedValue([{
    playlist_id: "mix", playlist_name: "Mix", owner_id: "u", owner_name: "Sam", role: "viewer", invited_at: "2026-01-01",
  }]);
  render(
    <MemoryRouter initialEntries={["/invites"]}>
      <Routes><Route element={<Shell />}><Route path="invites" element={<PendingInvites />} /></Route></Routes>
    </MemoryRouter>,
  );
  return list;
}

it.each(["Accept", "Decline"])("updates both shell counts and clears the error after retrying %s", async (action) => {
  vi.spyOn(api, action === "Accept" ? "acceptInvite" : "declineInvite")
    .mockRejectedValueOnce(new Error()).mockResolvedValueOnce(undefined);
  const list = openInvites();
  const button = await screen.findByRole("button", { name: action });
  await screen.findByText("Badge 1");
  fireEvent.click(button);
  await screen.findByRole("alert");
  list.mockResolvedValue([]);
  fireEvent.click(button);
  await screen.findByText("No pending invites.");
  expect(screen.queryByRole("alert")).toBeNull();
  expect(screen.getByText("Badge 0")).toBeTruthy();
  expect(localStorage.getItem("lumen.pendingInvites.me")).toBe("0");
  fireEvent.click(screen.getByText("Commands"));
  await screen.findByText("Commands 0");
  expect(reload).toHaveBeenCalledTimes(action === "Accept" ? 1 : 0);
});

it("keeps a dismissed invite out of the badge if revalidation fails", async () => {
  vi.spyOn(api, "declineInvite").mockResolvedValue(undefined);
  const list = openInvites();
  await screen.findByText("Badge 1");
  list.mockRejectedValueOnce(new Error());
  fireEvent.click(screen.getByRole("button", { name: "Decline" }));
  await screen.findByText("Failed to load invites.");
  expect(screen.getByText("Badge 0")).toBeTruthy();
  expect(screen.queryByText("Mix")).toBeNull();
  expect(localStorage.getItem("lumen.pendingInvites.me")).toBe("0");
});
