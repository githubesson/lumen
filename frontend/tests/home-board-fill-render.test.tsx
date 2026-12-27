import { act, cleanup, render, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useBoardFill } from "../src/components/home/useBoardFill";
import { stubBoardLayout } from "./board-fill-layout";

afterEach(cleanup);

function Panel({ id = "panel", onRender }: { id?: string; onRender?: () => void }) {
  onRender?.();
  const fill = useBoardFill(2);
  return (
    <div data-panel={id}>
      <div {...fill.area}>
        <ul className="board-list">
          {Array.from({ length: fill.count }, (_, i) => <li key={i} className="board-row" />)}
        </ul>
      </div>
    </div>
  );
}

it("measures after every render without rendering again when nothing moved", async () => {
  const restore = stubBoardLayout({ panel: 4 * 52 });
  const rendered = vi.fn();
  try {
    const view = render(<Panel onRender={rendered} />);
    await act(async () => {});
    expect(document.querySelectorAll(".board-row")).toHaveLength(4);
    rendered.mockClear();
    for (let i = 0; i < 3; i++) view.rerender(<Panel onRender={rendered} />);
    await act(async () => {});
    expect(rendered).toHaveBeenCalledTimes(3);
  } finally {
    restore();
  }
});

it("stops a fill that never settles before React gives up on the page", async () => {
  // Room that flips with every measure: a layout that never settles.
  let flip = false;
  const room = { get panel() { flip = !flip; return flip ? 4 * 52 : 8 * 52; } };
  const restore = stubBoardLayout(room);
  try {
    expect(() => render(<Panel />)).not.toThrow();
    await act(async () => {});
    expect(document.querySelectorAll(".board-row").length).toBeGreaterThan(0);
  } finally {
    restore();
  }
  // The budget comes back after the run: a fill that settles still fills.
  cleanup();
  const settle = stubBoardLayout({ panel: 6 * 52 });
  try {
    render(<Panel />);
    await act(async () => {});
    expect(document.querySelectorAll(".board-row")).toHaveLength(6);
  } finally {
    settle();
  }
});

it("settles every fill on a board with more of them than one run's budget", async () => {
  // Fifty panels, each with room for six rows where it usually shows two.
  const ids = Array.from({ length: 50 }, (_, i) => `p${i}`);
  const restore = stubBoardLayout(Object.fromEntries(ids.map((id) => [id, 6 * 52])));
  try {
    render(<>{ids.map((id) => <Panel key={id} id={id} />)}</>);
    // Those over the budget measure again in the next frame.
    await waitFor(() => {
      expect(ids.filter((id) => document.querySelectorAll(`[data-panel="${id}"] .board-row`).length !== 6)).toEqual([]);
    });
  } finally {
    restore();
  }
});
