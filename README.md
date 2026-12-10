# amd-hub

A web UI over the [AppleMusicDecrypt](https://github.com/WorldObservationLog/AppleMusicDecrypt)
client and the `wrapper-lite` backend, packaged as one container. It watches your music library,
deduplicates against it, and drives the downloader so an album is requested from a browser
instead of a terminal.

## Run it

```bash
git clone <this repo> amdl_extend
cd amdl_extend

cp .env.example .env
$EDITOR .env                      # two required values, see below
docker compose up -d --build
docker compose logs -f amd-hub
```

`.env` needs **two** values, and `docker compose up` stops with a message naming whichever one
is missing:

| Variable | What it is |
|---|---|
| `AMD_PASSWORD` | The web UI's single shared password. Any string. |
| `AMD_LIBRARY_HOST` | The absolute path of a directory holding your music. Any directory — it does not have to be a separate drive, and it does not have to be NTFS. |

`AppleMusicDecrypt/` and `wrapper/` are not in this repository at all. The Dockerfile clones both
upstream repos at build time, each pinned to a commit hash, so a plain clone is all you need and
there is nothing to update by hand. One stage compiles the wrapper's launcher and Android payload
with the NDK, which means there is no host build to do and no prebuilt binary to go looking for.

The first build downloads the NDK (692 MB, one layer, cached afterwards), clones those two repos,
and fetches cJSON and Dobby for CMake, so allow a few minutes on a cold cache and expect the
network to be the slow part. Later builds reuse the layers and do not.

Then open <http://localhost:8080/>. The first boot takes a bit over a minute before the
port answers — see [Why the first boot is slow](#why-the-first-boot-is-slow).

To check the library directory before starting, read the value back out of `.env` rather than
expecting your shell to have it — compose consumes that file, the shell does not:

```bash
. ./.env && ls -d "$AMD_LIBRARY_HOST" && echo "library found"
```

Stop it with `docker compose down`. Add `-v` to forget the Apple login and the queue.

## Logging in to Apple

The hub's own password (`AMD_PASSWORD`) gets you into the web UI. The **Apple account** is
separate, and this is the part worth reading twice:

1. Open the UI and log in with `AMD_PASSWORD`.
2. `POST /api/wrapper/login`, or the wrapper panel in the UI, with your Apple ID and password.
   They go straight to the wrapper's login process and are held nowhere else — not in the
   environment, not in the database, not in the log pane.
3. If the account uses 2FA, the wrapper asks for a code. The hub notices, and
   `POST /api/wrapper/login/2fa` takes it. The code is written to
   `/opt/wrapper/rootfs/data/wrapper/2fa.txt` inside the launcher's own filesystem, mode 0600,
   and the wrapper deletes it once it has read it.
4. Restart the wrapper (`POST /api/wrapper/restart`). It comes up with your account, `regions`
   populates, and downloads can start.

**The Apple account is stored in a Docker volume, not in the image.** Deleting the volume
(`docker compose down -v`) is how you make the hub ask again.

### Why your Apple password is on a process's command line

The wrapper takes credentials in exactly one way: `--login user:pass` on its command line. There
is no stdin path, no socket, no file. So for as long as the login process lives, its arguments
are readable via `/proc/<pid>/cmdline` by any process running as the same user.

This is a deliberate, recorded trade rather than an oversight, and what bounds it is
the shape of the deployment: the container runs a single service process as one user, so the only
readers of that command line are the hub itself and the login process, and the login process
lives for seconds. It is not protection on a multi-tenant host.

## What is exposed

One port, `8080`, on your LAN. The wrapper's own API (port 12340) is unauthenticated and serves
decrypted audio, so it is bound to the container's loopback and **never published**.

The container is not `privileged` and adds no capabilities. It does run as root, which the
rootless launcher requires: it creates a user namespace with a single-UID map before touching its
own filesystem, so a non-root container cannot write a root-owned rootfs.

One `security_opt` value is a real reduction in hardening and is worth stating plainly.
`systempaths=unconfined` removes Docker's masking of `/proc`, so inside this container a root
process can write `/proc/sys` kernel tunables — including `/proc/sys/kernel/sysrq`, which
together with the now-writable `/proc/sysrq-trigger` gives `reboot` and `crash`. Without it the
container cannot start the wrapper at all: Docker over-mounts twelve paths under `/proc`, the
launcher mounts its own `procfs` in its user namespace, and the kernel refuses with
`mount proc failed: Operation not permitted`. Adding `SYS_ADMIN` does not help — that was a
control experiment, and it failed the same way.

## The library root

There is one root, and it is the same tree for both halves of the job: the client downloads into
it and the hub scans it before every download, so a track already on disk is skipped and
`skip_reason` names the exact paths that matched. It is mounted at `/library` inside the
container, and `AMD_LIBRARY_HOST` in `.env` says which host directory that is.

Those two are the same mount, so they cannot be set apart — `AMD_LIBRARY_HOST` on the host,
`AMD_LIBRARY_ROOTS` in the container — and compose refuses to create the host path, so a
directory that does not exist is a failed start naming the variable rather than an empty library.
Check it exists before the first start: a root that cannot be *read* is reported as degraded, but
a root that is a silently empty mount point is not, and the symptom would be a quiet
re-download of everything that lived there.

## Configuration

All of it is in `.env`; see `.env.example` for the annotated list. The ones worth knowing about:

| Variable | Default | |
|---|---|---|
| `AMD_PASSWORD` | — | **Required.** The web UI's single shared password. |
| `AMD_LIBRARY_HOST` | — | **Required.** The host directory holding your music. Any directory; no default, because a wrong guess is an empty library that reads as healthy. |
| `AMD_SESSION_SECRET` | generated per process | Set it (32+ chars) to stay logged in across restarts. |
| `AMD_RIP_CONCURRENCY` | `4` | How many tracks to rip at once. `1` restores one-at-a-time. |
| `AMD_HTTP_PORT` | `8080` | The **host** port to publish. The container always listens on 8080. |
| `AMD_DEDUP_ARTIST_SCOPE` | `loose` | `strict` also requires the artist to match before an album counts as already-downloaded. Any other value is refused at startup rather than quietly becoming `loose`. |
| `AMD_NOTIFY_WEBHOOK_URL` | empty | POSTed once when the queue drains. Unset means silent. |
| `AMD_VENDOR_LANGUAGE` | `ja` | Region metadata language, written into the client's `config.toml` at build time — changing it needs a rebuild. |
| `AMD_WRAPPER_LANES` | `1` | How many wrapper processes to run, i.e. how many of the account's devices to download through at once. See [Using more than one device](#using-more-than-one-device). |

Every name in that table reaches the container, which is not a coincidence: a variable that
the hub reads but compose never passes on is a setting that looks configured and does
nothing, so `test_every_setting_load_settings_reads_is_somewhere_in_the_deployment` requires each
one to be wired into compose's `environment:` block or an `ENV` in the `Dockerfile`. Being
mentioned in `.env.example` does not count.

### Experimental `amcore-hiro-ts` adapter

The image also carries an opt-in TypeScript adapter built from
[amcore-hiro-ts](https://github.com/SyngUp/amcore-hiro-ts), pinned by commit in the same way
as the two supported upstreams. It replaces the Python vendor adapter process and performs
catalogue lookup, FairPlay key handling, download, muxing, tagging, cover embedding and lyric
sidecars through that library. `python` remains the default and the supported path.

To try the spike, set these lines in `.env` and rebuild:

```bash
AMD_ADAPTER_MODE=amcore-ts
# Optional; both already default to the image layout.
AMD_TS_DOWNLOAD_ROOT=/library
AMD_TS_WRAPPER_BINARY=/app/adapter-ts/dist/wrapper.js
```

Only `AMD_ADAPTER_MODE` is required. The wrapper shim is selected automatically in this
mode; `AMD_TS_DOWNLOAD_ROOT`, `AMD_TS_WRAPPER_BINARY`, `AMD_ADAPTER_NODE` and
`AMD_ADAPTER_TS_ENTRY` have image-correct defaults and should not be changed outside
development.

This is a spike, not feature parity:

- `aac-legacy` is not supported. Tracks that exist only as legacy Widevine `.m4p` fail instead
  of using the current fallback path.
- Music-video support is limited to FairPlay dual-track HLS. PlayReady-only videos are not
  supported by amcore-hiro-ts.
- Wrapper lanes do not create separate device identities in this mode. `AMD_WRAPPER_LANES`
  must stay `1`; the hub refuses larger values rather than starting identical lanes.
- Output naming approximates the default `{album_artist}/{album}` and
  `{disc}-{track:02} {title}` formats; arbitrary AppleMusicDecrypt `config.toml` templates do
  not apply.
- Downloads are assembled in memory before the adapter writes them. Music videos can therefore
  use much more memory than the Python path.
- Account state is stored under `/data/wrapper` in the hub-data volume rather than the old
  wrapper token database. The two login states are independent. The build applies a small
  downstream patch so provisioning uses Apple's accepted Android Music `dt:66` device token;
  accounts created by an earlier unpatched spike must be logged in again once so that state
  can be replaced.

License note: amcore-hiro-ts is AGPL-3.0. The image copies its compiled `dist` and license,
but this repository currently declares no license, so redistributing that image needs an
explicit licensing decision before the spike is treated as the supported path.

Running the hub outside compose needs both required variables in the environment —
`AMD_PASSWORD` and `AMD_LIBRARY_ROOTS`; the app does not read `.env`, which compose alone
consumes. That second name is the container-side root, published as an `ENV` in the image and
stated again beside the bind in `compose.yaml`, and it is deliberately not interpolated from
`.env`: a value compose silently preferred over the image's would point the scan at a tree the
client never writes into.

Everything else — the wrapper binary, its base directory, the database path, the bind address —
is an `ENV` in the `Dockerfile`, on purpose: those values have to agree with the config file
inside the image, and the build asserts that they do. Changing one means changing it in one
place.

Upstream's own settings — 52 of them, counted from `config.example.toml` at the pinned commit —
are read from `/app/AppleMusicDecrypt/config.toml`, which the image builds from that example. To
change one, edit that file in the image and rebuild — there is no environment variable for it,
because upstream's config loader has none.
`region.language` is the exception: it is a build ARG, so `AMD_VENDOR_LANGUAGE` in `.env` plus a
rebuild is enough.

## Why the first boot is slow

About 65 to 75 seconds, and it is not a bug. The wrapper takes 12–19 seconds to start serving, and the
hub will not declare it ready until `/status` reports a non-empty `regions` list — because an
instance with no regions cannot download anything. On a host with no Apple account logged in, that
means the hub waits out its full 60-second startup budget and then tells you so precisely:

> no account is logged in on the wrapper at http://127.0.0.1:12340/status: it is up and
> answering /status, but regions is empty, so it cannot serve a download.

That is a login prompt, not a failure. Log in as above and restart the wrapper. The container's
`start_period` is 120 s for exactly this reason; lowering it makes a correct boot look like a
crash loop.

## Using more than one device

An Apple ID authorises up to ten devices, and each one can download independently — that is
the only parallelism Apple offers, so it is the only one that helps here. `AMD_WRAPPER_LANES`
runs that many wrapper processes and spreads downloads across them.

It is off by default, and raising it is a trade rather than a speed dial:

- **Each lane is a device, and devices are a capped resource.** The account has ten slots in
  total, shared with your phone and any computer signed in to Apple Music. Two lanes leave
  eight.
- **Each lane logs in separately**, so each one needs its own 2FA code from the same account.
  The queue page grows a login box per lane.
- **It may buy nothing.** Most of a track's wall clock is the wrapper answering metadata
  requests before any audio moves, and those calls are per device — but if the limit you are
  actually hitting is Apple's per-account rate limit, more lanes will not move it. Try `2`,
  watch whether a long queue drains faster, and only then raise it.

**`AMD_RIP_CONCURRENCY` is the whole hub's concurrency, not one device's.** The rip path has
no notion of a lane — it has one wrapper URL and one pool of workers — so n lanes do not
multiply it: the router spreads those workers across the lanes. Ask for four lanes with the
default concurrency of `4` and you get four rips at once, roughly one per lane. Ask for four
lanes with `AMD_RIP_CONCURRENCY=2` and two lanes are idle at all times, which the hub says in
the log at startup rather than trimming the lanes for you. As a starting point:

```bash
AMD_WRAPPER_LANES=4
AMD_RIP_CONCURRENCY=4      # one rip per lane; raise it if tracks are still waiting
```

Two things about the implementation are worth knowing when something looks wrong:

- The lane on `AMD_WRAPPER_PORT` (12340) is the first one and it is not a wrapper above one
  lane — it is a router. It picks **one** lane per track and keeps that track's `/m3u8`,
  `/key` and `/lyrics` on it, because those calls describe one device's view of the track and
  splitting them fails in a way that reads as a decryption error. If a single lane dies, its
  tracks move to a live one.
- The first lane keeps whatever identity is already registered with Apple. Lanes after it get
  a device identity generated once and kept in that lane's base directory, so a restart does
  not spend a fresh slot. Deleting a lane's directory (`docker compose down -v`, or removing
  `<base-dir>-<n>`) forfeits that slot's identity.

## Operations and troubleshooting

**"The queue is not moving and the wrapper says it cannot serve."** The page names the cause
above the queue. Two of those causes are Apple-side and not the hub's to fix:
*Device limit reached* means the account's ten device slots are used — remove one in Apple Music
(Account → Manage Devices), then press **Start**. *Disabled or locked account* has to be resolved
at appleid.apple.com before Start can help. The lane card shows that lane's device id, which is
the only string that identifies it in Apple's own device list. Lane 0 derives its id from the
account and has no `hub-device-id` file; the other lanes keep theirs in
`data/wrapper-data/wrapper-<n>/hub-device-id`, and deleting that file is what spends a fresh
device slot on the next start.

**"Audio codec 'alac' not found" / "Lossless audio does not exist".** The first is usually
not an ALAC-availability problem. For some tracks the wrapper's `/m3u8` is a legacy `.m4p`
media file rather than an HLS master, and the client's HLS path cannot read it (its own codec
fallback re-reads the same URL, so it ends at "not found" too). With `AMD_CODEC_FALLBACK` on
(the default), such a track is retried once as `aac-legacy`, which fetches it through the
Widevine path; the row's codec changes to `aac-legacy`, so the fallback is visible. The other
messages in that family are catalogue facts -- the track is not available in the storefront --
and the queue carries the client's reason verbatim; re-queueing will not change them.
`AMD_CODEC_FALLBACK=0` keeps lossless-or-nothing behaviour.

**"How much is left, how fast, and will the disk hold it?"** The Queue page's dashboard has
an overall progress bar, remaining, saved and processed per minute, ETA at the processed rate,
ripping/lanes, failed, disk free, and a saved-per-minute sparkline for the last 30 minutes. It
is one `/api/stats` read every five seconds; the per-row bars show bytes for a running track
whose total is not known yet.

**"The queue page opens instantly even with a huge queue."** The table is a window (the
oldest 500 active rows, plus the recent finished page) and the rest is paged in as it drains;
the library count is a cached background walk, so it can read `scanning…` for about two
minutes after a restart on a large collection. Reload the page to see the count once it lands.

**"A very long paste."** The form sends URLs in chunks with progress, and the server expands
several at once while isolating each URL's failure: one artist the catalogue answers
incompletely is reported beside the links that queued, instead of turning the whole paste into
a 500. Only the links that were not attempted stay in the form after an interruption.

**"Why did a lane stop on its own?"** A device-limit or disabled-account death is confirmed by
exactly one automatic restart and then latched — the hub does not keep retrying a cause that
reproduces. The reason survives the process: the page shows it, and `/api/status` carries it as
`wrapper.reason`, with `detail`. **Start** tries every lane again; the lane's own
**Retry laneN** button retries just that one.

**"A stop takes five minutes."** That is the drain, not a hang: in-flight rips get up to 300 s
to finish, and the page is already offline while it runs, so the log is the only place that
says anything — `shutting down: finishing in-flight downloads ... up to 300s`. Killing it early
is safe; the next boot requeues rows that were interrupted mid-download.

**"The queue reconnected after a restart."** Expected: `/queue` is a WebSocket and reconnects
on its own. Closing the tab before a restart saves the shutdown up to 15 s, but an open tab no
longer blocks it.

## Development

```bash
cd hub && uv run pytest -v          # adapter seam and deployment contract tests
```

The operator-facing hub is the Go code under `cmd/amd-hub` and `internal/`. Python remains
only in `hub/vendor_adapter` plus the small `hub/hub/ripper_host.py` seam that boots upstream
AppleMusicDecrypt in-process. `AppleMusicDecrypt/` and `wrapper/` are upstream projects that
the build clones at a pinned commit and does not track here.

`hub/tests/test_deployment.py` holds the deployment's invariants — the vendor-path derivation,
`PYTHONPATH`, the config pin, the security posture, the mounts. `hub/deploy/build_gate.py` runs
as the image's last build step and asserts the same layout from inside the image.

The library page also carries a **per-root album count**, and that is not decoration. A drive
that is not plugged in is not necessarily *missing*: Docker's bind-mount autocreate makes the
directory, so the root arrives mounted, readable, and empty. Nothing reports that as a problem,
and the symptom is a quiet re-download of everything that lived on the drive. The count is what
makes a zero visible.

## Licence and provenance

`hub/` is the work of this repository. `AppleMusicDecrypt/` and `wrapper/` are upstream projects
with their own licences, cloned from their own remotes at pinned commits. Their sources are used
as-is; the image builds its own `config.toml` from upstream's `config.example.toml` and compiles
the wrapper's launcher and Android payload.
