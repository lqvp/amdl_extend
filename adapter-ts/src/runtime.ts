import { Manager } from "../vendor/amcore-hiro-ts/dist/index.js";
import { AmpApiClient } from "../vendor/amcore-hiro-ts/dist/ampapi/client.js";
import { Downloader } from "../vendor/amcore-hiro-ts/dist/downloader/index.js";
import { NodeHttpClient } from "../vendor/amcore-hiro-ts/dist/net/node-http.js";
import { NodeFsStateStore } from "../vendor/amcore-hiro-ts/dist/store/node-fs.js";
import { PlaybackResolver } from "../vendor/amcore-hiro-ts/dist/playback/resolver.js";

export interface AdapterConfig {
  stateDir: string;
  downloadRoot: string;
  language: string;
  segmentConcurrency: number;
}

export function loadConfig(env: NodeJS.ProcessEnv = process.env): AdapterConfig {
  const roots = (env.AMD_LIBRARY_ROOTS ?? "").split(",").map((v) => v.trim()).filter(Boolean);
  return {
    stateDir: env.AMD_TS_STATE_DIR || env.AMD_WRAPPER_BASE_DIR || "/data/wrapper",
    downloadRoot: env.AMD_TS_DOWNLOAD_ROOT || roots[0] || "/library",
    language: env.AMD_TS_LANGUAGE || env.AMD_VENDOR_LANGUAGE || "ja",
    segmentConcurrency: Number(env.AMD_TS_SEGMENT_CONCURRENCY || 4),
  };
}

export interface CoreRuntime {
  http: NodeHttpClient;
  manager: Manager;
  ampApi: AmpApiClient;
  downloader: Downloader;
  resolver: PlaybackResolver;
  config: AdapterConfig;
}

export async function openCore(config: AdapterConfig): Promise<CoreRuntime> {
  const http = new NodeHttpClient();
  const manager = await Manager.open({
    http,
    directHttp: http,
    stateStore: new NodeFsStateStore(config.stateDir),
  });
  const ampApi = new AmpApiClient({ http, language: config.language });
  const resolver = new PlaybackResolver({ manager, ampApi, directHttp: http });
  const downloader = new Downloader({
    manager,
    ampApi,
    resolver,
    directHttp: http,
    segmentConcurrency: config.segmentConcurrency,
  });
  return { http, manager, ampApi, downloader, resolver, config };
}
