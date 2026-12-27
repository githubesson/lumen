import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ShareDialog } from "../src/components/ShareDialog";
import { copyText } from "../src/lib/clipboard";
import SharePreview from "../src/pages/SharePreview";
import { silenceAudio } from "./audio-player";

vi.mock("../src/lib/clipboard", () => ({ copyText: vi.fn() }));
vi.mock("../src/lib/useTrackDetail", () => ({
  useTrackDetail: () => ({ track: { id: "song", title: "Test", duration_ms: 100000 } }),
}));

beforeEach(() => {
  silenceAudio(false);
  vi.mocked(copyText).mockResolvedValue(true);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.clearAllMocks();
});

const url = "https://example.com/track/song?t=0&sig=test";

function openPicker() {
  const view = render(<ShareDialog open trackId="song" onClose={vi.fn()} />);
  const slider = screen.getByLabelText("Move clip window");
  fireEvent.keyDown(slider, { key: "Home" });
  return { ...view, slider, copy: screen.getByText("Copy share link") };
}

it("drops a pending link before copying when the selected clip changes", async () => {
  let finish!: (response: Response) => void;
  const pending = new Promise<Response>((resolve) => { finish = resolve; });
  const request = vi.fn().mockReturnValue(pending);
  vi.stubGlobal("fetch", request);
  const { slider, copy } = openPicker();
  fireEvent.click(copy);
  expect(request).toHaveBeenCalledOnce();
  fireEvent.keyDown(slider, { key: "ArrowRight" });
  await act(async () => { finish(Response.json({ url })); });
  expect(copyText).not.toHaveBeenCalled();
  expect(screen.queryByText(url)).toBeNull();
});

it("does not start a pending clip download after the dialog closes", async () => {
  let finish!: (response: Response) => void;
  const request = vi.fn().mockReturnValue(new Promise<Response>((resolve) => { finish = resolve; }));
  vi.stubGlobal("fetch", request);
  const download = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
  const { rerender } = openPicker();
  fireEvent.click(screen.getByText("Download video"));
  expect(request).toHaveBeenCalledOnce();
  rerender(<ShareDialog open={false} trackId={null} onClose={vi.fn()} />);
  await act(async () => { finish(Response.json({ url })); });
  expect(download).not.toHaveBeenCalled();
});

it("keeps a minted link at the start boundary and discards late clipboard feedback", async () => {
  const request = vi.fn().mockImplementation(() => Promise.resolve(Response.json({ url })));
  vi.stubGlobal("fetch", request);
  const { slider, copy } = openPicker();
  fireEvent.click(copy);
  await screen.findByText(url);
  fireEvent.keyDown(slider, { key: "ArrowLeft" });
  expect(screen.getByText(url)).toBeTruthy();
  let finish!: (ok: boolean) => void;
  vi.mocked(copyText).mockReturnValueOnce(new Promise((resolve) => { finish = resolve; }));
  await act(async () => { fireEvent.click(copy); });
  expect(copyText).toHaveBeenCalledTimes(2);
  expect(request).toHaveBeenCalledOnce();
  fireEvent.keyDown(slider, { key: "ArrowRight" });
  await act(async () => { finish(false); });
  expect(screen.queryByRole("alert")).toBeNull();
});

it("reports preview playback failure and clears it on a successful retry", async () => {
  vi.mocked(HTMLMediaElement.prototype.play).mockRejectedValueOnce(new Error("offline"));
  openPicker();
  fireEvent.click(screen.getByText("Play preview"));
  expect((await screen.findByRole("alert")).textContent).toContain("play this preview");
  fireEvent.click(screen.getByText("Play preview"));
  await screen.findByText("Pause preview");
  expect(screen.queryByRole("alert")).toBeNull();
});

async function openPublicPreview() {
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(Response.json({
    track_id: "song", title: "Test", preview_url: "/video", canonical_url: url, preview_duration_sec: 20,
  })));
  render(
    <MemoryRouter initialEntries={["/track/song?t=0&sig=test"]}>
      <Routes><Route path="/track/:id" element={<SharePreview />} /></Routes>
    </MemoryRouter>,
  );
  return screen.findByLabelText("Seek preview");
}

it("reports failures in the public player without losing the shared track", async () => {
  vi.mocked(HTMLMediaElement.prototype.play).mockRejectedValueOnce(new Error("offline"));
  vi.mocked(copyText).mockResolvedValueOnce(false);
  await openPublicPreview();
  fireEvent.click(screen.getByLabelText("Play preview"));
  expect((await screen.findByRole("alert")).textContent).toContain("play this preview");
  fireEvent.click(screen.getByText("Copy link"));
  await screen.findByText(/address bar/);
  fireEvent.click(screen.getByText("Copy link"));
  await screen.findByText("Copied");
  expect(screen.queryByRole("alert")).toBeNull();
});

it("stops a public preview drag on cancellation", async () => {
  const slider = await openPublicPreview();
  vi.spyOn(slider, "getBoundingClientRect").mockReturnValue({ left: 0, width: 100 } as DOMRect);
  const pointer = (target: Element | Window, type: string, clientX: number) => {
    const event = new MouseEvent(type, { bubbles: true, clientX });
    Object.defineProperty(event, "pointerId", { value: 3 });
    fireEvent(target, event);
  };
  pointer(slider, "pointerdown", 10);
  pointer(window, "pointermove", 40);
  expect(slider.getAttribute("aria-valuenow")).toBe("40");
  pointer(window, "pointercancel", 40);
  pointer(window, "pointermove", 90);
  expect(slider.getAttribute("aria-valuenow")).toBe("40");
});
