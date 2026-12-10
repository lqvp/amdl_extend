import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { accountRegions } from "./accounts.js";
import { catalogCall, resolveRealUrl } from "./catalog.js";
import { renderSongFilename, type RipRequestShape } from "./naming.js";
import { RipManager, type RipEvent } from "./rips.js";
import { loadConfig, openCore, type CoreRuntime } from "./runtime.js";

interface ErrorWithStatus extends Error {
  statusCode?: number;
}

function sendJson(response: http.ServerResponse, status: number, payload: unknown): void {
  const body = JSON.stringify(payload);
  response.writeHead(status, { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(body) });
  response.end(body);
}

function sendError(response: http.ServerResponse, error: unknown): void {
  const err = error as ErrorWithStatus;
  const status = err.statusCode && err.statusCode >= 400 && err.statusCode < 600 ? err.statusCode : 502;
  sendJson(response, status, { detail: err.message || String(error) });
}

async function readBody(request: http.IncomingMessage): Promise<any> {
  const chunks: Buffer[] = [];
  let size = 0;
  for await (const chunk of request) {
    const part = chunk as Buffer;
    size += part.length;
    if (size > 1024 * 1024) throw Object.assign(new Error("request body is too large"), { statusCode: 413 });
    chunks.push(part);
  }
  if (chunks.length === 0) return {};
  try {
    return JSON.parse(Buffer.concat(chunks).toString("utf8"));
  } catch {
    throw Object.assign(new Error("request body must be JSON"), { statusCode: 422 });
  }
}

function encodeEvent(event: RipEvent): string {
  return `${JSON.stringify(event)}\n`;
}

function streamEvents(record: NonNullable<ReturnType<RipManager["get"]>>, response: http.ServerResponse): void {
  response.writeHead(200, { "Content-Type": "application/x-ndjson", "Cache-Control": "no-cache" });
  let terminalSeen = false;
  for (const event of record.history) {
    response.write(encodeEvent(event));
    if (event.type === "terminal") terminalSeen = true;
  }
  if (terminalSeen) {
    response.end();
    return;
  }
  const subscriber = (event: RipEvent) => {
    response.write(encodeEvent(event));
    if (event.type === "terminal") response.end();
  };
  record.subscribers.add(subscriber);
  response.on("close", () => record.subscribers.delete(subscriber));
}

async function streamKind(core: CoreRuntime, adamID: string): Promise<string> {
  try {
    await core.manager.reload();
    const dispatch = await core.manager.client().dispatch(adamID);
    const pathname = new URL(dispatch.masterUrl).pathname.toLowerCase();
    if (pathname.endsWith(".m3u8")) return "hls";
    if (pathname.endsWith(".m4p")) return "legacy";
    return "unknown";
  } catch {
    return "none";
  }
}

export function createAdapterServer(core: CoreRuntime, authToken: string): http.Server {
  const rips = new RipManager(core);
  return http.createServer((request, response) => {
    void (async () => {
      try {
        if (authToken && request.headers.authorization !== `Bearer ${authToken}`) {
          sendJson(response, 401, { detail: "missing or invalid adapter token" });
          return;
        }
        const url = new URL(request.url ?? "/", "http://adapter");
        const method = request.method ?? "GET";

        if (method === "GET" && url.pathname === "/health") {
          sendJson(response, 200, { ok: true, active_rips: rips.activeCount(), region_language: core.config.language });
          return;
        }
        if (method === "GET" && url.pathname === "/v1/region-language") {
          sendJson(response, 200, { language: core.config.language });
          return;
        }
        if (method === "GET" && url.pathname === "/v1/wrapper-status") {
          sendJson(response, 200, { regions: await accountRegions(core.manager) });
          return;
        }
        const streamMatch = url.pathname.match(/^\/v1\/stream-kind\/([^/]+)$/u);
        if (method === "GET" && streamMatch) {
          sendJson(response, 200, { kind: await streamKind(core, decodeURIComponent(streamMatch[1]!)) });
          return;
        }
        if (method === "POST" && url.pathname === "/v1/catalog/real-url") {
          const payload = await readBody(request);
          if (typeof payload.url !== "string" || !payload.url) throw Object.assign(new Error("url is required"), { statusCode: 422 });
          sendJson(response, 200, { url: await resolveRealUrl(core.http, payload.url) });
          return;
        }
        const catalogMatch = url.pathname.match(/^\/v1\/catalog\/([a-z-]+)$/u);
        if (method === "POST" && catalogMatch && catalogMatch[1] !== "real-url") {
          sendJson(response, 200, await catalogCall(core.ampApi, catalogMatch[1]!, await readBody(request)));
          return;
        }
        if (method === "POST" && url.pathname === "/v1/render-song-filename") {
          const payload = await readBody(request);
          const rip = payload as RipRequestShape;
          sendJson(response, 200, { filename: renderSongFilename(rip, Number(payload.track_number ?? 1)) });
          return;
        }
        if (method === "POST" && url.pathname === "/v1/rips") {
          const id = rips.start(await readBody(request) as RipRequestShape);
          sendJson(response, 202, { rip_id: id });
          return;
        }
        const ripMatch = url.pathname.match(/^\/v1\/rips\/([0-9a-f-]+)(\/events|\/cancel)?$/u);
        if (ripMatch) {
          const record = rips.get(ripMatch[1]!);
          if (!record) throw Object.assign(new Error("rip not found"), { statusCode: 404 });
          const suffix = ripMatch[2] ?? "";
          if (method === "GET" && suffix === "") {
            sendJson(response, 200, {
              rip_id: record.id,
              adam_id: record.request.adam_id,
              finished: record.finished,
              last_event: record.history.at(-1) ?? null,
            });
            return;
          }
          if (method === "GET" && suffix === "/events") {
            streamEvents(record, response);
            return;
          }
          if (method === "POST" && suffix === "/cancel") {
            sendJson(response, 200, rips.cancel(record.id));
            return;
          }
        }
        sendJson(response, 404, { detail: "not found" });
      } catch (error) {
        if (!response.headersSent) sendError(response, error);
        else response.end();
      }
    })();
  });
}

export async function startFromEnvironment(): Promise<http.Server> {
  const core = await openCore(loadConfig());
  const socketPath = process.env.AMD_ADAPTER_SOCKET || "/data/adapter.sock";
  const authToken = process.env.AMD_ADAPTER_TOKEN || "";
  const server = createAdapterServer(core, authToken);
  if (fs.existsSync(socketPath)) {
    const stat = fs.lstatSync(socketPath);
    if (!stat.isSocket()) throw new Error(`AMD_ADAPTER_SOCKET=${socketPath} exists and is not a socket; refusing to delete it`);
    fs.unlinkSync(socketPath);
  }
  fs.mkdirSync(path.dirname(socketPath), { recursive: true });
  const previousUmask = process.umask(0o077);
  try {
    await new Promise<void>((resolve, reject) => {
      server.once("error", reject);
      server.listen(socketPath, () => resolve());
    });
  } finally {
    process.umask(previousUmask);
  }
  console.log(`amd amcore-ts adapter listening on ${socketPath}`);
  return server;
}

const invokedAsEntry = process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href;
if (invokedAsEntry) {
  startFromEnvironment().catch((error) => {
    console.error(error instanceof Error ? error.message : error);
    process.exitCode = 1;
  });
}
