import type { AmpApiClient } from "../vendor/amcore-hiro-ts/dist/ampapi/client.js";
import { storefrontCountryCode } from "../vendor/amcore-hiro-ts/dist/ampapi/url.js";
import type { NodeHttpClient } from "../vendor/amcore-hiro-ts/dist/net/node-http.js";

const REDIRECT_STATUSES = new Set([301, 302, 303, 307, 308]);
const MAX_REDIRECTS = 6;
const MAX_PAGES = 1000;

type Json = Record<string, any>;

function required(payload: Json, name: string): string {
  const value = payload[name];
  if (typeof value !== "string" || value.trim() === "") {
    throw Object.assign(new Error(`${name} is required`), { statusCode: 422 });
  }
  return value.trim();
}

function asList(value: unknown): any[] {
  return Array.isArray(value) ? value : [];
}

function asObject(value: unknown): Json | undefined {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Json : undefined;
}

function header(resp: { headers: Map<string, string[]> }, name: string): string {
  return resp.headers.get(name.toLowerCase())?.[0] ?? "";
}

function appleHttpsUrl(raw: string): boolean {
  try {
    const url = new URL(raw);
    const host = url.hostname.toLowerCase();
    return url.protocol === "https:" && (
      host === "music.apple.com" || host.endsWith(".music.apple.com") ||
      host === "itunes.apple.com" || host.endsWith(".itunes.apple.com")
    );
  } catch {
    return false;
  }
}

export async function resolveRealUrl(http: NodeHttpClient, raw: string): Promise<string> {
  if (!appleHttpsUrl(raw)) {
    throw Object.assign(new Error("url must be an https://music.apple.com or https://itunes.apple.com URL"), { statusCode: 422 });
  }
  let current = raw;
  for (let hop = 0; hop <= MAX_REDIRECTS; hop++) {
    const response = await http.do({ method: "GET", url: current, redirect: "manual", headers: { Accept: "text/html" } });
    if (!REDIRECT_STATUSES.has(response.status)) {
      if (!appleHttpsUrl(response.url)) {
        throw Object.assign(new Error("vendor URL resolution left Apple hosts"), { statusCode: 502 });
      }
      return response.url;
    }
    const location = header(response, "location");
    if (!location) {
      throw Object.assign(new Error("vendor URL resolution returned a redirect without Location"), { statusCode: 502 });
    }
    current = new URL(location, current).toString();
    if (!appleHttpsUrl(current)) {
      throw Object.assign(new Error("vendor URL resolution redirected off Apple hosts"), { statusCode: 502 });
    }
  }
  throw Object.assign(new Error("vendor URL resolution exceeded the redirect limit"), { statusCode: 502 });
}

async function catalogGet(ampApi: AmpApiClient, pathOrUrl: string, query?: Record<string, string | undefined>): Promise<Json> {
  return ampApi.requestJson<Json>({ pathOrUrl, query });
}

async function oneTrackPage(
  ampApi: AmpApiClient,
  kind: "albums" | "playlists",
  id: string,
  storefront: string,
  lang: string,
  offset: number,
): Promise<any[]> {
  const sf = storefrontCountryCode(storefront);
  const doc = await catalogGet(ampApi, `/v1/catalog/${encodeURIComponent(sf)}/${kind}/${encodeURIComponent(id)}/tracks`, {
    l: lang,
    offset: String(Math.max(0, offset)),
  });
  return asList(doc.data);
}

async function allPagedUrls(ampApi: AmpApiClient, firstPath: string, lang: string): Promise<string[]> {
  const urls: string[] = [];
  const seen = new Set<string>();
  let next: string | undefined = firstPath;
  let query: Record<string, string | undefined> | undefined = { l: lang };
  for (let page = 0; page < MAX_PAGES && next; page++) {
    const doc = await catalogGet(ampApi, next, query);
    for (const item of asList(doc.data)) {
      const url = asObject(asObject(item)?.attributes)?.url;
      if (typeof url === "string" && url && !seen.has(url)) {
        seen.add(url);
        urls.push(url);
      }
    }
    next = typeof doc.next === "string" && doc.next.trim() ? doc.next : undefined;
    query = undefined;
  }
  return urls;
}

export async function catalogCall(ampApi: AmpApiClient, method: string, payload: Json): Promise<unknown> {
  const lang = required(payload, "lang");
  const storefront = storefrontCountryCode(required(payload, "storefront"));
  switch (method) {
    case "song-info": {
      const id = required(payload, "song_id");
      return catalogGet(ampApi, `/v1/catalog/${encodeURIComponent(storefront)}/songs/${encodeURIComponent(id)}`, {
        extend: "extendedAssetUrls",
        include: "albums,explicit,artists",
        l: lang,
      });
    }
    case "album-info": {
      const id = required(payload, "album_id");
      return catalogGet(ampApi, `/v1/catalog/${encodeURIComponent(storefront)}/albums/${encodeURIComponent(id)}`, {
        "omit[resource]": "autos",
        include: "tracks,artists,record-labels",
        "include[songs]": "artists",
        "fields[artists]": "name",
        "fields[albums:albums]": "artistName,artwork,name,releaseDate,url",
        "fields[record-labels]": "name",
        l: lang,
      });
    }
    case "album-tracks":
      return oneTrackPage(ampApi, "albums", required(payload, "album_id"), storefront, lang, Number(payload.offset ?? 0));
    case "playlist-info-tracks": {
      const id = required(payload, "playlist_id");
      return catalogGet(ampApi, `/v1/catalog/${encodeURIComponent(storefront)}/playlists/${encodeURIComponent(id)}`, { l: lang });
    }
    case "playlist-tracks":
      return oneTrackPage(ampApi, "playlists", required(payload, "playlist_id"), storefront, lang, Number(payload.offset ?? 0));
    case "artist-albums": {
      const id = required(payload, "artist_id");
      return allPagedUrls(ampApi, `/v1/catalog/${encodeURIComponent(storefront)}/artists/${encodeURIComponent(id)}/albums`, lang);
    }
    default:
      throw Object.assign(new Error(`unknown catalogue method ${method}`), { statusCode: 404 });
  }
}
