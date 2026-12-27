import { act, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { TrackListItem } from "../src/api";
import type { HomeBoardTweak } from "../src/contracts/desktop";
import { ThemeProvider } from "../src/context/Theme";
import Home from "../src/pages/Home";

export const track = (id: string, artist: string, extra: Partial<TrackListItem> = {}): TrackListItem => ({
  id, title: `Track ${id}`, artist, duration_ms: 180_000, source: "local", ...extra,
});

export const arrange = (homeBoard: HomeBoardTweak) => localStorage.setItem("lumen.tweaks", JSON.stringify({ homeBoard }));
export const savedBoard = (): HomeBoardTweak | undefined => JSON.parse(localStorage.getItem("lumen.tweaks") ?? "{}").homeBoard;
export const panel = (id: string) => document.querySelector<HTMLElement>(`[data-panel="${id}"]`);
export const order = () => [...document.querySelectorAll<HTMLElement>(".board-slot")].map((el) => el.dataset.panel);
export const shapeOf = (id: string) => {
  const style = panel(id)!.style;
  return `${style.getPropertyValue("--board-span")}x${style.getPropertyValue("--board-rows")}`;
};
export const tile = (name: string) => within(screen.getByRole("group", { name }));

export async function renderHome(url = "/") {
  const tree = () => <MemoryRouter initialEntries={[url]}><ThemeProvider><Home /></ThemeProvider></MemoryRouter>;
  const view = render(tree());
  await act(async () => {});
  return { unmount: view.unmount, rerender: () => view.rerender(tree()) };
}
