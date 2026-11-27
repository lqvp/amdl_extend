"""The application: the singletons, their order, and the factory.

The scheduling concern -- the loop, the pool, the park vocabulary and the progress path
back from the seam -- lives in `hub/scheduler.py` and is wired in by the lifespan below.

**The startup order is not a list, it is a dependency chain.** The wrapper comes up first
because everything downstream of it is a client of it; the ripper host comes second because
`creart` cannot un-register a creator, so a host that failed to start has poisoned the
process for good and there is exactly one chance to start it; the scheduler comes last
because it is the only thing that uses both. `close()` reverses it, and the one ordering
there is not a convention: the scheduler is stopped and **awaited** before the ripper is
closed, because `RipperHost.close()` refuses while a rip is in flight and it is right to --
it holds the process working directory, which upstream resolves the FairPlay template and
the download directory against, and restoring it under a running rip fails silently for
reads.

**A wrapper that will not start does not stop the hub.** A fresh install has no Apple
account, so `supervisor.start()` fails with "no account is logged in", and that is the state
the login page exists for. Booting past it is what makes the hub usable at all; refusing to
boot would make "add your account" impossible. What is not optional is the message: it is
kept verbatim in `state.startup_error` and shown until a start succeeds.
"""

from __future__ import annotations

import asyncio
import contextlib
import os
import tomllib
from collections.abc import Sequence
from functools import partial
from pathlib import Path

import uvicorn
from fastapi import FastAPI

from hub import api
from hub.api.jobs import ExpansionRegistry, LeafRegistry, publish_log
from hub.auth import SessionStore
from hub.config import Settings, load_settings
from hub.events import EventBroker
from hub.jobs import JobStore, Progress
from hub.library_cache import LibraryScanCache
from hub.ripper_host import RipperHost
from hub.scheduler import (
    DRAIN_TIMEOUT_SECONDS,
    Scheduler,
    run_one,
    run_pool,
    scheduler_loop,
)
from hub.state import HubState
from hub.wrapper_pool import (
    WrapperPool,
    idle_lane_warning,
    lane_specs,
    router_port,
)
from hub.wrapper_supervisor import SupervisorError, WrapperSupervisor, observe_readiness


def download_root_from_format(value: str) -> Path:
    """Return the static absolute root before the first format field.

    The vendor receives a path template such as ``/library/{album_artist}/{album}``.
    Only the prefix before the first field is the fixed output root. Do not call
    ``resolve()`` here: a symlink is an operator-selected mount path, not permission to
    compare a different physical tree. Parent traversal is rejected even when it appears
    after a format field, because the template must not be able to escape the root.
    """
    if not isinstance(value, str) or not value.startswith("/"):
        raise ValueError("download.dirPathFormat must be an absolute path")
    if ".." in value.split("/"):
        raise ValueError("download.dirPathFormat must not contain '..'")

    prefix = value.split("{", 1)[0].rstrip("/") or "/"
    root = Path(prefix)
    if not root.is_absolute():
        raise ValueError("download.dirPathFormat has no absolute static root")
    # normpath is lexical; unlike Path.resolve it neither follows nor checks symlinks.
    return Path(os.path.normpath(root))


def validate_download_root(config_path: Path, library_roots: Sequence[Path]) -> None:
    """Refuse startup unless the vendor's write root is covered by a scanned root."""
    config_value = "<unavailable>"
    roots_text = ", ".join(str(root) for root in library_roots) or "<none>"
    try:
        with config_path.open("rb") as stream:
            config = tomllib.load(stream)
        config_value = config["download"]["dirPathFormat"]
        write_root = download_root_from_format(config_value)
        contained = any(
            write_root == root or write_root.is_relative_to(root)
            for root in library_roots
        )
        if contained:
            return
        reason = f"write root {write_root} is outside all configured library roots"
    except (OSError, KeyError, TypeError, tomllib.TOMLDecodeError, ValueError) as exc:
        reason = str(exc)

    raise RuntimeError(
        "unsafe vendor download path: "
        f"[download].dirPathFormat={config_value!r}; "
        f"Settings.library_roots=[{roots_text}]; "
        f"config={config_path}: {reason}"
    )


#: The AppleMusicDecrypt config the seam reads. Derived from this file's own location, never
#: from the working directory, for the reason in `ripper_host`'s own docstring: the hub's CWD
#: is `/app` in the container and `hub/` in a checkout, and both are wrong. And it must be
#: **absolute**, because `RipperHost` holds the process working directory for its whole life
#: and a relative path would resolve against `AppleMusicDecrypt/`.
def vendor_config_path() -> Path:
    return Path(__file__).resolve().parents[2] / "AppleMusicDecrypt" / "config.toml"


# --------------------------------------------------------------------------- #
# The factory
# --------------------------------------------------------------------------- #
def create_app(
    settings: Settings | None = None,
    *,
    supervisor: WrapperSupervisor | None = None,
    ripper: RipperHost | None = None,
    autostart: bool = True,
    ripper_config_path: Path | None = None,
) -> FastAPI:
    """Build the application. The one place the singletons are made.

    `settings` defaults to the process environment, so `uvicorn hub.app:app` is not a thing
    that has to be arranged; a caller that has settings in hand (a test, or a second
    deployment sharing the module) passes them.

    **`supervisor` and `ripper` are injection points, not an alternative design.** Both exist
    because the real ones need a wrapper binary and an AppleMusicDecrypt checkout, and the
    behaviour under test -- the wiring, the queue, the dedup decision -- needs neither. What
    is *not* injectable is the resolver: a fake expansion would make `POST /api/jobs` a test
    of the fake, and the six-non-idempotent-keys bug lives exactly on that seam.

    `autostart=False` skips the three startup steps and starts no scheduler, so a caller can
    drive `app.state.run_one()` a step at a time. The lifespan is still entered, so shutdown
    ordering -- which is where `RipperHost.close()`'s in-flight refusal lives -- is real
    under it.

    `ripper_config_path` exists for the same reason as the other two. It is resolved to an
    absolute path here rather than in `RipperHost`, because the host holds the process
    working directory for its whole life and a relative one would resolve against
    `AppleMusicDecrypt/` and fail silently for reads.
    """
    resolved = settings if settings is not None else load_settings()

    @contextlib.asynccontextmanager
    async def lifespan(app: FastAPI):
        state = app.state
        # Captured here, not at build time: `create_app` is called before there is a loop in
        # some contexts (a sync test, a REPL), and the progress callback needs the loop that
        # is actually running the scheduler. It is read and closed-checked on every tick.
        state.loop = asyncio.get_running_loop()
        try:
            if autostart:
                # The library walk is 153 s on the real tree, on the same HDD the downloads
                # write to. Pre-warm only when the queue is idle: after a restart with 22k
                # queued rows, the walk would compete with the first downloads for two and a
                # half minutes and the count is cosmetic. The queue page then says "scanning"
                # until the library page or the manual rescan asks for a walk. Tests build
                # their library around the app and call the library endpoints, which refresh
                # on demand, so they do not need (or want) this pre-warm.
                # The count is only a reason to skip an optional pre-warm. A store that is
                # already closed (a shutdown/reopen test, or a repeated lifespan in one
                # process) must not turn the decision into a failed startup.
                try:
                    active = state.jobs.counts()
                except Exception:  # noqa: BLE001 - the pre-warm is optional, not the store
                    active = {}
                if not (
                    active.get("queued", 0)
                    + active.get("waiting", 0)
                    + active.get("running", 0)
                ):
                    state.library_cache.refresh_in_background()

                # The vendor's write target and the hub's scan roots must overlap before any
                # long-lived process is started. Otherwise downloads can silently accumulate
                # in a tree that deduplication never scans.
                validate_download_root(state.ripper_config_path, state.settings.library_roots)

                # 1a. The lane router, before any lane: the client's baked `[instance] url`
                #     names this port, so a lane taking it would be a lane the client could
                #     not reach -- or, worse, a `SO_REUSEPORT` share where the client's
                #     `/status` and its `/key` are answered by different devices. With one lane
                #     there is no router and the lane has the port, exactly as before.
                if state.settings.wrapper_lanes > 1:
                    state.wrapper_router = _start_lane_router(state)

                # Reported, not corrected: more lanes than the pool has workers for is a
                # configuration whose extra devices buy nothing, and silently trimming the
                # lanes would be a throughput claim the operator could not check.
                _idle_lanes = idle_lane_warning(state.settings)
                if _idle_lanes:
                    publish_log(state, _idle_lanes)

                # 1b. The wrapper. A failure is recorded, not raised: a fresh install has no
                #     Apple account, and the login page is how that gets fixed.
                try:
                    await state.supervisor.start()
                except SupervisorError as exc:
                    state.startup_error = str(exc)
                    publish_log(state, f"the wrapper did not start: {exc}")
                else:
                    state.startup_error = None

                # 2. The client. A failure here *is* fatal for the process -- `creart` cannot
                #    un-register a creator, so a half-finished registration turns every later
                #    attempt into a `ValueError` about a duplicate target. The seam's own message
                #    says so; letting it propagate is what makes the container restart.
                await state.ripper.start()

                # 2b. A previous run that was killed rather than drained leaves rows in
                #     `running` with no process behind them. Nothing else will ever move them:
                #     `claim_next` only takes `queued` and the API refuses to retry `running`,
                #     so without this sweep such a row displays as a download that is still
                #     going, for ever. Requeueing is the same decision a wrapper crash makes.
                recovered = state.jobs.recover_interrupted()
                if recovered:
                    publish_log(
                        state,
                        f"the previous run stopped with {recovered} job(s) mid-download; "
                        f"they are queued again",
                    )

                # 3. The scheduler, last: it is the only thing that needs both.
                state.scheduler = asyncio.create_task(Scheduler(state).run())

            yield
        finally:
            if state.scheduler is not None:
                # Said out loud because the page is already unreachable: uvicorn closes
                # :8080 before the lifespan runs, so a `docker stop` that takes 40 s looks
                # like a hang unless the log says what it is waiting for.
                publish_log(
                    state,
                    "shutting down: finishing in-flight downloads before the wrapper stops "
                    f"(up to {DRAIN_TIMEOUT_SECONDS:.0f}s); the page is offline until this "
                    "completes",
                )
                await Scheduler(state).drain()
            # The host second and only once, and only if it was ever started. `close()`
            # refuses while a rip is in flight, so `_drain` has already waited; and it
            # refuses a *second* start in the same process, so a re-entered lifespan has to
            # leave it alone rather than try again.
            if getattr(state.ripper, "started", False):
                with contextlib.suppress(Exception):
                    await state.ripper.close()
            with contextlib.suppress(Exception):
                await state.supervisor.stop()
            if state.wrapper_router is not None:
                # After the lanes, so a lane still finishing a request is not answered by a
                # router that has already closed its client.
                with contextlib.suppress(Exception):
                    await _stop_lane_router(state)
            with contextlib.suppress(Exception):
                await state.library_cache.close()
            with contextlib.suppress(Exception):
                state.jobs.close()

    # `openapi_url=None` and not just `docs_url`/`redoc_url`. The latter two disable the
    # *browsers* that render the schema; the schema itself is a separate route, mounted by
    # default at `/openapi.json`, and it was answering 200 with the whole API surface to
    # anyone on the LAN. It is a `Route`, not an `APIRoute`, so the session guard never saw
    # it and no route-table test could have found it by the other means either.
    #
    # A machine-readable inventory of every route, every parameter and every response shape
    # is exactly what an attacker reads before choosing one, and the hub has no use for its
    # own -- nothing here generates a client, and the one consumer is a browser. So it is off,
    # and `test_the_only_unauthenticated_route_is_health` holds it off by reading
    # `app.openapi_url` rather than by trusting this line.
    app = FastAPI(
        title="amd-hub",
        lifespan=lifespan,
        docs_url=None,
        redoc_url=None,
        openapi_url=None,
    )

    # -- the singletons ----------------------------------------------------
    # The bag of attributes that used to hang off `app.state` one at a time is now a
    # declaration: `hub.state.HubState`. Same fields, same rules, `create_app` still
    # the only constructor -- what changed is that the interface sits in one file and
    # `slots=True` keeps it from growing an undeclared attribute. The invariant
    # comments live on the fields now; what stays here is the wiring.
    #
    # The host is built here rather than in the lifespan, because `on_progress` has to
    # be handed over at construction: the seam is one-per-process and `start()` may
    # never be retried, so an attribute set later would arrive too late for the rip it
    # is meant to describe.
    #
    # **`_progress`, not `partial(_on_progress, state)`.** The round-1 code had the
    # `partial`, which does not bind the state -- it builds a callable that, when the
    # seam calls it with a `Progress`, invokes `_on_progress(state, progress)`, and
    # `_on_progress` takes *one* argument and *returns* the callback. So every progress
    # tick raised `TypeError` inside the seam's sampler, where it became an unretrieved
    # task exception, and the progress column stayed empty for the whole download.
    # `test_create_app_hands_the_seam_a_live_progress_callback` calls what the factory
    # handed over, so it cannot come back.
    def _progress(reading: Progress) -> None:
        # Late binding: `state` does not exist while its own constructor arguments are
        # evaluated, and the callback fires long after them, so the closed-over object
        # is resolved at call time -- exactly what `_on_progress(app.state)` did.
        # The scheduler owns the progress path now: `Scheduler.forward_progress` holds
        # the `current_job` check and the `call_soon_threadsafe` hop to the loop. The
        # Scheduler is stateless beyond holding `state`, so late-binding it here is the
        # same late binding the closure has always had.
        Scheduler(state).forward_progress(reading)

    config_path = (
        Path(ripper_config_path).resolve() if ripper_config_path else vendor_config_path()
    )
    state = HubState(
        settings=resolved,
        sessions=SessionStore(secret=resolved.session_secret),
        broker=EventBroker(),
        jobs=JobStore(resolved.db_path),
        library_cache=LibraryScanCache(lambda: resolved.library_roots),
        leaves=LeafRegistry(),
        expansions=ExpansionRegistry(),
        ripper_config_path=config_path,
        # An injected `ripper` is left exactly as given: a test's fake already has
        # whatever behaviour it is asserting, and wrapping it in a real host to attach
        # a callback would defeat the injection.
        ripper=(
            ripper
            if ripper is not None
            else RipperHost(
                config_path,
                on_progress=_progress,
                m3u8_concurrency=(
                    resolved.m3u8_concurrency or max(2, resolved.wrapper_lanes)
                ),
            )
        ),
        supervisor=(
            supervisor
            if supervisor is not None
            else WrapperPool(
                lane_specs(resolved),
                binary=resolved.wrapper_binary,
                host=resolved.wrapper_host,
                # The supervisor scrubs every line before it reaches the sink (R6), which is
                # why its output can be shown at all; see `publish_log`. The pool prefixes the
                # lane id on top of that, so a restart in a multi-lane deployment names which.
                log_sink=lambda line: publish_log(state, line),
                # `bound_port` is what the page tells an operator the client talks to, and with
                # lanes that is the router -- not lane 0, which listens one above it.
                router_port=(
                    router_port(resolved) if resolved.wrapper_lanes > 1 else None
                ),
            )
        ),
        templates=api.build_templates(),
    )
    # The driving surface is bound after construction because each partial names
    # `state` itself; a constructor cannot hand an object to itself.
    state.jobs_counts = partial(_jobs_counts, state)
    state.run_one = partial(run_one, state)
    state.run_pool = partial(run_pool, state)
    state.scheduler_loop = partial(scheduler_loop, state)
    app.state = state

    api.install(app)
    return app


def _jobs_counts(state: HubState) -> dict[str, int]:
    """How many jobs are in each state. One table read, no cache.

    `total` is the sum rather than a separate `COUNT(*)`, so it cannot disagree with the
    parts if a status is ever added to the store's vocabulary without being added here.
    """
    return state.jobs.counts()


class SilentRouterServer(uvicorn.Server):
    """A `uvicorn.Server` that does not claim SIGTERM.

    `Server.serve()` is `with self.capture_signals():`, and the lane router is created inside
    the *main* server's lifespan -- so it installs its handler after the main one, wins the
    signal, exits, restores the previous handler and re-raises SIGTERM. The main server then
    closes :8080 and starts the drain, and the router that drain needs is already gone: every
    in-flight `/key` during shutdown becomes a `ConnectError`, which is the retry storm the
    log showed. The router is not the process; the signal belongs to the main server, and the
    lifespan stops this one explicitly after the lanes (see `_stop_lane_router`).
    """

    @contextlib.contextmanager
    def capture_signals(self):
        yield


def _start_lane_router(state: HubState):
    """Serve the lane router on the port the client's `config.toml` already names.

    Uvicorn in a task, in the same loop, because the router's whole job is one `httpx` call per
    request and a second event loop would buy nothing but a second source of shutdown ordering.
    The app is built from the pool so `/status` can ask the lanes which are ready rather than
    guessing from a port list.
    """
    from hub.wrapper_pool import router_port
    from hub.wrapper_router import LaneRouter, ReadinessView, create_router_app

    specs = state.supervisor.specs
    router = LaneRouter(
        [spec.port for spec in specs], host=state.settings.wrapper_host
    )

    #: What the router last decided, so the log states the rotation once per change instead of
    #: once per request. `None` forces the first report.
    reported: dict[str, object] = {"ports": None}

    #: One probe round at a time. The rip pool issues several calls per track concurrently, and
    #: without coalescing each of them pays its own gather over every lane. This is not a
    #: cache: a round that has finished is never reused, so a lane that logged out a moment ago
    #: is still observed on the next request -- the readiness `scheduler` and the banner read
    #: stays the one truth.
    inflight: dict[str, asyncio.Future | None] = {"probe": None}

    async def _probe_round() -> ReadinessView:
        # A lane whose account is logged in, which is the same gate `/status` reports on. A lane
        # that is up without a logged-in account answers `/key` with "missing music/dev token",
        # so it is **not** a routing candidate: sending a track there fails the download while
        # another lane could have served it. There is deliberately no "fall back to whatever is
        # running" -- that fallback is what sent traffic to an un-logged-in lane.
        # Probed concurrently: each one is an HTTP round-trip with its own timeout, and this
        # runs on the path of every routed request. Serially, n lanes meant n timeouts stacked
        # in the worst case -- and the router is what a rip waits on.
        verdicts = await asyncio.gather(
            *(observe_readiness(lane) for lane in state.supervisor.lanes)
        )
        ports: list[int] = []
        state_by_lane: list[str] = []
        states: dict[int, str] = {}
        for spec, verdict in zip(specs, verdicts, strict=True):
            state_by_lane.append(f"{spec.id}={verdict.kind}")
            states[spec.port] = verdict.kind
            if verdict.kind == "serving":
                ports.append(spec.port)
        if ports != reported["ports"]:
            reported["ports"] = list(ports)
            if ports:
                publish_log(
                    state,
                    "the lane router is serving on "
                    + ", ".join(f"{spec.id}:{spec.port}" for spec in specs if spec.port in ports)
                    + (" (not ready: " + ", ".join(state_by_lane) + ")" if len(ports) < len(specs) else ""),
                )
            else:
                publish_log(
                    state,
                    "the lane router has no lane that can serve a download ("
                    + ", ".join(state_by_lane)
                    + "), so requests are refused until one is logged in",
                )
        return ReadinessView(ports=ports, states=states)

    async def ready_ports() -> ReadinessView:
        pending = inflight["probe"]
        if pending is None or pending.done():
            pending = asyncio.ensure_future(_probe_round())
            inflight["probe"] = pending
        # Shielded: one caller's cancellation (a browser tab closing mid-request) must not
        # cancel the probe the other rips are waiting on.
        return await asyncio.shield(pending)

    app = create_router_app(router, ready_ports=ready_ports)
    config = uvicorn.Config(
        app,
        host=state.settings.wrapper_host,
        port=router_port(state.settings),
        log_config=None,
        access_log=False,
        lifespan="off",
    )
    server = SilentRouterServer(config)
    task = asyncio.create_task(server.serve())
    state.wrapper_router_task = task
    state.wrapper_router_client = router
    return server


async def _stop_lane_router(state: HubState) -> None:
    server = state.wrapper_router
    if server is not None:
        server.should_exit = True
    task = state.wrapper_router_task
    if task is not None:
        with contextlib.suppress(asyncio.CancelledError, Exception):
            await asyncio.wait_for(task, timeout=10)
    client = state.wrapper_router_client
    if client is not None:
        await client.close()


def main() -> None:
    """`python -m hub.app` -- read the environment and serve.

    One function, so that the deployment's entry point is this repository rather than a
    `uvicorn` invocation naming a factory: the lifespan and the settings have to be the same
    objects either way, and a `uvicorn hub.app:create_app --factory` line in a compose file
    is a place for them to stop being.

    **Single worker, and it is not a default that can be overridden by accident.**
    Everything the app owns lives on `app.state`, and `app.state` is the declared
    `hub.state.HubState`: the broker, the job store, the leaf registry, the scheduler
    and the session generation. Two workers would be two brokers (so a WebSocket
    subscriber would see only its own worker's events), two schedulers racing `claim_next`
    (which is atomic, so no double rip -- but two leaf registries, so a job could be claimed
    by a worker that never expanded it), and two session generations, so a logout on one
    would not revoke a session minted by the other.

    Long-lived connections and in-process state are the reason this is not a "just turn up
    the workers" situation, and it is worth stating here rather than leaving it as a comment
    in a compose file nobody reads.
    """
    settings = load_settings()
    uvicorn.run(
        create_app(settings),
        host=settings.bind,
        port=settings.port,
        log_level="info",
        workers=1,
        # A browser tab on /queue holds a WebSocket for as long as it is open. uvicorn waits
        # for connections before it runs the lifespan's shutdown, so without a ceiling a
        # forgotten tab is a `docker stop` that waits for a person. Fifteen seconds is far
        # longer than a request on loopback and short enough to be a stop, not a hang; the
        # downloads themselves are drained afterwards, inside the lifespan.
        timeout_graceful_shutdown=15,
    )


if __name__ == "__main__":  # pragma: no cover - the module's entry point
    main()
