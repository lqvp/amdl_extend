import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const adapterRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");

test("amcore runtime build includes the downstream dt:66 playback correction", () => {
  const identity = fs.readFileSync(
    path.join(adapterRoot, "vendor", "amcore-hiro-ts", "dist", "fairplay", "identity.js"),
    "utf8",
  );
  assert.match(identity, /\(dt:66\)/u);
});

test("amcore runtime build retries transient GET 5xx responses", () => {
  const client = fs.readFileSync(
    path.join(adapterRoot, "vendor", "amcore-hiro-ts", "dist", "ampapi", "client.js"),
    "utf8",
  );
  assert.match(client, /resp\.status >= 500/u);
});
