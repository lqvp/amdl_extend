# AGENTS.md — amdl_extend

Workspace notes for agents. General engineering rules come from the global agent rules and still apply. This file records repo-specific facts that are hard to infer from the code.

## Current architecture

The supported implementation is:

```text
Go hub (`cmd/amd-hub`, `internal/`)
├─ TypeScript vendor adapter child (`adapter-ts/dist/server.js`)
│  └─ pinned amcore-hiro-ts dist: catalog, download, FairPlay, mux/tags/lyrics
└─ wrapper-compatible TypeScript shim child (`adapter-ts/dist/wrapper.js`)
   └─ pinned amcore-hiro-ts account/login/device state
```

Python, `AppleMusicDecrypt`, upstream `wrapper`, `wrapper-lite`, QEMU, the Android NDK and the Android rootfs are not runtime dependencies and must not be reintroduced. Historical docs under `docs/` describe the old migration and are not the current deployment contract.

`adapter-ts/vendor/` is an ignored upstream checkout created by `npm run setup:amcore`; do not edit it as though it were owned source. Downstream corrections belong in `adapter-ts/patches/`, are applied only for the upstream build, then reversed. The runtime build must contain `(dt:66)` in `vendor/amcore-hiro-ts/dist/fairplay/identity.js`; without it Apple subscription playback can fail with error 5113.

## A discarded Go port, so nobody revives it by accident

`origin/arena/01a0e5ba-amdl-extend` holds 13 commits from an abandoned earlier Go port. It is evidence about scope, not implementation input. Do not revive it without a new explicit decision.

## Verification

```bash
go test ./...
go vet ./...
cd adapter-ts
npm ci --ignore-scripts
npm run setup:amcore
npm run build
npm test
```

CI runs the same Go and adapter jobs in `.github/workflows/test.yml`; image build validation is `.github/workflows/build.yml`.

There is no Python test suite, interpreter dependency or Python source tree.

## Runtime invariants

- **One Go entrypoint.** It owns the broker, job store, scheduler, sessions and web API in one process. Do not add replicas, scaling flags or a second hub process against the same DB/library.
- **Only port 8080 is published.** The wrapper-shim status endpoint is unauthenticated and loopback-only.
- **No namespace hardening reduction is needed.** Compose must not re-add `seccomp:unconfined`, `systempaths:unconfined`, `SYS_ADMIN`, a rootfs mount or a wrapper-data chroot volume.
- **`/data` holds both queue and account state.** `hub.db` is queue/history; `/data/wrapper` is amcore account/device state. Old upstream wrapper databases are not compatible.
- **Apple credentials remain a deliberate short-lived exposure.** The shim login child receives them on argv because that is the existing supervisor contract. Never write them to the image, compose, logs, env files or the job DB.
- **One account/device identity.** `AMD_WRAPPER_LANES` must stay 1. amcore-hiro-ts performs protocol/decryption in-process, and multiple simultaneous shims would not be distinct useful device lanes.
- **Shutdown drains in-flight jobs.** The scheduler stops new claims, drains for up to 300 seconds, and only then the Go hub stops its Node children. Compose's longer stop grace is load-bearing.

## Queue/library invariants

- **A shutdown stops new claims.** Without it a drain keeps claiming the next row as each finishes.
- **`running` rows do not survive an ungraceful stop.** `JobStore.RecoverInterrupted` requeues them as `waiting` at boot.
- **Terminal `done` and terminal `already_exists` both become job `done`.** Job status alone does not prove a fresh file write; use events/bytes/paths when validating downloads.
- **Progress writes are coalesced.** Small sub-1% updates inside 0.5 s are skipped; terminal marks always write.
- **The queue page is a window, not the whole queue.** It carries the oldest 500 active rows plus recent terminal rows.
- **The library scan is never on a page's critical path.** Scan caches are prewarmed only when the queue is idle; the queue page must not synchronously trigger a scan.
- **`normalize()` is applied to both sides of duplicate comparisons.** Album lookup uses the same whitespace/prefix rules for indexed files and rendered output names.
- **Dedup renders the output filename through the adapter.** Do not reimplement filename matching in Go.

## Download behavior and hard limits

- Songs write to `<root>/<Album Artist>/<Album>/<disc>-<track:02> <title>.m4a`.
- The adapter embeds cover/metadata, writes `.lrc` sidecars when lyrics exist, and writes `cover.jpg`/`cover.png` beside the media.
- Codec selection is exact. amcore quality tiers can fall back internally, so the adapter pre-resolves and post-checks the codec.
- `aac-legacy` / Widevine `.m4p` is unsupported because amcore-hiro-ts has no Widevine.
- Music videos are deliberately unsupported; do not reintroduce video URL expansion or downloader branches.

## Environment facts

- Go 1.24 is available at `/home/ubuntu/tools/go1.24/bin/go` on this VM even when `go` is not on PATH.
- Node is available on PATH for adapter development.
- Do not walk or copy large local music/library trees unless the task requires it.
