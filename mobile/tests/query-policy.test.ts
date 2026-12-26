import { describe, expect, it, vi } from "vitest";
import { QueryClient } from "@tanstack/react-query";
import { ApiError } from "@music-library/core";
import { retryQuery } from "../lib/query-policy";

/** How often a read that always fails with `error` is asked for. */
async function attempts(error: Error): Promise<number> {
  const queryFn = vi.fn().mockRejectedValue(error);
  const client = new QueryClient({ defaultOptions: { queries: { retry: retryQuery, retryDelay: 0 } } });
  await expect(client.fetchQuery({ queryKey: ["read"], queryFn, retry: retryQuery })).rejects.toBe(error);
  return queryFn.mock.calls.length;
}

describe("retryQuery", () => {
  it("takes the server's no for an answer", async () => {
    expect(await attempts(new ApiError(404, "no lyrics"))).toBe(1);
    expect(await attempts(new ApiError(403, "not yours"))).toBe(1);
  });

  it("tries once more when the request itself went wrong", async () => {
    expect(await attempts(new ApiError(0, "Couldn't reach the server. Try again."))).toBe(2);
    expect(await attempts(new ApiError(502, "bad gateway"))).toBe(2);
    expect(await attempts(new TypeError("Network request failed"))).toBe(2);
  });
});
