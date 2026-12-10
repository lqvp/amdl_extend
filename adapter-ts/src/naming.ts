import path from "node:path";
import type { CatalogSong } from "../vendor/amcore-hiro-ts/dist/ampapi/client.js";

export interface RipRequestShape {
  adam_id: string;
  title: string;
  album_name: string;
  artist_name: string;
  codec: string;
  language: string;
  url: string;
  storefront: string;
  duration_ms?: number | null;
  force: boolean;
}

const INVALID_FILENAME_CHARS = new Set(["<", ">", ":", "\"", "/", "\\", "|", "?", "*"]);

export function validFilename(value: string): string {
  return [...value].filter((char) => !INVALID_FILENAME_CHARS.has(char)).join("");
}

export function validDirName(value: string): string {
  return validFilename(value).replace(/\.+$/u, "");
}

function pad2(value: number): string {
  return String(Math.max(0, Math.trunc(value))).padStart(2, "0");
}

function clean(value: string | undefined, fallback: string): string {
  const trimmed = (value ?? "").trim();
  return trimmed || fallback;
}

export function renderSongFilename(rip: RipRequestShape, trackNumber = 1): string {
  const disc = 1;
  const track = trackNumber > 0 ? trackNumber : 1;
  return `${disc}-${pad2(track)} ${validFilename(clean(rip.title, rip.adam_id))}.m4a`;
}

export interface OutputTarget {
  directory: string;
  fileName: string;
  filePath: string;
}

export function outputTarget(root: string, rip: RipRequestShape, meta?: CatalogSong): OutputTarget {
  const title = clean(meta?.name, clean(rip.title, rip.adam_id));
  const albumArtist = clean(meta?.albumArtist, clean(rip.artist_name, "Unknown Artist"));
  const album = clean(meta?.albumName, clean(rip.album_name, "Unknown Album"));
  const disc = meta?.discNumber && meta.discNumber > 0 ? meta.discNumber : 1;
  const track = meta?.trackNumber && meta.trackNumber > 0 ? meta.trackNumber : 1;
  const fileName = `${disc}-${pad2(track)} ${validFilename(title)}.m4a`;
  const directory = path.join(root, validDirName(albumArtist), validDirName(album));
  return { directory, fileName, filePath: path.join(directory, fileName) };
}
