import { deferred } from "./deferred";
import { createRef, type ReactNode } from "react";
import { act, cleanup, render, renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { AudioOutputProvider, useAudioOutput, useAudioOutputDevices } from "../src/lib/audioOutput";

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

function setup(labels: string[]) {
  const media = Object.assign(new EventTarget(), {
    enumerateDevices: vi.fn().mockResolvedValue(
      labels.map((label, i) => ({ kind: "audiooutput", deviceId: `d${i}`, label })),
    ),
    getUserMedia: vi.fn().mockResolvedValue({ getTracks: () => [{ stop: vi.fn() }] }),
  });
  const original = Object.getOwnPropertyDescriptor(navigator, "mediaDevices");
  Object.defineProperty(navigator, "mediaDevices", { configurable: true, value: media });
  Object.defineProperty(HTMLMediaElement.prototype, "setSinkId", { configurable: true, value: vi.fn().mockResolvedValue(undefined) });
  const ref = createRef<HTMLAudioElement>();
  Object.defineProperty(ref, "current", { value: document.createElement("audio") });
  const restore = () => {
    if (original) Object.defineProperty(navigator, "mediaDevices", original);
    else Reflect.deleteProperty(navigator, "mediaDevices");
    Reflect.deleteProperty(HTMLMediaElement.prototype, "setSinkId");
  };
  return { media, refs: [ref], restore };
}

function Devices({ active }: { active: boolean }) { useAudioOutputDevices(active); return null; }

it("opens the microphone only while the output row shows, never on startup or device changes", async () => {
  const { media, refs, restore } = setup(["", ""]);
  try {
    const { rerender } = render(<AudioOutputProvider audioRefs={refs}><Devices active={false} /></AudioOutputProvider>);
    await act(async () => {});
    expect(media.getUserMedia).not.toHaveBeenCalled();
    rerender(<AudioOutputProvider audioRefs={refs}><Devices active /></AudioOutputProvider>);
    await act(async () => {});
    expect(media.getUserMedia).toHaveBeenCalledTimes(1);
    const listed = media.enumerateDevices.mock.calls.length;
    await act(async () => { media.dispatchEvent(new Event("devicechange")); });
    expect(media.enumerateDevices).toHaveBeenCalledTimes(listed + 1);
    expect(media.getUserMedia).toHaveBeenCalledTimes(1);
    rerender(<AudioOutputProvider audioRefs={refs}><Devices active={false} /></AudioOutputProvider>);
    await act(async () => { media.dispatchEvent(new Event("devicechange")); });
    expect(media.enumerateDevices).toHaveBeenCalledTimes(listed + 1);
  } finally {
    cleanup();
    restore();
  }
});

it("skips the microphone when device names are already visible", async () => {
  const { media, refs, restore } = setup(["Speakers", "Headphones"]);
  try {
    render(<AudioOutputProvider audioRefs={refs}><Devices active /></AudioOutputProvider>);
    await act(async () => {});
    expect(media.enumerateDevices).toHaveBeenCalled();
    expect(media.getUserMedia).not.toHaveBeenCalled();
  } finally {
    cleanup();
    restore();
  }
});

function desktopOutput(audioSinkId?: string) {
  const { refs, restore } = setup(["Speaker"]);
  const saveTweaks = vi.fn().mockResolvedValue({ ok: true });
  const getTweaks = vi.fn().mockResolvedValue({ audioSinkId, tweaks: {} });
  vi.stubGlobal("electron", { getTweaks, saveTweaks });
  const sink = vi.mocked(refs[0].current!.setSinkId);
  const mount = () => renderHook(useAudioOutput, {
    wrapper: ({ children }: { children: ReactNode }) => (
      <AudioOutputProvider audioRefs={refs}>{children}</AudioOutputProvider>
    ),
  });
  return { mount, sink, getTweaks, saveTweaks, restore: () => {
    cleanup();
    restore();
    localStorage.removeItem("player:sinkId");
    vi.unstubAllGlobals();
  } };
}

it.each(["web", "desktop"])("uses the default for one %s session when a saved sink disappears", async (platform) => {
  const { mount, sink, saveTweaks, restore } = desktopOutput("headset");
  try {
    if (platform === "web") {
      vi.unstubAllGlobals();
      localStorage.setItem("player:sinkId", "headset");
    }
    sink.mockRejectedValueOnce(new DOMException("Missing", "NotFoundError"));
    const first = mount();
    await act(async () => {});
    expect(sink.mock.calls).toEqual([["headset"], [""]]);
    expect(first.result.current.deviceId).toBe("");
    expect(localStorage.getItem("player:sinkId")).toBe("headset");
    expect(saveTweaks).not.toHaveBeenCalled();
    first.unmount();

    const second = mount();
    await act(async () => {});
    expect(second.result.current.deviceId).toBe("headset");
    expect(sink).toHaveBeenLastCalledWith("headset");
    await act(() => second.result.current.selectDevice(""));
    expect(localStorage.getItem("player:sinkId")).toBeNull();
    if (platform === "desktop") expect(saveTweaks).toHaveBeenLastCalledWith({ audioSinkId: "" });
  } finally { restore(); }
});

it.each(["", undefined])("distinguishes an explicit default from an unmigrated sink (%s)", async (value) => {
  const { mount, sink, saveTweaks, restore } = desktopOutput(value);
  try {
    localStorage.setItem("player:sinkId", "old");
    const { result } = mount();
    await act(async () => {});
    expect(result.current.deviceId).toBe(value ?? "old");
    if (value === undefined) {
      expect(saveTweaks).toHaveBeenCalledWith({ audioSinkId: "old" });
      expect(sink).toHaveBeenCalledWith("old");
    } else {
      expect(localStorage.getItem("player:sinkId")).toBeNull();
      expect(sink).not.toHaveBeenCalledWith("old");
    }
  } finally { restore(); }
});

it("doesn't let a late missing-device failure reset a newer choice", async () => {
  const { mount, sink, saveTweaks, restore } = desktopOutput("old");
  try {
    const old = deferred<void>();
    sink.mockReturnValueOnce(old.promise);
    const { result } = mount();
    await act(async () => {});
    await act(() => result.current.selectDevice("new"));
    await act(async () => old.reject(new DOMException("Missing", "NotFoundError")));
    expect(result.current.deviceId).toBe("new");
    expect(result.current.error).toBeNull();
    expect(localStorage.getItem("player:sinkId")).toBe("new");
    expect(sink).toHaveBeenLastCalledWith("new");
    expect(saveTweaks).toHaveBeenLastCalledWith({ audioSinkId: "new" });
  } finally { restore(); }
});
