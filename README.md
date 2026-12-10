# amd-hub

A web UI and download queue for Apple Music, packaged as one container. The current
implementation uses [amcore-hiro-ts](https://github.com/SyngUp/amcore-hiro-ts) for catalog
access, login, FairPlay decryption, muxing, metadata, cover art and lyrics; the Go hub owns
the queue, deduplication, library scan, scheduler, browser UI and process supervision.

`AppleMusicDecrypt`, `wrapper-lite`, the Android NDK/rootfs and the Python vendor adapter are
no longer runtime dependencies.

## Run it

```bash
git clone <this repo> amdl_extend
cd amdl_extend
cp .env.example .env
$EDITOR .env
docker compose up -d --build
docker compose logs -f amd-hub
```

`.env` requires two values:

| Variable | What it is |
|---|---|
| `AMD_PASSWORD` | The web UI's single shared password. |
| `AMD_LIBRARY_HOST` | The host directory holding your music. It is mounted at `/library`. |

Open <http://localhost:8080/> after the container is healthy.

Existing queue history in `./data/hub-data/hub.db` is preserved, but the old wrapper account
database is not compatible with amcore-hiro-ts. Log in to Apple once after migrating.

## Apple login and 2FA

1. Open the UI and log in with `AMD_PASSWORD`.
2. Use the Account panel to submit the Apple ID and password.
3. If Apple asks for 2FA, submit the six-digit code in the same panel.
4. When the account reports a storefront region, downloads can start.

The TypeScript shim passes credentials directly to amcore-hiro-ts login. They are not written
to `.env`, the image, the queue database or logs. As with the old upstream wrapper, the shim's
login process receives them on its argv for the seconds that process exists; do not run this as
a multi-tenant service.

Account/device state lives under `./data/hub-data/wrapper` on the host. Deleting it makes the
hub ask for Apple login again. Deleting `hub.db` loses queue/history state instead.

## Output layout

Songs are written under the first library root as:

```text
<Album Artist>/<Album>/<disc>-<track:02> <title>.m4a
```


The adapter embeds metadata and cover art, writes synchronized `.lrc` sidecars when lyrics are
available, and writes `cover.jpg` (or `cover.png` for PNG artwork) beside each downloaded track.
Files are written through a per-job `.part-*` temporary name and renamed atomically.

## Supported codecs and hard limits

Supported song codecs: `alac`, `aac`, `ec3`, `ac3`, `aac-binaural`, `aac-downmix`.
Codec selection is exact: amcore quality tiers can fall back internally, so the adapter resolves
first and rejects a rendition whose final codec does not match the requested codec.

Not supported:

- `aac-legacy` / legacy Widevine `.m4p` tracks, because amcore-hiro-ts has no Widevine
- music videos, deliberately: this deployment is song/lossless-focused and does not carry video queueing or muxing paths

`AMD_WRAPPER_LANES` is no longer a useful performance knob. amcore-hiro-ts performs protocol and
decryption work in-process and uses one account/device identity; values above 1 are rejected.

## Configuration

See `.env.example`. The common runtime values are:

| Variable | Default | |
|---|---|---|
| `AMD_SESSION_SECRET` | generated per process | Set 32+ random characters to keep UI sessions across restarts. |
| `AMD_RIP_CONCURRENCY` | `4` | Maximum simultaneous track downloads. |
| `AMD_TS_LANGUAGE` | `ja` | Catalog metadata and lyrics language. Existing `AMD_VENDOR_LANGUAGE` values still work as a fallback in compose. |
| `AMD_DEDUP_ARTIST_SCOPE` | `loose` | Duplicate artist matching scope. |
| `AMD_NOTIFY_WEBHOOK_URL` | empty | Optional completion webhook. |

`AMD_LIBRARY_ROOTS` inside the container is `/library` and must contain the download root. The
supported compose deployment has exactly one root; additional roots are a hub advanced use, not
a compose knob.

## Development

```bash
go test ./...
go vet ./...
cd adapter-ts
npm ci --ignore-scripts
npm run setup:amcore
npm run build
npm test
```

The Go hub is under `cmd/amd-hub` and `internal/`. The TypeScript adapter is under
`adapter-ts/`; `adapter-ts/vendor/` is an ignored upstream checkout created by
`npm run setup:amcore`. Downstream corrections belong in `adapter-ts/patches/` and are applied
only while building upstream, then reversed so the checkout stays clean.

amcore-hiro-ts is pinned to a full commit SHA in both `Dockerfile` and
`adapter-ts/scripts/setup-amcore.mjs`. The current pin is `01a3c51171287e4a0486f424f3712f202205bcc0`.
The build also carries downstream patches that normalize Android playback provisioning to
`dt:66` and retry transient GET 5xx catalog responses inside amcore's rate-limited request
path. Unpatched amcore revisions can provision identities Apple rejects with subscription
playback error 5113, and one edge 503 can otherwise fail a whole artist expansion.

## Security and packaging notes

Only the web UI port (`8080` by default) is published. The wrapper-shim status API stays on the
container loopback. No Android rootfs, user namespace, QEMU, NDK, `seccomp:unconfined` or
`systempaths=unconfined` is required anymore; compose no longer asks for those reductions in
container isolation.

amcore-hiro-ts is AGPL-3.0-only and is downloaded and compiled at image build time rather than
vendored into this repository. The image includes its license text. Treat redistribution of the
resulting image as a licensing decision, not an accidental implementation detail.
