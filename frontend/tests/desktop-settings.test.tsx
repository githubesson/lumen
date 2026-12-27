import { act, cleanup, fireEvent, render, renderHook, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useDesktopConfig } from "../src/lib/desktopConfig";
import { ServerSetting, useDesktopSettings } from "../src/components/DesktopSettings";
import { deferred } from "./deferred";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function Server() {
  const desktop = useDesktopSettings(true);
  return desktop ? <ServerSetting desktop={desktop} /> : null;
}

it("retries a rejected initial read with the window already mounted and ignores repeated Enter while switching", async () => {
  const read = deferred<never>();
  const check = deferred<{ ok: boolean; url: string }>();
  const config = { backendUrl: "https://old.example" };
  const getConfig = vi.fn().mockReturnValueOnce(read.promise).mockResolvedValue(config);
  const testServer = vi.fn(() => check.promise);
  const updateConfig = vi.fn().mockResolvedValue({ ok: true, config, changed: false });
  vi.stubGlobal("electron", { getConfig, testServer, updateConfig });
  const { result } = renderHook(useDesktopConfig);
  expect(result.current).toBeNull();
  await act(async () => read.reject(new Error("IPC unavailable")));
  expect(result.current).toEqual(config);
  expect(getConfig).toHaveBeenCalledTimes(2);
  render(<Server />);
  const field = screen.getByLabelText("Server URL");
  fireEvent.change(field, { target: { value: "https://new.example" } });
  fireEvent.keyDown(field, { key: "Enter" });
  fireEvent.keyDown(field, { key: "Enter", repeat: true });
  expect(testServer).toHaveBeenCalledOnce();
  await act(async () => check.resolve({ ok: true, url: "https://new.example" }));
  expect(updateConfig).toHaveBeenCalledExactlyOnceWith({ backendUrl: "https://new.example" });
});
