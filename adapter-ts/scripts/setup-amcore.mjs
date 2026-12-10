#!/usr/bin/env node
// Fetches and builds the pinned amcore-hiro-ts revision. The upstream npm package is
// marked private and does not commit dist/, so it cannot be consumed as a normal git
// dependency; this script is the single pinned acquisition point.

import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

export const AMCORE_TS_URL = process.env.AMCORE_TS_URL || "https://github.com/SyngUp/amcore-hiro-ts";
export const AMCORE_TS_COMMIT = process.env.AMCORE_TS_COMMIT || "01a3c51171287e4a0486f424f3712f202205bcc0";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const checkout = path.join(root, "vendor", "amcore-hiro-ts");

function run(command, args, cwd = root) {
  execFileSync(command, args, { cwd, stdio: "inherit" });
}

mkdirSync(path.join(root, "vendor"), { recursive: true });
if (!existsSync(path.join(checkout, ".git"))) {
  run("git", ["clone", "--quiet", AMCORE_TS_URL, checkout]);
}
run("git", ["fetch", "--quiet", "origin"], checkout);
run("git", ["checkout", "--quiet", AMCORE_TS_COMMIT], checkout);
const actual = execFileSync("git", ["rev-parse", "HEAD"], { cwd: checkout, encoding: "utf8" }).trim();
if (actual !== AMCORE_TS_COMMIT) {
  throw new Error(`amcore-hiro-ts checkout is ${actual}, expected ${AMCORE_TS_COMMIT}`);
}
function assertClean() {
  const dirty = execFileSync("git", ["status", "--porcelain"], { cwd: checkout, encoding: "utf8" }).trim();
  if (dirty) {
    throw new Error(`amcore-hiro-ts checkout has local modifications; remove adapter-ts/vendor and rebuild`);
  }
}

assertClean();
const patchDir = path.join(root, "patches");
const patches = readdirSync(patchDir).filter((name) => name.endsWith(".patch")).sort();
for (const name of patches) {
  run("git", ["apply", path.join(patchDir, name)], checkout);
}
try {
  // lockfileVersion 9 is read by pnpm 9; invoking it through corepack pins the
  // package-manager bootstrap instead of depending on whichever pnpm a host has.
  run("corepack", ["pnpm@9.15.9", "install", "--frozen-lockfile", "--ignore-scripts"], checkout);
  run("corepack", ["pnpm@9.15.9", "build"], checkout);
} finally {
  for (const name of [...patches].reverse()) {
    run("git", ["apply", "-R", path.join(patchDir, name)], checkout);
  }
}
assertClean();
const identityDist = readFileSync(path.join(checkout, "dist", "fairplay", "identity.js"), "utf8");
if (!identityDist.includes("(dt:66)")) {
  throw new Error("amcore-hiro-ts build did not include the dt:66 playback patch");
}
const ampApiDist = readFileSync(path.join(checkout, "dist", "ampapi", "client.js"), "utf8");
if (!ampApiDist.includes("resp.status >= 500")) {
  throw new Error("amcore-hiro-ts build did not include the transient GET retry patch");
}
console.log(`amcore-hiro-ts ${AMCORE_TS_COMMIT} built at ${checkout}`);
