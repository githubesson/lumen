import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "@music-library/core";
import { formFetch, takeResponseFile } from "../lib/form-fetch";

const h = vi.hoisted(() => ({
  transfer: vi.fn(),
  present: new Set<string>(),
  unparseable: new Set<string>(),
  fetch: vi.fn(async (..._args: unknown[]) => new Response("{}")),
}));

vi.mock("expo-file-system", () => ({
  File: class {
    constructor(private uri: string) {
      if (h.unparseable.has(uri)) throw new Error("invalid URI");
    }
    get exists() {
      return h.present.has(this.uri);
    }
  },
}));
vi.mock("../modules/lumen-transfers", () => ({ transfer: h.transfer }));
vi.mock("whatwg-fetch", () => ({ fetch: h.fetch }));

type Part = { uri: string; name?: string } | { string: string };

/** A FormData shaped like React Native's, which lists its parts. */
function form(...parts: Part[]): FormData {
  return Object.assign(new FormData(), { getParts: () => parts });
}

describe("formFetch", () => {
  afterEach(() => vi.unstubAllEnvs());

  beforeEach(() => {
    h.transfer.mockReset();
    h.present.clear();
    h.unparseable.clear();
    h.fetch.mockClear();
  });

  it("keeps iOS custom story responses on disk and forwards the cancellation signal", async () => {
    vi.stubEnv("EXPO_OS", "ios");
    const uri = "file:///cache/source.jpg";
    const video = "file:///cache/output.mp4";
    h.present.add(uri);
    const signal = new AbortController().signal;
    const disposition = 'form-data; name="file"; filename="source.jpg"';
    const part = { uri, type: "image/jpeg", headers: { "content-disposition": disposition } };
    h.transfer.mockResolvedValue({ file: video, status: 200, contentType: "video/mp4" });
    const path = "https://lumen.test/api/tracks/t/story-background";
    const response = await formFetch(path, { method: "POST", body: form(part), signal });
    expect(h.transfer).toHaveBeenCalledWith(path, [{ uri, type: part.type, disposition }], signal);
    expect(response.headers.get("content-type")).toBe("video/mp4");
    expect(response.body).toBeNull();
    expect(takeResponseFile(response.clone())).toBeUndefined();
    expect(takeResponseFile(response)).toBe(video);
    expect(takeResponseFile(response)).toBeUndefined();
    expect(h.fetch).not.toHaveBeenCalled();
  });

  it("preserves Retry-After from an iOS library upload for the shared rate limit handler", async () => {
    vi.stubEnv("EXPO_OS", "ios");
    const uri = "file:///cache/source.flac";
    h.present.add(uri);
    const disposition = 'form-data; name="files"; filename="source.flac"';
    const part = { uri, type: "audio/flac", headers: { "content-disposition": disposition } };
    h.transfer.mockResolvedValue({
      status: 429, contentType: "text/plain", text: "rate limited", retryAfter: "17",
    });
    const response = await formFetch("https://lumen.test/api/library/upload", {
      method: "POST", body: form(part),
    });
    expect(response.status).toBe(429);
    expect(response.headers.get("Retry-After")).toBe("17");
    expect(await response.text()).toBe("rate limited");
    expect(h.fetch).not.toHaveBeenCalled();
  });

  it("sends uploads whose files are on the device through React Native's fetch", async () => {
    h.present.add("file:///cache/cover.jpg");
    const init = { method: "PUT", body: form({ string: "x" }, { uri: "file:///cache/cover.jpg", name: "cover.jpg" }) };

    await formFetch("/api/albums/a1/cover", init);
    expect(h.fetch).toHaveBeenCalledWith("/api/albums/a1/cover", init);
  });

  it("refuses an upload whose file has gone, instead of sending a request iOS never answers", async () => {
    const init = { method: "POST", body: form({ uri: "file:///cache/IMG_1.jpg", name: "IMG_1.jpg" }) };

    const err = await formFetch("/api/tracks/t1/story-background", init).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).message).toBe("IMG_1.jpg is no longer on this device. Choose it again.");
    expect(h.fetch).not.toHaveBeenCalled();
  });

  it("leaves URIs it can't check to React Native", async () => {
    h.unparseable.add("file:///odd");
    await formFetch("/api/library/upload", {
      method: "POST",
      body: form({ uri: "ph://asset-id" }, { uri: "file:///odd" }),
    });
    expect(h.fetch).toHaveBeenCalledTimes(1);
  });
});
