import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useTrackContextMenu } from "../src/lib/useTrackContextMenu";
import { deferred } from "./deferred";

const chunk = deferred<void>();
vi.mock("../src/components/TrackContextMenu", async () => {
  await chunk.promise;
  return { default: ({ onClose }: { onClose: () => void }) =>
    <div role="menu"><button onClick={onClose}>Close</button></div> };
});
afterEach(cleanup);

const track = { id: "track", title: "Song", duration_ms: 1000 };
function Row() {
  const { bind, menu } = useTrackContextMenu();
  return (
    <>
      <div onContextMenu={bind(track)}>Song row</div>
      {menu}
    </>
  );
}

it("cancels a pending menu on Escape and reopens it synchronously after its first render", async () => {
  render(<Row />);
  const row = screen.getByText("Song row");
  fireEvent.contextMenu(row);
  fireEvent.keyDown(window, { key: "Escape" });
  await act(async () => {
    chunk.resolve();
    await vi.dynamicImportSettled();
  });
  expect(screen.queryByRole("menu")).toBeNull();

  // React.lazy may suspend on its first render even with the chunk loaded.
  fireEvent.contextMenu(row);
  fireEvent.click(await screen.findByRole("button", { name: "Close" }));
  expect(screen.queryByRole("menu")).toBeNull();
  fireEvent.contextMenu(row);
  expect(screen.getByRole("menu")).toBeTruthy();
});
