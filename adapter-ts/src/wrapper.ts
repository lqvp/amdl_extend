#!/usr/bin/env node
// wrapper-lite-rootless-compatible shim used by the amcore-ts spike. It keeps
// the hub's existing process supervision contract while moving login and
// serving into amcore-hiro-ts account state.

import fs from "node:fs";
import fsp from "node:fs/promises";
import http from "node:http";
import path from "node:path";
import { Manager } from "../vendor/amcore-hiro-ts/dist/index.js";
import { NodeHttpClient } from "../vendor/amcore-hiro-ts/dist/net/node-http.js";
import { NodeFsStateStore } from "../vendor/amcore-hiro-ts/dist/store/node-fs.js";
import { accountRegions } from "./accounts.js";

function option(args: string[], name: string, fallback = ""): string {
  const index = args.indexOf(name);
  return index >= 0 && index + 1 < args.length ? args[index + 1]! : fallback;
}

function envelope(response: http.ServerResponse, data: unknown, msg = "SUCCESS", code = 0): void {
  const body = JSON.stringify({ code, msg, data });
  response.writeHead(200, { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(body) });
  response.end(body);
}

async function openManager(baseDir: string): Promise<Manager> {
  const httpClient = new NodeHttpClient();
  return Manager.open({
    http: httpClient,
    directHttp: httpClient,
    stateStore: new NodeFsStateStore(baseDir),
  });
}

async function serve(baseDir: string, host: string, port: number): Promise<void> {
  const manager = await openManager(baseDir);
  const server = http.createServer((request, response) => {
    void (async () => {
      try {
        const url = new URL(request.url ?? "/", "http://wrapper");
        if (request.method === "GET" && url.pathname === "/status") {
          envelope(response, { regions: await accountRegions(manager) });
          return;
        }
        envelope(response, {}, `${url.pathname} is not implemented by the amcore-ts spike`, 1);
      } catch (error) {
        envelope(response, {}, error instanceof Error ? error.message : String(error), 1);
      }
    })();
  });
  await new Promise<void>((resolve, reject) => {
    server.once("error", reject);
    server.listen(port, host, () => resolve());
  });
  console.log(`amcore-ts wrapper shim serving on ${host}:${port}`);
}

function twoFAPath(binaryPath: string, baseDir: string): string {
  const binaryDir = path.dirname(fs.realpathSync(binaryPath));
  const relative = path.resolve(baseDir).replace(/^\/+/, "");
  return path.join(binaryDir, "rootfs", relative, "2fa.txt");
}

async function waitFor2FACode(filePath: string, timeoutMs = 58_000): Promise<string> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const code = (await fsp.readFile(filePath, "utf8")).replace(/\s+/gu, "");
      if (/^\d{6}$/u.test(code)) {
        await fsp.unlink(filePath).catch(() => undefined);
        return code;
      }
    } catch {
      // not written yet
    }
    await new Promise((resolve) => setTimeout(resolve, 120));
  }
  throw new Error("timed out waiting for the 2FA code file");
}

async function discardLegacyPlaybackAccount(manager: Manager, username: string): Promise<void> {
  const wanted = username.trim().toLowerCase();
  for (const summary of manager.listAccounts()) {
    if (summary.username?.trim().toLowerCase() !== wanted) continue;
    const exported = manager.exportAccount(summary.id);
    const userAgents = [exported.device.user_agent, exported.session.userAgent].filter((value): value is string => Boolean(value?.trim()));
    if (userAgents.some((value) => !value.includes("(dt:66)"))) {
      await manager.removeAccount(summary.id);
      console.log("removed incompatible pre-dt66 amcore account state; provisioning a fresh device identity");
    }
  }
}

async function login(args: string[], baseDir: string): Promise<void> {
  const credentials = option(args, "--login");
  const separator = credentials.indexOf(":");
  if (separator <= 0) throw new Error("--login must be username:password");
  const username = credentials.slice(0, separator);
  const password = credentials.slice(separator + 1);
  const manager = await openManager(baseDir);
  await discardLegacyPlaybackAccount(manager, username);
  const codePath = twoFAPath(process.argv[1] ?? "", baseDir);
  await fsp.mkdir(path.dirname(codePath), { recursive: true });
  let prompted = false;
  await manager.login(username, password, {
    setDefault: true,
    onTwoFactorRequired: async () => {
      if (!prompted) {
        console.log("2FA code required");
        prompted = true;
      }
      return waitFor2FACode(codePath);
    },
  });
  console.log("login successful");
}

async function main(): Promise<void> {
  const args = process.argv.slice(2);
  const baseDir = option(args, "--base-dir", "/data/wrapper");
  if (args.includes("--login")) {
    await login(args, baseDir);
    return;
  }
  const host = option(args, "--host", "127.0.0.1");
  const port = Number(option(args, "--port", "12340"));
  if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error(`invalid --port ${port}`);
  await serve(baseDir, host, port);
}

main().catch((error) => {
  console.error(error instanceof Error ? error.message : error);
  process.exitCode = 1;
});
