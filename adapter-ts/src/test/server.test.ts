import test from "node:test";
import assert from "node:assert/strict";
import type { AddressInfo } from "node:net";
import { createAdapterServer } from "../server.js";
import type { CoreRuntime } from "../runtime.js";

function mockCore(): CoreRuntime {
  return {
    config: { stateDir: "/tmp", downloadRoot: "/library", language: "ja", segmentConcurrency: 4 },
  } as CoreRuntime;
}

async function listen() {
  const server = createAdapterServer(mockCore(), "secret");
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const port = (server.address() as AddressInfo).port;
  return { server, base: `http://127.0.0.1:${port}` };
}

test("adapter health requires the bearer token and reports language", async () => {
  const { server, base } = await listen();
  try {
    const denied = await fetch(`${base}/health`);
    assert.equal(denied.status, 401);
    const response = await fetch(`${base}/health`, { headers: { authorization: "Bearer secret" } });
    assert.equal(response.status, 200);
    assert.deepEqual(await response.json(), { ok: true, active_rips: 0, region_language: "ja" });
  } finally {
    server.close();
  }
});

test("render-song-filename keeps the vendor adapter contract", async () => {
  const { server, base } = await listen();
  try {
    const response = await fetch(`${base}/v1/render-song-filename`, {
      method: "POST",
      headers: { authorization: "Bearer secret", "content-type": "application/json" },
      body: JSON.stringify({
        adam_id: "1", title: "A/B", album_name: "album", artist_name: "artist", codec: "alac",
        language: "ja", url: "https://music.apple.com/jp/song/x/1", storefront: "jp", is_music_video: false,
        force: false, track_number: 4,
      }),
    });
    assert.equal(response.status, 200);
    assert.deepEqual(await response.json(), { filename: "1-04 AB.m4a" });
  } finally {
    server.close();
  }
});
