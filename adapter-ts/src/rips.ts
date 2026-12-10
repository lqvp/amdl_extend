import crypto from "node:crypto";
import fs from "node:fs/promises";
import path from "node:path";
import type { CatalogSong } from "../vendor/amcore-hiro-ts/dist/ampapi/client.js";
import { outputTarget, renderSongFilename, type OutputTarget, type RipRequestShape } from "./naming.js";
import type { CoreRuntime } from "./runtime.js";

export interface RipEvent {
  type: "progress" | "terminal";
  rip_id: string;
  adam_id: string;
  bytes_done: number;
  bytes_total?: number;
  fraction?: number;
  status?: string;
  error?: string;
}

export interface RipRecord {
  id: string;
  request: RipRequestShape;
  history: RipEvent[];
  subscribers: Set<(event: RipEvent) => void>;
  finished: boolean;
  abort: AbortController;
  task?: Promise<void>;
}

function qualityFor(codec: string): string {
  const normalized = codec.trim().toLowerCase();
  if (normalized === "alac") return "hires";
  if (normalized === "aac-binaural") return "atmos-headphones";
  if (normalized === "aac-downmix") return "atmos-speakers";
  return normalized;
}

function errorText(error: unknown): string {
  if (error instanceof Error) return error.message;
  return String(error);
}

function codecFailureText(codec: string, error: unknown): string {
  const text = errorText(error);
  if (/codec|variant|quality|playable|lossless/i.test(text)) {
    return `Audio codec '${codec}' not found: ${text}`;
  }
  return text;
}

async function writeAtomic(filePath: string, data: Uint8Array, ripID: string): Promise<void> {
  await fs.mkdir(path.dirname(filePath), { recursive: true });
  const temporary = `${filePath}.part-${ripID}`;
  try {
    await fs.writeFile(temporary, Buffer.from(data.buffer, data.byteOffset, data.byteLength), { mode: 0o644 });
    await fs.rename(temporary, filePath);
  } catch (error) {
    await fs.unlink(temporary).catch(() => undefined);
    throw error;
  }
}

const FINISHED_RIP_RETENTION = 100;

export class RipManager {
  readonly records = new Map<string, RipRecord>();
  private readonly byAdamID = new Map<string, RipRecord>();

  constructor(private readonly core: CoreRuntime) {}

  activeCount(): number {
    return this.byAdamID.size;
  }

  renderFilename(rip: RipRequestShape, trackNumber: number): string {
    return renderSongFilename(rip, trackNumber);
  }

  start(request: RipRequestShape): string {
    if (!request.adam_id) {
      throw Object.assign(new Error("adam_id is required"), { statusCode: 422 });
    }
    if (this.byAdamID.has(request.adam_id)) {
      throw Object.assign(new Error(`rip already active for adam_id=${request.adam_id}`), { statusCode: 409 });
    }
    const id = crypto.randomUUID().replaceAll("-", "");
    const record: RipRecord = {
      id,
      request,
      history: [],
      subscribers: new Set(),
      finished: false,
      abort: new AbortController(),
    };
    this.records.set(id, record);
    this.byAdamID.set(request.adam_id, record);
    record.task = this.run(record).finally(() => {
      record.finished = true;
      this.byAdamID.delete(request.adam_id);
      const finished = [...this.records.values()].filter((rip) => rip.finished);
      for (const rip of finished.slice(0, Math.max(0, finished.length - FINISHED_RIP_RETENTION))) {
        this.records.delete(rip.id);
      }
    });
    return id;
  }

  get(id: string): RipRecord | undefined {
    return this.records.get(id);
  }

  cancel(id: string): { cancelled: boolean; finished: boolean } {
    const record = this.records.get(id);
    if (!record) throw Object.assign(new Error("rip not found"), { statusCode: 404 });
    if (record.finished) return { cancelled: false, finished: true };
    record.abort.abort();
    return { cancelled: true, finished: false };
  }

  publish(record: RipRecord, event: RipEvent): void {
    record.history.push(event);
    if (record.history.length > 1000) record.history.splice(0, record.history.length - 1000);
    for (const subscriber of [...record.subscribers]) subscriber(event);
  }

  private terminal(record: RipRecord, status: string, error = "", bytesTotal?: number): void {
    const event: RipEvent = {
      type: "terminal",
      rip_id: record.id,
      adam_id: record.request.adam_id,
      bytes_done: bytesTotal ?? 0,
      status,
    };
    if (bytesTotal !== undefined) event.bytes_total = bytesTotal;
    if (error) event.error = error;
    this.publish(record, event);
  }

  private async metadataFor(request: RipRequestShape): Promise<CatalogSong | undefined> {
    const storefront = request.storefront || "us";
    try {
      if (request.is_music_video) {
        return await this.core.ampApi.getMusicVideo(storefront, request.adam_id);
      }
      return await this.core.ampApi.getSong(storefront, request.adam_id);
    } catch {
      return undefined;
    }
  }

  private async run(record: RipRecord): Promise<void> {
    const request = record.request;
    try {
      if (request.codec === "aac-legacy") {
        throw new Error("Audio codec 'aac-legacy' not found: the amcore-hiro-ts spike supports only HLS/FairPlay renditions, not Widevine .m4p");
      }
      await this.core.manager.reload();
      const metadata = await this.metadataFor(request);
      const target = outputTarget(this.core.config.downloadRoot, request, metadata);
      if (!request.force) {
        try {
          await fs.access(target.filePath);
          this.terminal(record, "already_exists");
          return;
        } catch {
          // absent is the normal case
        }
      }

      const onProgress = (progress: {
        trackId: string;
        segmentsDone: number;
        segmentsTotal: number;
        bytesDownloaded: number;
        totalBytes?: number;
      }) => {
        const event: RipEvent = {
          type: "progress",
          rip_id: record.id,
          adam_id: request.adam_id,
          bytes_done: progress.bytesDownloaded,
        };
        if (progress.totalBytes !== undefined) event.bytes_total = progress.totalBytes;
        if (progress.segmentsTotal > 0) event.fraction = progress.segmentsDone / progress.segmentsTotal;
        this.publish(record, event);
      };

      const requestedCodec = request.codec.trim().toLowerCase();
      if (!request.is_music_video) {
        const resolved = await this.core.resolver.resolve({
          id: request.adam_id,
          kind: "catalog",
          quality: qualityFor(request.codec),
          storefront: request.storefront || undefined,
          signal: record.abort.signal,
        });
        // amcore's quality tiers deliberately fall back (ALAC -> AAC -> HE). The
        // hub's codec selector is exact: a miss must surface as the existing
        // "codec not found" failure so the scheduler can apply aac-legacy policy.
        if (resolved.codec !== requestedCodec) {
          throw new Error(`Audio codec '${requestedCodec}' not found`);
        }
      }

      const common = {
        storefront: request.storefront || undefined,
        songMeta: metadata,
        embedCover: true,
        embedLyrics: !request.is_music_video,
        sidecarLyrics: request.is_music_video ? [] : ["lrc" as const],
        lyricsOptions: { language: request.language || this.core.config.language },
        segmentConcurrency: this.core.config.segmentConcurrency,
        signal: record.abort.signal,
        onProgress,
      };
      const downloaded = request.is_music_video
        ? await this.core.downloader.downloadMusicVideo(request.adam_id, common)
        : await this.core.downloader.downloadTrack(request.adam_id, {
            ...common,
            quality: qualityFor(request.codec),
          });

      if (!request.is_music_video && downloaded.codec !== requestedCodec) {
        throw new Error(`Audio codec '${requestedCodec}' not found`);
      }
      await writeAtomic(target.filePath, downloaded.data, record.id);
      await writeSidecars(target, downloaded.sidecars);
      this.terminal(record, "done", "", downloaded.data.byteLength);
    } catch (error) {
      if (record.abort.signal.aborted) {
        this.terminal(record, "cancelled", "cancelled");
      } else {
        this.terminal(record, "failed", codecFailureText(request.codec, error));
      }
    }
  }
}

async function writeSidecars(target: OutputTarget, sidecars: { extension: string; content: string }[]): Promise<void> {
  for (const sidecar of sidecars) {
    const extension = sidecar.extension.replace(/^\./, "");
    if (!/^[a-z0-9]+$/i.test(extension)) continue;
    const filePath = target.filePath.replace(/\.[^.]+$/u, `.${extension}`);
    await fs.writeFile(filePath, sidecar.content, "utf8");
  }
}
