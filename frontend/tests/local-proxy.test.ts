// @vitest-environment node
import { mkdtemp, mkdir, writeFile, rm } from "node:fs/promises";
import * as http from "node:http";
import * as net from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { expect, it, vi } from "vitest";
import { createLocalProxy } from "../electron/local-proxy";

async function makeDist(): Promise<string> {
  const distDir = await mkdtemp(join(tmpdir(), "lumen-proxy-test-"));
  await mkdir(join(distDir, "assets"));
  await writeFile(join(distDir, "index.html"), "<html>Lumen</html>");
  await writeFile(join(distDir, "assets", "app-hash.js"), "export default 1");
  return distDir;
}

// fetch() won't send a forged Host header, so these go through node:http.
function statusFor(port: number, path: string, host: string): Promise<number> {
  return new Promise((resolve, reject) => {
    http
      .get({ hostname: "127.0.0.1", port, path, headers: { host }, agent: false }, (res) => {
        res.resume();
        resolve(res.statusCode ?? 0);
      })
      .on("error", reject);
  });
}

function upgradeFor(port: number, host: string): Promise<number | "destroyed"> {
  return new Promise((resolve) => {
    const req = http.request({
      hostname: "127.0.0.1",
      port,
      path: "/api/activity/ws",
      agent: false,
      headers: { host, connection: "Upgrade", upgrade: "websocket" },
    });
    req.on("upgrade", (res, socket) => {
      socket.destroy();
      resolve(res.statusCode ?? 0);
    });
    req.on("response", (res) => {
      res.resume();
      resolve(res.statusCode ?? 0);
    });
    req.on("error", () => resolve("destroyed"));
    req.end();
  });
}

// A backend and a proxy in front of it. `connections` counts what the proxy opened.
async function withBackend(
  handler: http.RequestListener,
  run: (context: { port: number; connections: () => number; stopBackend: () => Promise<void> }) => Promise<void>,
): Promise<void> {
  let connections = 0;
  const backend = http.createServer(handler);
  backend.keepAliveTimeout = 60_000;
  backend.on("connection", () => { connections += 1; });
  await new Promise<void>((resolve) => backend.listen(0, "127.0.0.1", resolve));
  const backendPort = (backend.address() as net.AddressInfo).port;
  const stopBackend = () => new Promise<void>((resolve) => {
    backend.close(() => resolve());
    backend.closeAllConnections();
  });
  const proxy = createLocalProxy({ distDir: "", getBackendUrl: () => `http://127.0.0.1:${backendPort}` });
  try {
    await run({ port: await proxy.start(0), connections: () => connections, stopBackend });
  } finally {
    proxy.close();
    await stopBackend();
  }
}

// Kept alive like the renderer's connections, so an answer that never ends hangs here too.
function request(
  port: number,
  path: string,
  { method = "GET", headers = {} }: { method?: string; headers?: http.OutgoingHttpHeaders } = {},
): Promise<{ status: number; body: string } | "broken off"> {
  return new Promise((resolve) => {
    const req = http.request(
      { hostname: "127.0.0.1", port, path, method, agent: false, headers: { connection: "keep-alive", ...headers } },
      (res) => {
        let body = "";
        res.on("data", (chunk: Buffer) => { body += chunk.toString(); });
        res.on("end", () => { req.destroy(); resolve({ status: res.statusCode ?? 0, body }); });
        res.on("error", () => resolve("broken off"));
      },
    );
    req.on("error", () => resolve("broken off"));
    req.end();
  });
}

it("reuses a saved origin, caches assets and falls back safely on port collisions", async () => {
  const distDir = await makeDist();
  const options = { distDir, getBackendUrl: () => "" };
  const first = createLocalProxy(options);
  const second = createLocalProxy(options);
  try {
    const savedPort = await first.start(0);
    const asset = await fetch(`http://127.0.0.1:${savedPort}/assets/app-hash.js`);
    expect(asset.headers.get("cache-control")).toBe("public, max-age=31536000, immutable");
    const document = await fetch(`http://127.0.0.1:${savedPort}/library`);
    expect(document.headers.get("cache-control")).toBe("no-cache");
    const fallbackPort = await second.start(savedPort);
    expect(fallbackPort).not.toBe(savedPort);
    first.close();
    expect(await first.start(savedPort)).toBe(savedPort);
  } finally {
    first.close(); second.close();
    await rm(distDir, { recursive: true, force: true });
  }
});

it("falls back on any listen error for the preferred port and only fails when port 0 does too", async () => {
  const distDir = await makeDist();
  const listen = net.Server.prototype.listen;
  let blocked: (port: unknown) => boolean = (port) => port === 48637;
  // What Windows reports for a port inside a Hyper-V/WSL/Docker excluded range.
  vi.spyOn(net.Server.prototype, "listen").mockImplementation(function (this: net.Server, ...args: unknown[]) {
    if (!blocked(args[0])) return Reflect.apply(listen, this, args) as net.Server;
    const error = Object.assign(new Error(`listen EACCES: permission denied 127.0.0.1:${String(args[0])}`), { code: "EACCES" });
    process.nextTick(() => this.emit("error", error));
    return this;
  });
  const proxy = createLocalProxy({ distDir, getBackendUrl: () => "" });
  try {
    const port = await proxy.start(48637);
    expect(port).toBeGreaterThan(0);
    expect(port).not.toBe(48637);
    expect((await fetch(`http://127.0.0.1:${port}/`)).status).toBe(200);
    proxy.close();

    blocked = () => true;
    await expect(proxy.start(48637)).rejects.toMatchObject({ code: "EACCES" });
  } finally {
    vi.restoreAllMocks();
    proxy.close();
    await rm(distDir, { recursive: true, force: true });
  }
});

it("rejects requests and upgrades whose Host is not the proxy's own loopback origin", async () => {
  const distDir = await makeDist();
  const backend = http.createServer((_req, res) => res.end("ok"));
  backend.on("upgrade", (_req, socket: net.Socket) => {
    socket.end("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n");
  });
  await new Promise<void>((resolve) => backend.listen(0, "127.0.0.1", resolve));
  const backendPort = (backend.address() as net.AddressInfo).port;
  const proxy = createLocalProxy({ distDir, getBackendUrl: () => `http://127.0.0.1:${backendPort}` });
  try {
    const port = await proxy.start(0);
    const foreign = `attacker.example:${port}`;
    expect(await statusFor(port, "/", `127.0.0.1:${port}`)).toBe(200);
    expect(await statusFor(port, "/", `localhost:${port}`)).toBe(200);
    expect(await statusFor(port, "/api/ping", `127.0.0.1:${port}`)).toBe(200);
    expect(await statusFor(port, "/", foreign)).toBe(403);
    expect(await statusFor(port, "/api/ping", foreign)).toBe(403);
    expect(await statusFor(port, "/", "127.0.0.1:1")).toBe(403);
    expect(await upgradeFor(port, `127.0.0.1:${port}`)).toBe(101);
    expect(await upgradeFor(port, foreign)).toBe("destroyed");
  } finally {
    proxy.close();
    backend.closeAllConnections();
    backend.close();
    await rm(distDir, { recursive: true, force: true });
  }
});

it("stops the backend's response when the renderer goes away, before and during the body", async () => {
  const started: string[] = [];
  const closed: string[] = [];
  await withBackend((req, res) => {
    if (req.url === "/api/ping") {
      res.end("ok");
      return;
    }
    started.push(req.url!);
    res.on("close", () => closed.push(req.url!));
    if (req.url === "/api/song") {
      res.writeHead(200, { "content-length": 30_000_000 });
      res.write("first bytes");
    }
  }, async ({ port }) => {
    // On a kept connection, where cancelling must not look like the backend closing it.
    await request(port, "/api/ping");
    const waiting = http.get({ hostname: "127.0.0.1", port, path: "/api/slow", agent: false }).on("error", () => {});
    await vi.waitFor(() => expect(started).toContain("/api/slow"), 5_000);
    waiting.destroy();
    await vi.waitFor(() => expect(closed).toEqual(["/api/slow"]), 5_000);

    const song = http.get({ hostname: "127.0.0.1", port, path: "/api/song", agent: false }, (res) => {
      res.on("error", () => {});
      res.once("data", () => song.destroy());
    }).on("error", () => {});
    await vi.waitFor(() => expect(closed).toEqual(["/api/slow", "/api/song"]), 5_000);
    expect(started).toEqual(["/api/slow", "/api/song"]);
  });
});

it("releases the backend when an upload is cancelled", async () => {
  let received = 0;
  let upload: "open" | "cut" | "complete" = "open";
  await withBackend((req) => {
    req.on("data", (chunk: Buffer) => { received += chunk.length; });
    req.on("end", () => { upload = "complete"; });
    req.on("error", () => { upload = "cut"; });
  }, async ({ port }) => {
    const req = http.request({
      hostname: "127.0.0.1", port, path: "/api/library/upload", method: "POST", agent: false,
      headers: { "content-length": 512 * 1024 * 1024 },
    }).on("error", () => {});
    req.write("part of a file");
    await vi.waitFor(() => expect(received).toBeGreaterThan(0), 5_000);
    req.destroy();
    await vi.waitFor(() => expect(upload).toBe("cut"), 5_000);
  });
});

it("releases the backend when it answers before an upload is through", async () => {
  let connection = "open";
  await withBackend((req, res) => {
    req.socket.on("close", () => { connection = "closed"; });
    req.once("data", () => {
      res.statusCode = 401;
      res.end("unauthorized");
    });
  }, async ({ port }) => {
    const answer = await new Promise<string>((resolve, reject) => {
      const req = http.request({
        hostname: "127.0.0.1", port, path: "/api/library/upload", method: "POST", agent: false,
        headers: { connection: "keep-alive", "content-length": 30_000_000 },
      }, (res) => {
        let body = "";
        res.on("data", (chunk: Buffer) => { body += chunk.toString(); });
        res.on("end", () => { req.destroy(); resolve(`${res.statusCode} ${body}`); });
      }).on("error", reject);
      req.write("part of a file");
    });
    expect(answer).toBe("401 unauthorized");
    await vi.waitFor(() => expect(connection).toBe("closed"), 4_000);
  });
});

it.each([
  ["closed", (socket: net.Socket) => socket.destroy()],
  ["reset", (socket: net.Socket) => socket.resetAndDestroy()],
])("breaks off a response whose backend connection is %s midway", async (_name, cut) => {
  await withBackend((req, res) => {
    res.writeHead(200, req.url === "/api/sized" ? { "content-length": 1000 } : {});
    res.write("half", () => cut(req.socket));
  }, async ({ port }) => {
    expect(await request(port, "/api/sized")).toBe("broken off");
    expect(await request(port, "/api/chunked")).toBe("broken off");
  });
});

it("answers 502 when the backend is down, except to an audio element", async () => {
  await withBackend((_req, res) => res.end("ok"), async ({ port, stopBackend }) => {
    await stopBackend();
    expect(await request(port, "/api/ping")).toMatchObject({ status: 502 });
    expect(await request(port, "/api/song", { headers: { range: "bytes=0-0" } })).toMatchObject({ status: 502 });
    const audio = { range: "bytes=4096-", "sec-fetch-dest": "audio" };
    expect(await request(port, "/api/song", { headers: audio })).toBe("broken off");
  });
});

it("keeps the backend connection through a pause longer than Node's default 5 s", async () => {
  await withBackend((_req, res) => res.end("ok"), async ({ port, connections }) => {
    await request(port, "/api/ping");
    await new Promise((resolve) => setTimeout(resolve, 5_500));
    expect(await request(port, "/api/ping")).toEqual({ status: 200, body: "ok" });
    expect(connections()).toBe(1);
  });
}, 15_000);

// Answers only a connection's first requests, those of warmUp(), and closes it on
// the next one, as a server does whose idle limit runs out just then.
function closesKeptConnections(seen: string[]): http.RequestListener {
  const kept = new WeakSet<net.Socket>();
  const warming: http.ServerResponse[] = [];
  return (req, res) => {
    if (req.url === "/api/warm") {
      kept.add(req.socket);
      // Together, so that each takes a connection of its own.
      if (warming.push(res) === 5) warming.forEach((waiting) => waiting.end("ok"));
      return;
    }
    seen.push(`${req.method} ${req.url}`);
    if (kept.has(req.socket) || req.url === "/api/broken") req.socket.destroy();
    else res.end("ok");
  };
}

async function warmUp(port: number): Promise<void> {
  await Promise.all(Array.from({ length: 5 }, () => request(port, "/api/warm")));
}

it("repeats a read once, on a new connection, when the backend had closed the kept one", async () => {
  const seen: string[] = [];
  await withBackend(closesKeptConnections(seen), async ({ port, connections }) => {
    await warmUp(port);
    expect(connections()).toBe(5);
    expect(await request(port, "/api/tracks")).toEqual({ status: 200, body: "ok" });
    expect(seen).toEqual(["GET /api/tracks", "GET /api/tracks"]);
    expect(connections()).toBe(6);
    seen.length = 0;
    expect(await request(port, "/api/broken")).toMatchObject({ status: 502 });
    expect(seen).toEqual(["GET /api/broken", "GET /api/broken"]);
  });
});

it.each([
  ["POST", "/api/favorites"],
  ["PUT", "/api/playlists/1"],
  ["DELETE", "/api/favorites/1"],
  ["GET", "/api/discovery/radio?seed=1&page=0"],
  ["GET", "/api/admin/tidal/auth/flow"],
])("never repeats %s %s, which can change something on the server", async (method, path) => {
  const seen: string[] = [];
  await withBackend(closesKeptConnections(seen), async ({ port }) => {
    await warmUp(port);
    expect(await request(port, path, { method })).toMatchObject({ status: 502 });
    expect(seen).toEqual([`${method} ${path}`]);
  });
});

it("uses the forward proxy Node is configured with, for the repeated request too", async () => {
  const seen: string[] = [];
  const kept = new WeakSet<net.Socket>();
  const forward = http.createServer((req, res) => {
    seen.push(req.url!);
    if (kept.has(req.socket)) {
      req.socket.destroy();
      return;
    }
    kept.add(req.socket);
    res.end("forwarded");
  });
  await new Promise<void>((resolve) => forward.listen(0, "127.0.0.1", resolve));
  // What NODE_USE_ENV_PROXY=1 and HTTP_PROXY do when Node starts.
  const { options } = http.globalAgent as unknown as { options: { proxyEnv?: Record<string, string> } };
  const before = options.proxyEnv;
  options.proxyEnv = { HTTP_PROXY: `http://127.0.0.1:${(forward.address() as net.AddressInfo).port}` };
  // Nothing listens there, so a direct request fails.
  const proxy = createLocalProxy({ distDir: "", getBackendUrl: () => "http://127.0.0.1:1" });
  try {
    const port = await proxy.start(0);
    expect(await request(port, "/api/first")).toEqual({ status: 200, body: "forwarded" });
    expect(await request(port, "/api/second")).toEqual({ status: 200, body: "forwarded" });
    expect(seen).toEqual(["first", "second", "second"].map((name) => `http://127.0.0.1:1/api/${name}`));
  } finally {
    options.proxyEnv = before;
    proxy.close();
    forward.closeAllConnections();
    forward.close();
  }
});

it("gives an upload all the time it needs, but not the headers before it", async () => {
  const distDir = await makeDist();
  const listen = vi.spyOn(net.Server.prototype, "listen");
  const proxy = createLocalProxy({ distDir, getBackendUrl: () => "" });
  try {
    await proxy.start(0);
    const server = listen.mock.contexts[0] as http.Server;
    expect(server.requestTimeout).toBe(0);
    expect(server.headersTimeout).toBeGreaterThan(0);
  } finally {
    vi.restoreAllMocks();
    proxy.close();
    await rm(distDir, { recursive: true, force: true });
  }
});
