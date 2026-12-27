import { act, render } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { vi } from "vitest";
import PlaylistDetail from "../src/pages/PlaylistDetail";
import { ConfirmProvider } from "../src/context/Confirm";

const controls = vi.hoisted(() => ({ play: () => {}, shuffle: false }));
vi.mock("../src/context/Player", () => ({ usePlayer: () => controls, usePlayerControls: () => controls }));
const favorites = vi.hoisted(() => ({ isFavorite: () => false, toggle: () => Promise.resolve() }));
vi.mock("../src/context/Favorites", () => ({ useFavorites: () => favorites }));
vi.mock("../src/lib/keybindings", async (original) => ({
  ...(await original<typeof import("../src/lib/keybindings")>()),
  useKey: () => {},
  useModalKeyScope: () => {},
}));

export async function renderPage() {
  const view = render(
    <MemoryRouter initialEntries={["/playlists/p1"]}>
      <Routes><Route path="/playlists/:id" element={<PlaylistDetail />} /></Routes>
    </MemoryRouter>,
    { wrapper: ConfirmProvider },
  );
  await act(async () => {});
  return view;
}
