# AGENTS.md — amdl_extend

Workspace notes for agents. General engineering rules come from the global
`~/.config/opencode/AGENTS.md` and still apply. This file records repo-specific
facts that are hard to infer from the code.

## A discarded Go port, so nobody revives it by accident

`origin/arena/01a0e5ba-amdl-extend` holds 13 commits that port `hub/` to Go (34 `.go` files,
last touched 2026-09-28, 36 commits behind this branch). **It is abandoned, not pending** —
the Python hub is the hub. Nothing on the current branch depends on it, `git ls-files '*.go'`
is empty here, and `main`/`master` never carried it.

This paragraph exists because the branch is the single largest undocumented thing in the
repository: a reader who finds it in `git branch -r` has no way to tell "work in progress I
should build on" from "a dead end". The remote branch has deliberately **not** been deleted —
deleting it is a one-way, published operation — so the record is here instead. If you are
reading this because you want to finish the port, that is a new decision and it needs one:
the commits are evidence about *what* a Go port would have to reproduce, not a head start.

## Layout: this repo, plus two upstream trees the build clones

| Upstream | Pin — the `ARG` in the `Dockerfile`, full 40-char SHA |
|---|---|
| `WorldObservationLog/AppleMusicDecrypt` | `VENDOR_COMMIT=e1fc954b1dcbe300e2f731e8dc42899d050f22e2` |
| `itouakirai/wrapper` | `WRAPPER_COMMIT=c61dea9a09627300818a026879565a213be54b73` |

**Neither tree is in this repository.** No `.gitmodules`, no gitlink, no
`git submodule status`: the Dockerfile clones both at build time, pinned by those
args — full SHAs, never abbreviations (an abbreviated prefix stops resolving the
day upstream adds a colliding object, and CI greps these `ARG NAME=value` lines,
so keep that shape). A plain `git clone` of this repo is therefore enough to
build the image, and `.gitignore` and `.dockerignore` both exclude
`AppleMusicDecrypt/` and `wrapper/` as whole trees so a local checkout cannot
enter the build context. (Docker reads only `.dockerignore` — upstream trees' own
`.gitignore`s do not apply to the build context.)

Moving a pin is still deliberate: `wrapper`'s `rootfs/` is 101 tracked files, 98 of them
`.so` (the rest are `.gitkeep`, `linker64` and `tzdata`), so a re-pin changes the payload.

## The vendor tree: where it is, and what is CWD-relative

The client is cloned to `/app/AppleMusicDecrypt` — derived, not configured, by
`parents[2]` of the installed package. So three paths are resolved **relative to
the current working directory**, and `main.py` never chdirs:

- `config.toml` — `Config.load_from_config()` default arg
- `assets/prefetch_template.json` — `EMBEDDED_TEMPLATE_PATH`
- `downloads/` — default `dirPathFormat`

`RipperHost` holds the process CWD at the vendor root for its whole life, which
is the only reason the image's layout is load-bearing. Two consequences:

- `config.toml` must be built *at* the vendor root, and the image builds it there
  from upstream's `config.example.toml`. A config anywhere else is not a
  different config — it is one that is silently ignored while the image's own is
  used instead.
- Launching the client from anywhere else silently skips the embedded FairPlay
  prefetch template and starts making `/key` RPCs it doesn't need to.

There is no host checkout to run the client against, so upstream's own
`uv sync` / `uv run python main.py` are not part of this repository's workflow.
The image is the only supported way to run it.

**Login happens wrapper-side, not in this client.** The client only ever talks
to a wrapper HTTP API at `[instance] url`. The image's `AMD_WRAPPER_BINARY` names
`wrapper-lite-rootless`, not `wrapper-lite-qemu`, because the QEMU build has no
host rootfs and cannot serve the 2FA code the hub writes.

## Stale `__pycache__` will silently lie

CPython validates a `.pyc` by source mtime+size, so a source file rewritten
within the same size and second keeps its old bytecode. Before believing a
failure in `hub/`, run `find hub -name __pycache__ -type d -exec rm -rf {} +`
and re-run.

## `hub/` invariants

- **`normalize()` is applied to both sides of every comparison**, and the
  album-name path uses `strip_track_prefix=False`. If the index build and the
  lookup disagree, every album lookup misses and nothing is ever skipped.
- **`dedup.find_duplicate` is a pure function** over a `LibraryScan`. It must
  not grow a cache, a filesystem read, or an index table.
- **`RipperHost` holds the process working directory.** Every path `hub/` uses
  is therefore absolute — a relative path added later will resolve against
  `AppleMusicDecrypt/` and fail silently on reads.

Run tests: `cd hub && uv run pytest -v`

## Client architecture

- **DI is `creart`.** Creators are registered in `main.py` in strict dependency
  order. Adding a singleton means adding an `AbstractCreator` subclass *and* an
  `add_creator` call there.
- **TUI is Textual**, and `prompt_toolkit` is no longer a runtime import anywhere
  (`src/tui/legacy.py` mentions it only in its history comment). It became Textual at
  the v3 pin, which is also why `textual` and `rich` are in `hub/pyproject.toml`.
  Never call `os._exit` — use `app.exit()` (TUI) or `_LegacyExit` (legacy REPL);
  upstream's own `cmd.py::handle_exit` states the same reason (it skips the terminal
  restore the alternate screen needs).
- **Two decryption paths:** FairPlay (`temari` Rust cdylib) for most content,
  Widevine (`src/legacy/` + pywidevine) for `aac-legacy` and music videos.
- **Container handling is hand-written** (`src/mp4.py`, `src/mux.py`,
  `src/defrag.py`). Zero external binaries — do not introduce ffmpeg/mp4box.

## Building `wrapper/`

**Do not build the wrapper on the host.** The Dockerfile has a `wrapper-build`
stage and `docker compose up -d --build` is the whole procedure.

The two CMake flags and the NDK pin are documented at the instructions that use
them, and `hub/tests/test_deployment.py` asserts all three — the flags because
each alone is a build that fails later and more confusingly, the pin because a
version that moved would rebuild the payload with a different clang under
`-Wall -Werror`. `NDK_VERSION` is spelled as upstream's Dockerfile spells it and
is deliberately **not** a value to raise; the test asserts 23 and says why.

## `amd-hub`: the deployment

`hub/` is the only code this repository owns. The two upstream trees are not
here at all: a local `AppleMusicDecrypt/` or `wrapper/` is an untracked working
copy that the build ignores, so an edit made there cannot reach the image and
`git status` will not report it.

```bash
cp .env.example .env && $EDITOR .env        # AMD_PASSWORD is required
docker compose up -d --build
docker compose logs -f amd-hub
cd hub && uv run pytest -v                   # ~775 tests; `--collect-only -q` counts
```

### Verifying changes

- Tests: `cd hub && uv run pytest` (~75 s with the vendor tree in place; slower
  without it, because failing tests still pay their timeouts). CI runs exactly
  `uv run --locked pytest -q` from `hub/` on Python 3.13 (`.github/workflows/test.yml`).
  Run it through `uv` and never with the host interpreter: 3.13 is the only version the
  suite is written and run against, and the image is `python:3.13-slim`, so a green run
  on anything else would be green on something the image does not ship. A 3.12 hang in
  `asyncio.Server.close()` was recorded here for a long time and does **not** reproduce
  today (`uv run --locked --python 3.12 pytest -q` completes in ~105 s, with 133
  failures from the version gap). `hub/pyproject.toml` therefore says
  `requires-python = ">=3.13"` and ruff targets `py313`; the old `>=3.11` promised
  interpreters the suite had never been run on.
- On a **fresh clone** the suite first needs the vendor tree: clone
  `AppleMusicDecrypt` at the Dockerfile's `VENDOR_COMMIT` and copy
  `config.example.toml` → `config.toml` (CI does both). Without it 73 tests fail and
  125 skip (measured against the current pin).
- Any `docker compose` subcommand on a fresh checkout fails on the `:?` guards by
  design — compose interpolates the whole file before anything else. Copy `.env` first.
- `hub/deploy/` holds the deployment's probes: `build_gate.py` runs as the image's
  last build step; `acceptance_check.py` checks library claims against the real
  mounted tree (copy it in with `docker compose cp`, not `docker cp`);
  `mutation_check.py` mutates Dockerfile/compose/.dockerignore to prove each
  invariant can actually fail — run it after changing any deployment assertion. It rewrites
  tracked files in place and so refuses to start on a dirty tree: commit or stash first, or
  run it in a throwaway copy. `--check-patterns` is the 5-second half — it reports which
  mutations no longer match anything (a *stale* pattern is a broken check, not a caught
  mutation, and it is reported as its own category rather than as a survivor) without
  running pytest; start there after touching `scheduler.py`, `api/library.py`,
  `library.html`, `Dockerfile`, `compose.yaml` or `.dockerignore`, since those are what the
  patterns point at;
  `oversubscribe_check.py` re-runs a timing-sensitive test under 2× CPU (one
  supervisor test passed 25/25 isolated and failed 20/20 oversubscribed, so a lone
  pass on those is not evidence).
- ruff is configured in `hub/pyproject.toml` (`F821` is the rule that matters —
  an undefined-name `NameError` shipped once because a "ruff clean" didn't cover
  `ripper_host.py`; `E501` is deliberately off). It **is** a CI gate:
  `.github/workflows/test.yml` runs `uv run --locked ruff check .` from `hub/` before
  pytest.

### Key invariants

- **`PYTHONPATH` is `/app/hub`** (the directory that *contains* the package).
- **No `user:` in compose.** The launcher `unshare(CLONE_NEWUSER)`s with a
  single-uid map, so a non-root container cannot write a root-owned rootfs.
- **No `network_mode: host`.** The launcher does not unshare a network
  namespace, so `host` would put its bind on the host's loopback.
- **One process.** `--workers 1` lives in `hub.app.main()`.
- **Both `security_opt` values are mandatory** and `cap_add` must stay absent.
- **The Apple token DB is not on `/data`.** The launcher chroots *before*
  resolving `--base-dir`, so it needs the `wrapper-data` volume at
  `/opt/wrapper/rootfs/data`.
- **Boot time:** ~65–75 s with no Apple account, ~20 s with one logged in.
  `start_period: 120s` covers the no-account case.
- **An open WebSocket connection delays shutdown.** Close browser tabs on `/queue`
  before restarting.
- **Apple credentials are a deliberate exposure.** They reach the wrapper on a
  login child's argv. Never write them to the image, compose, or any `ENV`.

### Wrapper lanes

`AMD_WRAPPER_LANES` (default 1) runs that many `wrapper-lite-rootless` processes; each is a
separate Apple device, which is the only parallelism Apple allows. `hub/hub/wrapper_pool.py`
holds the why-and-how at length; the invariants are:

- **A lane is not a device without `--device-info`.** `lite` derives the Android ID that
  identifies the device from a hash of the **account username**, and caches it in
  `<base-dir>/ANDROID_ID`. Two lanes with different base dirs and ports on one account are
  therefore the *same device* unless the ninth field of the device string is overridden. Lane 0
  is deliberately left alone so an existing deployment keeps its registered identity; lanes
  above it get an ID generated once and persisted in `<base-dir>/hub-device-id` (a fresh ID per
  restart would spend a device slot per restart).
- **The override goes to the login child too**, not only the serving child. Without it the
  login child writes the account-hash ID over `ANDROID_ID` and the lane silently reverts to the
  shared identity.
- **Ports are exclusive and the client's port belongs to the router.** With lanes, the client's
  baked `[instance] url` (12340) names a router (`hub/hub/wrapper_router.py`); lanes listen on
  `12340+i`. Two `lite`s on one port do **not** fail — they `SO_REUSEPORT`-share it and answer
  each other's requests.
- **One lane per track, not one lane per request.** `/m3u8`, `/key` and `/lyrics` for a track
  must come from the same device; the router keeps a per-`adamId` affinity and moves a track
  only when its lane stops answering.
- **The router's `/status` is lite-shaped on purpose**: `regions` only. `clientCount`/`ready`
  are what make the client think it is talking to `wrapper-manager` and start its own HTTP
  login — login is the hub's job.
- **`AMD_RIP_CONCURRENCY` is the hub's, not a lane's.** There is one worker pool and one wrapper
  URL, so n lanes do not multiply it; the router spreads the workers across lanes. `lanes` above
  `rip_concurrency` leaves lanes idle, which is logged at startup
  (`wrapper_pool.idle_lane_warning`) rather than corrected — silently clamping would be a
  throughput claim nobody could check.

### Library roots

**There is one, and which host directory backs it is the operator's.**
`AMD_LIBRARY_HOST` in `.env` names it — any directory, required, with no default.

`create_host_path: false` on that bind is load-bearing. Compose's short syntax
creates a missing host path, so a directory that does not exist is a failed
start naming the variable rather than an empty library.

### The seam rule

`hub/hub/ripper_host.py` is the only module allowed to reach the vendor tree.
`tests/test_ripper_host.py` walks the AST of `hub/hub/` and `hub/deploy/`,
failing on any `import src.*`, on `importlib`/`runpy`, on `__import__`, and on
any reference to `sys.path`. One exemption: `hub/hub/vendor.py`, a deliberate
pass-through to a single `AppleMusicURL.parse_url`.

## Environment facts

- `hub/` is a `uv` project and the image pins `python:3.13-slim`. Use `uv run pytest`
  — never bare `python3`, whose interpreter is a different minor version.
- `ffmpeg` and `cmake` are on PATH; `/dev/kvm` exists. Go 1.27 is installed.
- A local `AppleMusicDecrypt/downloads/` is tens of GB and gitignored. Don't walk it,
  grep it, or be surprised when `du` is slow.
