// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { type ReactNode } from "react";
import { api, ApiError, type Me } from "../src/api";
import { AuthProvider, useAuth } from "../src/auth/auth-core";
import type { Storage } from "../src/storage";

const h = vi.hoisted(() => ({
  me: vi.fn(),
  login: vi.fn(),
  logout: vi.fn(),
}));

vi.mock("../src/api", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../src/api")>();
  return {
    ...actual,
    api: {
      ...actual.api,
      me: h.me,
      login: h.login,
      logout: h.logout,
    },
  };
});

const registeredUser: Me = {
  id: "registered-user",
  username: "new-user",
  role: "user",
  must_reset_password: false,
};

const staleUser: Me = {
  id: "stale-user",
  username: "stale-user",
  role: "admin",
  must_reset_password: false,
};

describe("AuthProvider setMe", () => {
  let resolveInitialRefresh!: (me: Me) => void;
  let rejectInitialRefresh!: (error: unknown) => void;
  let storage: Storage;

  beforeEach(() => {
    h.me.mockReset();
    h.login.mockReset().mockResolvedValue(registeredUser);
    h.logout.mockReset().mockResolvedValue(undefined);
    h.me.mockImplementation(
      () =>
        new Promise<Me>((resolve, reject) => {
          resolveInitialRefresh = resolve;
          rejectInitialRefresh = reject;
        }),
    );
    storage = {
      getItem: vi.fn(async () => null),
      setItem: vi.fn(async () => {}),
      removeItem: vi.fn(async () => {}),
    };
  });

  it("adopts a registered user atomically and ignores an older refresh", async () => {
    function Wrapper({ children }: { children: ReactNode }) {
      return <AuthProvider sessionCache={storage}>{children}</AuthProvider>;
    }

    const { result } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    expect(result.current.status).toBe("loading");

    act(() => result.current.setMe(registeredUser));
    expect(result.current.status).toBe("authed");
    expect(result.current.me).toEqual(registeredUser);
    await act(async () => {});
    expect(storage.setItem).toHaveBeenCalledWith(
      "auth.me.v1",
      JSON.stringify(registeredUser),
    );

    await act(async () => {
      resolveInitialRefresh(staleUser);
      await Promise.resolve();
    });
    expect(result.current.status).toBe("authed");
    expect(result.current.me).toEqual(registeredUser);
  });

  it("ignores an older refresh that rejects after registration", async () => {
    function Wrapper({ children }: { children: ReactNode }) {
      return <AuthProvider sessionCache={storage}>{children}</AuthProvider>;
    }

    const { result } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    act(() => result.current.setMe(registeredUser));

    await act(async () => {
      rejectInitialRefresh(new ApiError(401, "unauthorized"));
      await Promise.resolve();
    });

    expect(result.current.status).toBe("authed");
    expect(result.current.me).toEqual(registeredUser);
    expect(storage.removeItem).not.toHaveBeenCalledWith("auth.me.v1");
  });

  it("moves to guest when the current refresh is unauthorized", async () => {
    function Wrapper({ children }: { children: ReactNode }) {
      return <AuthProvider sessionCache={storage}>{children}</AuthProvider>;
    }

    const { result } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});

    await act(async () => {
      rejectInitialRefresh(new ApiError(401, "unauthorized"));
      await Promise.resolve();
    });

    expect(result.current.status).toBe("guest");
    expect(result.current.me).toBeNull();
    expect(storage.removeItem).toHaveBeenCalledWith("auth.me.v1");
  });

  it("moves to guest and clears the cache when given null", async () => {
    function Wrapper({ children }: { children: ReactNode }) {
      return <AuthProvider sessionCache={storage}>{children}</AuthProvider>;
    }

    const { result } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    act(() => result.current.setMe(registeredUser));
    await act(async () => result.current.setMe(null));

    expect(result.current.status).toBe("guest");
    expect(result.current.me).toBeNull();
    expect(storage.removeItem).toHaveBeenCalledWith("auth.me.v1");
  });
});

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

describe("auth transitions", () => {
  let kv: Map<string, string>;
  let storage: Storage;
  beforeEach(() => {
    kv = new Map();
    storage = {
      async getItem(key) { return kv.get(key) ?? null; },
      async setItem(key, value) { kv.set(key, value); },
      async removeItem(key) { kv.delete(key); },
    };
    h.me.mockReset().mockResolvedValue(staleUser);
    h.login.mockReset().mockResolvedValue(registeredUser);
    h.logout.mockReset().mockResolvedValue(undefined);
  });
  function Wrapper({ children }: { children: ReactNode }) {
    return <AuthProvider sessionCache={storage}>{children}</AuthProvider>;
  }

  it("waits for the saved offline preference and preserves reset-required sessions until revalidation", async () => {
    const preference = deferred<boolean>();
    const cached = { ...registeredUser, must_reset_password: true };
    kv.set("auth.me.v1", JSON.stringify(cached));
    let online = false;
    const isOffline = () => online ? false : preference.promise;
    function Offline({ children }: { children: ReactNode }) {
      return <AuthProvider sessionCache={storage} isOffline={isOffline}>{children}</AuthProvider>;
    }
    const { result } = renderHook(() => useAuth(), { wrapper: Offline });
    await act(async () => {});
    expect(result.current.status).toBe("loading");
    expect(h.me).not.toHaveBeenCalled();
    await act(async () => preference.resolve(true));
    expect(result.current.me).toEqual(cached);
    expect(h.me).not.toHaveBeenCalled();
    online = true;
    h.me.mockRejectedValueOnce(new ApiError(401, "unauthorized"));
    await act(async () => result.current.refresh());
    expect(result.current.status).toBe("guest");
    expect(result.current.me).toBeNull();
    expect(kv.has("auth.me.v1")).toBe(false);
  });

  it.each([
    { raw: JSON.stringify(registeredUser), signedOut: true },
    { raw: JSON.stringify({ id: registeredUser.id }), signedOut: false },
    { raw: "{", signedOut: false },
  ])("never restores unsafe offline credentials ($raw, signed out $signedOut)", async ({ raw, signedOut }) => {
    kv.set("auth.me.v1", raw);
    if (signedOut) kv.set("auth.signed-out.v1", "1");
    const isOffline = () => true;
    function Offline({ children }: { children: ReactNode }) {
      return <AuthProvider sessionCache={storage} isOffline={isOffline}>{children}</AuthProvider>;
    }
    const { result } = renderHook(() => useAuth(), { wrapper: Offline });
    await act(async () => {});
    expect(result.current.status).toBe("guest");
    expect(result.current.me).toBeNull();
    expect(h.me).not.toHaveBeenCalled();
  });

  it("rechecks the cookie when the network returns during the offline cache read", async () => {
    kv.set("auth.me.v1", JSON.stringify(registeredUser));
    const isOffline = vi.fn().mockReturnValueOnce(true).mockReturnValue(false);
    function Offline({ children }: { children: ReactNode }) {
      return <AuthProvider sessionCache={storage} isOffline={isOffline}>{children}</AuthProvider>;
    }
    const { result } = renderHook(() => useAuth(), { wrapper: Offline });
    await act(async () => {});
    expect(h.me).toHaveBeenCalledOnce();
    expect(result.current.me).toEqual(staleUser);
  });

  it("ignores a /me response that arrives after login", async () => {
    const old = deferred<Me>();
    h.me.mockReturnValueOnce(old.promise);
    const { result } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    await act(async () => { await result.current.login("new", "password"); });
    await act(async () => old.resolve(staleUser));
    expect(result.current.me).toEqual(registeredUser);
    expect(JSON.parse(kv.get("auth.me.v1")!)).toEqual(registeredUser);
  });

  it("ignores an outstanding refresh after logout", async () => {
    const { result } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    const old = deferred<Me>();
    h.me.mockReturnValueOnce(old.promise);
    let refresh!: Promise<void>;
    act(() => { refresh = result.current.refresh(); });
    await act(async () => {});
    await act(async () => result.current.logout());
    await act(async () => { old.resolve(staleUser); await refresh; });
    expect(result.current.status).toBe("guest");
    expect(kv.has("auth.me.v1")).toBe(false);
  });

  it("preserves offline logout across refresh and cold launch despite a surviving cookie", async () => {
    const first = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    h.logout.mockRejectedValueOnce(new TypeError("offline"));
    await act(async () => first.result.current.logout());
    expect(first.result.current.status).toBe("guest");
    await act(async () => first.result.current.refresh());
    first.unmount();
    const second = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    expect(second.result.current.status).toBe("guest");
    expect(h.me).toHaveBeenCalledTimes(1);
    await act(async () => { await second.result.current.login("new", "password"); });
    expect(second.result.current.me).toEqual(registeredUser);
    expect(kv.has("auth.signed-out.v1")).toBe(false);
  });

  it("revokes the cookie only after a preceding login request finishes", async () => {
    const { result } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    const delayedLogin = deferred<Me>();
    h.login.mockReturnValueOnce(delayedLogin.promise);
    let login!: Promise<Me>;
    let logout!: Promise<void>;
    act(() => { login = result.current.login("new", "password"); });
    await act(async () => {});
    act(() => { logout = result.current.logout(); });
    await act(async () => {});
    expect(h.logout).not.toHaveBeenCalled();
    await act(async () => { delayedLogin.resolve(registeredUser); await login; await logout; });
    expect(h.logout).toHaveBeenCalledOnce();
    expect(result.current.status).toBe("guest");
  });

  it("runs beforeLogout while the session still works, and signs out even if it fails", async () => {
    const calls: string[] = [];
    h.logout.mockImplementation(async () => { calls.push("logout"); });
    const beforeLogout = vi.fn(async () => {
      calls.push("before");
      throw new Error("offline");
    });
    const { result } = renderHook(() => useAuth(), {
      wrapper: ({ children }: { children: ReactNode }) => (
        <AuthProvider sessionCache={storage} beforeLogout={beforeLogout}>{children}</AuthProvider>
      ),
    });
    await act(async () => {});
    await act(async () => result.current.logout());
    expect(calls).toEqual(["before", "logout"]);
    expect(result.current.status).toBe("guest");
  });

  it("keeps the current identity if neither storage nor server can complete logout", async () => {
    const { result } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    storage.setItem = async () => { throw new Error("storage unavailable"); };
    h.logout.mockRejectedValueOnce(new TypeError("offline"));
    await act(async () => { await expect(result.current.logout()).rejects.toThrow("offline"); });
    expect(h.logout).toHaveBeenCalledOnce();
    expect(result.current.me).toEqual(staleUser);
  });
});

describe("showing the cached user at launch", () => {
  const cached: Me = { ...registeredUser, id: "cached-user", username: "cached" };
  let kv: Map<string, string>;
  let storage: Storage;
  let check: ReturnType<typeof deferred<Me>>;
  const onCachedSession = vi.fn();
  const send = vi.fn(async () => Response.json({}));

  beforeEach(() => {
    kv = new Map([["auth.me.v1", JSON.stringify(cached)]]);
    storage = {
      async getItem(key) { return kv.get(key) ?? null; },
      async setItem(key, value) { kv.set(key, value); },
      async removeItem(key) { kv.delete(key); },
    };
    check = deferred<Me>();
    h.me.mockReset().mockReturnValue(check.promise);
    h.login.mockReset().mockResolvedValue(registeredUser);
    h.logout.mockReset().mockResolvedValue(undefined);
    onCachedSession.mockReset();
    send.mockClear();
    vi.stubGlobal("fetch", send);
  });
  afterEach(async () => {
    // Settles whatever a test left waiting, so no hold outlives it.
    await act(async () => check.resolve(cached));
    vi.unstubAllGlobals();
  });

  async function launch() {
    const states: string[] = [];
    const view = renderHook(() => {
      const auth = useAuth();
      states.push(`${auth.status}:${auth.me?.id ?? ""}:${auth.confirmed}`);
      return auth;
    }, {
      wrapper: ({ children }: { children: ReactNode }) => (
        <AuthProvider sessionCache={storage} onCachedSession={onCachedSession}>{children}</AuthProvider>
      ),
    });
    await act(async () => {});
    return { ...view, states };
  }

  it("doesn't wait for a silent server, and holds requests until it answers", async () => {
    const { result, states } = await launch();
    // Never "authed" and confirmed in between, which would open sockets.
    expect([...new Set(states)]).toEqual(["loading::true", "authed:cached-user:false"]);
    expect(onCachedSession).toHaveBeenCalledOnce();
    const write = api.favorite("track");
    await act(async () => {});
    expect(send).not.toHaveBeenCalled();

    // Same user, new role: the UI follows, and the held write goes out.
    const promoted: Me = { ...cached, role: "admin" };
    await act(async () => check.resolve(promoted));
    await write;
    expect(send).toHaveBeenCalledOnce();
    expect(result.current).toMatchObject({ status: "authed", me: promoted, confirmed: true });
    expect(JSON.parse(kv.get("auth.me.v1")!)).toEqual(promoted);
  });

  it("signs out when the server rejects the session, dropping held requests", async () => {
    const { result } = await launch();
    const write = expect(api.favorite("track")).rejects.toMatchObject({ name: "AbortError" });
    await act(async () => check.reject(new ApiError(401, "unauthorized")));
    await write;
    expect(result.current).toMatchObject({ status: "guest", me: null, confirmed: true });
    expect(kv.has("auth.me.v1")).toBe(false);
    expect(send).not.toHaveBeenCalled();
  });

  it("gives way to a different account without sending the old one's requests", async () => {
    const { result } = await launch();
    const write = expect(api.favorite("track")).rejects.toMatchObject({ name: "AbortError" });
    await act(async () => check.resolve(staleUser));
    await write;
    expect(result.current).toMatchObject({ status: "authed", me: staleUser, confirmed: true });
    expect(send).not.toHaveBeenCalled();
    await api.favorite("track");
    expect(send).toHaveBeenCalledOnce();
  });

  it.each([new ApiError(502, "bad gateway"), new TypeError("offline")])(
    "carries on as the cached user when the server can't answer (%s)", async (error) => {
      const { result } = await launch();
      const read = api.getTrack("track");
      // Whose session this would write to isn't known: the user gets to retry.
      const write = expect(api.favorite("track")).rejects.toMatchObject({ status: 0 });
      await act(async () => check.reject(error));
      await Promise.all([read, write]);
      expect(result.current).toMatchObject({ status: "authed", me: cached, confirmed: true });
      expect(send).toHaveBeenCalledOnce();
      await api.favorite("track");
      expect(send).toHaveBeenCalledTimes(2);
    });

  it("applies a password reset the server now requires", async () => {
    const { result } = await launch();
    await act(async () => check.resolve({ ...cached, must_reset_password: true }));
    expect(result.current.me?.must_reset_password).toBe(true);
  });

  it.each([
    ["the user signed out", { "auth.signed-out.v1": "1" }, "guest"],
    ["they must reset their password", { "auth.me.v1": JSON.stringify({ ...cached, must_reset_password: true }) }, "loading"],
    ["the cache is unreadable", { "auth.me.v1": "{" }, "loading"],
  ])("shows nobody early when %s", async (_why, saved, status) => {
    for (const [key, value] of Object.entries(saved)) kv.set(key, value);
    const { result } = await launch();
    expect(result.current).toMatchObject({ status, me: null, confirmed: true });
    expect(onCachedSession).not.toHaveBeenCalled();
    expect(h.me).toHaveBeenCalledTimes(status === "guest" ? 0 : 1);
  });

  it("waits for the server when the platform hasn't opted in", async () => {
    const { result } = renderHook(() => useAuth(), {
      wrapper: ({ children }: { children: ReactNode }) => (
        <AuthProvider sessionCache={storage}>{children}</AuthProvider>
      ),
    });
    await act(async () => {});
    expect(result.current).toMatchObject({ status: "loading", me: null });
  });

  it.each([
    ["accepts", (late: typeof check) => late.resolve(cached)],
    ["rejects", (late: typeof check) => late.reject(new ApiError(401, "unauthorized"))],
  ])("keeps a logout, then a login, that finish before the server %s the cached user", async (_name, answer) => {
    const { result } = await launch();
    const write = expect(api.favorite("track")).rejects.toMatchObject({ name: "AbortError" });
    const revoked = deferred<undefined>();
    h.logout.mockReturnValueOnce(revoked.promise);
    let logout!: Promise<void>;
    act(() => { logout = result.current.logout(); });
    await act(async () => {});
    // Still unconfirmed while it signs out, so nothing starts for this user.
    expect(result.current.confirmed).toBe(false);
    const last = expect(api.unfavorite("track")).rejects.toMatchObject({ name: "AbortError" });
    await act(async () => { revoked.resolve(undefined); await logout; });
    await write;
    await last;
    expect(result.current).toMatchObject({ status: "guest", me: null, confirmed: true });

    await act(async () => { await result.current.login("new", "password"); });
    await act(async () => answer(check));
    expect(result.current).toMatchObject({ status: "authed", me: registeredUser, confirmed: true });
    expect(JSON.parse(kv.get("auth.me.v1")!)).toEqual(registeredUser);
    expect(send).not.toHaveBeenCalled();
  });

  it("shows the cached user only at launch, never over a later answer", async () => {
    const { result } = await launch();
    await act(async () => check.resolve(staleUser));
    kv.set("auth.me.v1", JSON.stringify(cached));
    const later = deferred<Me>();
    h.me.mockReturnValueOnce(later.promise);
    let refresh!: Promise<void>;
    act(() => { refresh = result.current.refresh(); });
    await act(async () => {});
    expect(result.current).toMatchObject({ me: staleUser, confirmed: true });
    await act(async () => { later.resolve(staleUser); await refresh; });
    expect(onCachedSession).toHaveBeenCalledOnce();
  });
});

describe("startup connection errors", () => {
  const Wrapper = ({ children }: { children: ReactNode }) => <AuthProvider>{children}</AuthProvider>;

  beforeEach(() => { h.me.mockReset(); });

  it("exposes a connection failure and clears it when retry succeeds", async () => {
    h.me.mockRejectedValueOnce(new TypeError("offline"));
    const { result, unmount } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    expect(result.current.status).toBe("guest");
    expect(result.current.me).toBeNull();
    expect(result.current.refreshError).toContain("Could not connect");

    const retry = deferred<Me>();
    h.me.mockReturnValueOnce(retry.promise);
    let pending!: Promise<void>;
    act(() => { pending = result.current.refresh(); });
    expect(result.current.status).toBe("loading");
    expect(result.current.refreshError).toBeNull();
    await act(async () => { retry.resolve(registeredUser); await pending; });
    expect(result.current.status).toBe("authed");
    expect(result.current.me).toEqual(registeredUser);
    unmount();
  });

  it("treats a rejected session as signed out, not a connection failure", async () => {
    h.me.mockRejectedValueOnce(new ApiError(401, "Unauthorized"));
    const { result, unmount } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    expect(result.current.status).toBe("guest");
    expect(result.current.refreshError).toBeNull();
    unmount();
  });

  it("does not restore an old connection error after a new login", async () => {
    const old = deferred<Me>();
    h.me.mockReturnValueOnce(old.promise);
    h.login.mockResolvedValueOnce(registeredUser);
    const { result, unmount } = renderHook(() => useAuth(), { wrapper: Wrapper });
    await act(async () => {});
    await act(async () => { await result.current.login("user", "password"); });
    await act(async () => { old.reject(new TypeError("offline")); });
    expect(result.current.me).toEqual(registeredUser);
    expect(result.current.refreshError).toBeNull();
    unmount();
  });
});
