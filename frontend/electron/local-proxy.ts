import * as path from "node:path";
import * as http from "node:http";
import * as https from "node:https";
import * as fsp from "node:fs/promises";
import { createHash } from "node:crypto";
import { pipeline } from "node:stream";
import type { IncomingMessage, ServerResponse } from "node:http";
import type { Duplex } from "node:stream";

const MIME: Record<string, string> = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".json": "application/json; charset=utf-8",
  ".svg": "image/svg+xml",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".gif": "image/gif",
  ".webp": "image/webp",
  ".ico": "image/x-icon",
  ".woff": "font/woff",
  ".woff2": "font/woff2",
  ".ttf": "font/ttf",
  ".map": "application/json; charset=utf-8",
  ".txt": "text/plain; charset=utf-8",
};

const FONT_CSS_ORIGIN = "https://fonts.googleapis.com";
const FONT_FILE_ORIGIN = "https://fonts.gstatic.com";

// How long an idle connection to the server is kept for the next request.
// Node's default of 5 s is over before the next click, and connecting again
// costs several round trips. Kept below the idle limits of the servers it
// talks to (load balancers 60 s, nginx 65-75 s, the backend 2 min), so that
// this side normally closes first.
const UPSTREAM_IDLE_MS = 55_000;

// Reads that change something on the server too (a radio station is saved, a
// TIDAL sign-in completed), so they are never sent twice.
const READ_WITH_EFFECT = /^\/api\/(discovery\/radio|admin\/tidal\/auth\/)/;

// Node's default agent with some options changed. The others carry the forward
// proxy that NODE_USE_ENV_PROXY turns on.
function createAgent(transport: typeof http | typeof https, options: http.AgentOptions): http.Agent {
  const defaults = (transport.globalAgent as https.Agent).options;
  return new transport.Agent({ ...defaults, ...options });
}

export interface LocalProxy {
  readonly port: number;
  start(preferredPort?: number): Promise<number>;
  close(): void;
}

export function createLocalProxy(options: {
  distDir: string;
  getBackendUrl: () => string;
}): LocalProxy {
  let port = 0;
  let server: http.Server | null = null;
  let inlineScriptHashes: string[] | null = null;
  const httpAgent = createAgent(http, { timeout: UPSTREAM_IDLE_MS });
  const httpsAgent = createAgent(https, { timeout: UPSTREAM_IDLE_MS });

  function mimeFor(filePath: string): string {
    return MIME[path.extname(filePath).toLowerCase()] ?? "application/octet-stream";
  }

  // The proxy listens on a predictable port, so a DNS-rebinding page
  // (attacker.example:48637 resolving to 127.0.0.1) could otherwise use it as
  // a relay to the backend. Browsers send the page's own hostname as Host, so
  // only the loopback names the app itself loads from are accepted.
  function isAllowedHost(req: IncomingMessage): boolean {
    const host = req.headers.host?.toLowerCase();
    return host === `127.0.0.1:${port}` || host === `localhost:${port}`;
  }

  function proxyApi(req: IncomingMessage, res: ServerResponse): void {
    const backendUrl = options.getBackendUrl();
    if (!backendUrl) {
      res.writeHead(503, { "Content-Type": "text/plain; charset=utf-8" });
      res.end("Backend not configured");
      return;
    }
    let target: URL;
    try {
      target = new URL(req.url ?? "/", backendUrl);
    } catch (error) {
      res.writeHead(502, { "Content-Type": "text/plain; charset=utf-8" });
      res.end(`Invalid backend URL: ${(error as Error).message}`);
      return;
    }
    const transport = target.protocol === "https:" ? https : http;
    const headers = { ...req.headers, host: target.host };
    delete headers["content-length"];
    const canRepeat =
      (req.method === "GET" || req.method === "HEAD") && !READ_WITH_EFFECT.test(target.pathname);
    const send = (agent: http.Agent): void => {
      const upstream = transport.request(
        {
          protocol: target.protocol,
          hostname: target.hostname,
          port: target.port || (target.protocol === "https:" ? 443 : 80),
          path: target.pathname + target.search,
          method: req.method,
          headers,
          agent,
        },
        (response) => {
          res.writeHead(response.statusCode ?? 502, response.headers);
          // Unlike pipe(), breaks off the renderer's response when the server's
          // is cut short. The renderer then sees a failed download, which its
          // media stack resumes, instead of waiting for the rest forever.
          pipeline(response, res, () => {});
        },
      );
      // The renderer gave up (a skipped song, a cancelled upload), or the server
      // answered without waiting for the rest of an upload: stop there too.
      res.on("close", () => {
        if (!res.writableFinished || !req.complete) upstream.destroy();
      });
      upstream.on("error", (error) => {
        // A response under way is settled by the pipeline above.
        if (res.headersSent || res.destroyed) return;
        // The server may close a kept connection just as it is used again. The
        // second and last try gets a new one: the others may be closed as well.
        if (upstream.reusedSocket && canRepeat) {
          send(createAgent(transport, { keepAlive: false }));
          return;
        }
        // In mid-song an <audio> element retries a broken connection for half a
        // minute, but gives up at the first error status.
        if (req.headers["sec-fetch-dest"] === "audio") {
          res.destroy();
          return;
        }
        res.writeHead(502, { "Content-Type": "text/plain; charset=utf-8" });
        res.end(`Bad gateway: ${error.message}`);
      });
      req.pipe(upstream);
    };
    send(target.protocol === "https:" ? httpsAgent : httpAgent);
  }

  function writeRawResponseHead(socket: Duplex, response: IncomingMessage): void {
    const statusLine = `HTTP/${response.httpVersion} ${response.statusCode ?? 502} ${response.statusMessage ?? "Bad Gateway"}`;
    const headers: string[] = [statusLine];
    for (let index = 0; index < response.rawHeaders.length; index += 2) {
      headers.push(`${response.rawHeaders[index]}: ${response.rawHeaders[index + 1]}`);
    }
    socket.write(`${headers.join("\r\n")}\r\n\r\n`);
  }

  function proxyWebSocket(req: IncomingMessage, socket: Duplex, head: Buffer): void {
    const backendUrl = options.getBackendUrl();
    if (!backendUrl) {
      socket.destroy();
      return;
    }
    let target: URL;
    try {
      target = new URL(req.url ?? "/", backendUrl);
    } catch {
      socket.destroy();
      return;
    }
    const transport = target.protocol === "https:" ? https : http;
    const upstream = transport.request({
      protocol: target.protocol,
      hostname: target.hostname,
      port: target.port || (target.protocol === "https:" ? 443 : 80),
      path: target.pathname + target.search,
      method: req.method,
      headers: { ...req.headers, host: target.host, origin: target.origin },
    });
    upstream.on("upgrade", (response, upstreamSocket, upstreamHead) => {
      writeRawResponseHead(socket, response);
      upstreamSocket.on("error", () => socket.destroy());
      if (upstreamHead.length > 0) socket.write(upstreamHead);
      if (head.length > 0) upstreamSocket.write(head);
      upstreamSocket.pipe(socket);
      socket.pipe(upstreamSocket);
    });
    upstream.on("response", (response) => {
      writeRawResponseHead(socket, response);
      response.pipe(socket);
    });
    upstream.on("error", () => socket.destroy());
    socket.on("error", () => upstream.destroy());
    upstream.end();
  }

  async function cspHashes(): Promise<string[]> {
    if (inlineScriptHashes) return inlineScriptHashes;
    const hashes: string[] = [];
    try {
      const html = await fsp.readFile(path.join(options.distDir, "index.html"), "utf8");
      const inlineScript = /<script(?![^>]*\bsrc=)[^>]*>([\s\S]*?)<\/script>/gi;
      for (const match of html.matchAll(inlineScript)) {
        const body = match[1];
        if (!body.trim()) continue;
        const digest = createHash("sha256").update(body, "utf8").digest("base64");
        hashes.push(`'sha256-${digest}'`);
      }
    } catch {
      // A missing dev build safely produces no inline-script allowances.
    }
    inlineScriptHashes = hashes;
    return hashes;
  }

  function securityHeaders(scriptHashes: string[]): Record<string, string> {
    const self = `http://127.0.0.1:${port}`;
    return {
      "Content-Security-Policy": [
        "default-src 'self'",
        ["script-src 'self'", ...scriptHashes].join(" "),
        `style-src 'self' 'unsafe-inline' ${FONT_CSS_ORIGIN}`,
        "img-src 'self' https: data: blob:",
        "media-src 'self' data: blob:",
        `connect-src 'self' ${self} ws://127.0.0.1:${port} ${FONT_CSS_ORIGIN} ${FONT_FILE_ORIGIN}`,
        `font-src 'self' data: ${FONT_FILE_ORIGIN}`,
        "object-src 'none'",
        "frame-ancestors 'none'",
        "base-uri 'none'",
        "form-action 'none'",
      ].join("; "),
      "X-Content-Type-Options": "nosniff",
      "Referrer-Policy": "no-referrer",
    };
  }

  async function serveStatic(req: IncomingMessage, res: ServerResponse): Promise<void> {
    const headers = securityHeaders(await cspHashes());
    try {
      const url = new URL(req.url ?? "/", "http://x");
      const relative = decodeURIComponent(url.pathname).replace(/^\/+/, "");
      const normalized = path.posix.normalize("/" + relative).replace(/^\/+/, "");
      let filePath = path.join(options.distDir, normalized);
      if (!filePath.startsWith(options.distDir)) throw new Error("path escape");
      const stat = await fsp.stat(filePath);
      if (stat.isDirectory()) filePath = path.join(filePath, "index.html");
      const data = await fsp.readFile(filePath);
      res.writeHead(200, {
        "Content-Type": mimeFor(filePath),
        "Cache-Control": normalized.startsWith("assets/") ? "public, max-age=31536000, immutable" : "no-cache",
        ...headers,
      });
      res.end(data);
    } catch {
      try {
        const data = await fsp.readFile(path.join(options.distDir, "index.html"));
        res.writeHead(200, {
          "Content-Type": "text/html; charset=utf-8",
          "Cache-Control": "no-cache",
          ...headers,
        });
        res.end(data);
      } catch (error) {
        res.writeHead(500, { "Content-Type": "text/plain; charset=utf-8" });
        res.end(`Error: ${(error as Error).message}`);
      }
    }
  }

  return {
    get port() {
      return port;
    },
    start(preferredPort = 48637) {
      return new Promise<number>((resolve, reject) => {
        const nextServer = http.createServer((req, res) => {
          if (!isAllowedHost(req)) {
            res.writeHead(403, { "Content-Type": "text/plain; charset=utf-8" });
            res.end("Forbidden");
          } else if (req.url?.startsWith("/api/")) proxyApi(req, res);
          else void serveStatic(req, res);
        });
        // Node answers 408 to a request that takes longer than 5 minutes to
        // arrive, which a big upload on a slow line does: it is only read as
        // fast as the server takes it. Headers still have their own limit.
        nextServer.requestTimeout = 0;
        nextServer.on("upgrade", (req, socket, head) => {
          if (isAllowedHost(req) && req.url?.startsWith("/api/")) proxyWebSocket(req, socket, head);
          else socket.destroy();
        });
        const validPort = Number.isInteger(preferredPort) && preferredPort >= 0 && preferredPort <= 65535 ? preferredPort : 48637;
        let listenPort = validPort;
        let listening = false;
        // Any failure on the preferred port falls back to an OS-chosen one:
        // besides EADDRINUSE, Windows answers EACCES for ports inside the
        // Hyper-V/WSL/Docker excluded ranges (EADDRNOTAVAIL is possible too).
        // Only a failure on port 0 is fatal.
        const onError = (error: NodeJS.ErrnoException) => {
          // Later server errors (e.g. accept failures) are not listen failures.
          if (listening) return;
          if (listenPort !== 0) {
            listenPort = 0;
            nextServer.listen(0, "127.0.0.1");
          } else reject(error);
        };
        nextServer.on("error", onError);
        nextServer.once("listening", () => {
          listening = true;
          const address = nextServer.address();
          port = address && typeof address === "object" ? address.port : 0;
          server = nextServer;
          resolve(port);
        });
        nextServer.listen(validPort, "127.0.0.1");
      });
    },
    close() {
      server?.close();
      server = null;
      port = 0;
    },
  };
}
