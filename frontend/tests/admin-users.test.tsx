import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, ApiError, type AdminUser, type UserDeparturePreview } from "../src/api";
import { ConfirmProvider } from "../src/context/Confirm";
import { clearResourceCache } from "../src/lib/resourceCache";
import { UsersAdminSection } from "../src/pages/AdminUsers";
import { deferred } from "./deferred";

vi.mock("../src/context/Auth", () => ({ useAuth: () => ({ me: { id: "me" } }) }));

afterEach(() => {
  cleanup();
  clearResourceCache();
  vi.restoreAllMocks();
});

const account: AdminUser = {
  id: "a", username: "Alex", created_at: "2026-01-02", role: "user", disabled: false, must_reset_password: false,
};

it("ends loading on first failure, retries and keeps users visible on a failed refresh", async () => {
  vi.spyOn(api, "listAdminUsers").mockRejectedValueOnce(new Error()).mockResolvedValueOnce([account])
    .mockRejectedValueOnce(new Error());
  render(<UsersAdminSection />, { wrapper: ConfirmProvider });
  await screen.findByText("Failed to load users.");
  expect(screen.queryByText(/^Loading/)).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: /Refresh|Try again/ }));
  await screen.findByText("Alex");
  expect(screen.queryByRole("alert")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Refresh" }));
  await screen.findByRole("alert");
  expect(screen.getByText("Alex")).toBeTruthy();
});

it("requires a fresh playlist preview after a deletion conflict and failed refresh", async () => {
  vi.spyOn(api, "listAdminUsers").mockResolvedValue([account, { ...account, id: "me", username: "Me" }]);
  const preview = { user_id: "a", username: "Alex", owned_playlists: [] };
  const retry = deferred<UserDeparturePreview>();
  vi.spyOn(api, "userDeparturePreview").mockResolvedValueOnce(preview)
    .mockRejectedValueOnce(new ApiError(503, "Preview unavailable")).mockReturnValueOnce(retry.promise);
  const remove = vi.spyOn(api, "deleteUser").mockRejectedValueOnce(new ApiError(409, "Playlist changed"))
    .mockResolvedValueOnce(undefined);
  render(<UsersAdminSection />, { wrapper: ConfirmProvider });
  fireEvent.click(await screen.findByRole("button", { name: "Delete Alex" }));
  const dialog = within(await screen.findByRole("dialog"));
  const button = () => dialog.getByRole("button", { name: "Delete Alex" }) as HTMLButtonElement;
  fireEvent.click(button());
  await dialog.findByText("Preview unavailable");
  expect(button().disabled).toBe(true);
  fireEvent.click(dialog.getByRole("button", { name: "Try again" }));
  expect(button().disabled).toBe(true);
  await act(async () => { retry.resolve({ ...preview, owned_playlists: [
    { playlist_id: "new", name: "New mix", has_collaborators: false },
  ] }); });
  expect(dialog.getByText("New mix")).toBeTruthy();
  expect(button().disabled).toBe(false);
  await act(async () => { fireEvent.click(button()); });
  expect(remove).toHaveBeenLastCalledWith("a", [{ playlist_id: "new", action: "transfer", new_owner_id: "me" }]);
});
