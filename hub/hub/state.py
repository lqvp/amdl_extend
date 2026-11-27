"""The application's declared internal interface: `HubState`.

Before this file existed the interface lived as attributes dynamically attached to
`app.state` -- twenty-three of them, documented as prose across six modules, with a
typo surfacing as a runtime `AttributeError` on a rare path. The fields are the same,
the rules are the same, and `create_app` is still the only constructor; what changed is
that the interface is now *declared*, in one file, `slots=True` so the seam cannot grow
an undeclared attribute at all ("a walk that inspects nothing must not report success",
the same discipline `tests/test_ripper_host.py` applies to imports).

The write set is deliberately narrow and every writer is named where the field lives:
`create_app` constructs, the lifespan fills the two lifespan fields, `hub.app` owns the
scheduler fields, and `hub.api` owns the API-visible control fields. Queue pause is
process-local and blocks new claims without interrupting work already in flight. `hub/tests`
reaches the app only through `create_app`, so the radius of an
interface change is this file plus the one constructor.

The field docstrings carry the invariants that used to be prose beside the assignments
in `hub/app.py`; the *why* stories stay where the behaviour lives.
"""

from __future__ import annotations

import asyncio
from collections.abc import Awaitable, Callable
from dataclasses import dataclass, field
from pathlib import Path

from fastapi.templating import Jinja2Templates

from hub.api.jobs import ExpansionRegistry, LeafRegistry
from hub.auth import SessionStore
from hub.config import Settings
from hub.events import EventBroker, RecentLog
from hub.jobs import JobStore
from hub.library_cache import LibraryScanCache
from hub.ripper_host import RipperHost
from hub.wrapper_pool import WrapperPool
from hub.wrapper_supervisor import LoginChallenge, WrapperSupervisor


@dataclass(slots=True)
class HubState:
    """Everything the app owns, declared. Constructed only by `hub.app.create_app`."""

    # -- the wired singletons (constructed by create_app, never reassigned) ----
    settings: Settings
    """The resolved environment. Every path in it is absolute, because `RipperHost`
    holds the process working directory for its whole life."""

    sessions: SessionStore
    """The signed-cookie verifier. No server-side table; `generation` retires tokens."""

    broker: EventBroker
    """The in-process fan-out behind `/api/jobs/ws`. Not thread-safe, and it
    does not need to be: one event loop, one process."""

    jobs: JobStore
    """The queue. One SQLite connection, autocommit, `claim_next` atomic."""

    leaves: LeafRegistry
    """`job id -> Leaf` for the expansions this process made; a miss means a
    re-expansion, and a failed re-expansion fails the job naming the id."""

    expansions: ExpansionRegistry
    """`(parent url, codec, language) -> [Leaf]` for the same expansions, keyed by what
    produced them. `leaves` is per job id -- what the enqueue that created a row saw --
    while this is the one walk every job of that parent shares; the scheduler's
    `_leaf_for` reads this second, so a queue filled by a previous process does not
    re-walk the parent once per track."""

    ripper_config_path: Path
    """`<vendor root>/config.toml`, resolved absolute before `RipperHost` chdirs."""

    ripper: RipperHost
    """The seam. Built behind the injection point so a test's fake keeps its own
    behaviour; the real one carries the progress callback from construction."""

    supervisor: WrapperSupervisor | WrapperPool
    """The launcher's owner -- a `WrapperPool`, which with one lane wraps exactly one
    `WrapperSupervisor` and presents the same surface (hence the union: a test's double is
    allowed to be the smaller of the two). Its `status()` is uncached on purpose -- readiness
    is a fact to observe, never to hold."""

    templates: Jinja2Templates
    """One Jinja environment per app; a fresh one per request would re-compile."""

    library_cache: LibraryScanCache
    """The shared library scan. The walk is 153 s on the real library, so the page and
    `/api/status` read the last result and refresh it in the background; only a manual
    rescan (or the first boot) waits for it."""

    # -- the scheduler driving surface (bound by create_app right after build) --
    # Partials over `state` itself, so the binding is the one legal moment after
    # construction. Tests drive `run_one()`/`run_pool()` through these; the
    # signatures are the interface.
    jobs_counts: Callable[[], dict[str, int]] | None = None
    """Queue shape per status, one table read, no cache."""

    run_one: Callable[[], Awaitable[bool]] | None = None
    """Claim and run at most one job -- the step a test drives without a race."""

    run_pool: Callable[[], Awaitable[int]] | None = None
    """`rip_concurrency` workers until nothing claimable is left; how many ran."""

    scheduler_loop: Callable[[], Awaitable[None]] | None = None
    """The loop body, exposed so `autostart=False` callers can start it themselves."""

    # -- lifespan-owned ----------------------------------------------------------
    loop: asyncio.AbstractEventLoop | None = None
    """The running loop, captured when there is one; the progress callback hops to it."""

    scheduler: asyncio.Task | None = None
    """The loop task when `autostart`. `_drain` awaits it before any close."""

    stopping: asyncio.Event = field(default_factory=asyncio.Event)
    """Set on shutdown; every sleep wakes on it so `docker stop` is not a stall."""

    # -- operational state (named owners, listed in the module docstring) --------
    queue_paused: bool = False
    """When true, workers stop before their next claim; already-claimed rips finish."""

    progress_seen: dict[int, tuple[float | None, float]] = field(default_factory=dict)
    """`job id -> (last fraction written, monotonic time)` for the progress coalescing.

    The seam samples each rip at 10 Hz; writing and publishing every reading cost ~40
    autocommit UPDATEs and ~40 full-row WebSocket frames a second with four workers, for
    numbers a progress bar cannot resolve. `hub.scheduler._apply_progress` consults this and
    skips a redundant write; terminal marks delete their entry. It is process-local and
    disposable -- an empty table just means the next reading writes."""


    startup_error: str | None = None
    """The supervisor's verbatim start failure, kept until a start succeeds; the
    dashboard answers "not running" with it. Written by `hub.app` and `hub.api.wrapper`."""

    pending_2fa: dict[int, LoginChallenge] = field(default_factory=dict)
    """The outstanding 2FA challenge **per lane**, keyed by lane index.

    A dict rather than one slot because two lanes can have a login child waiting at once, and
    a single slot would let the second login silently overwrite the first -- after which the
    API reports a challenge id nobody can answer, and the first child times out with the user
    looking at a form that says it is waiting. Keyed by lane because that is the identity the
    caller has: the un-suffixed route owns lane 0 and refuses (409) rather than guessing when
    more than one lane has an entry, and the per-lane routes name their lane. Empty is
    "nothing is waiting", which is the 400 the un-suffixed route already answered. Written by
    `hub.api.wrapper` only."""

    current_job: int | None = None
    """The job the scheduler started last, non-`None` only for the duration of a rip;
    `None` between jobs is what makes a late progress reading harmless. Under a pool it is
    one rip of several, so it only routes a reading that names no track -- the seam's
    readings carry their `adam_id` and go through `ripping_adam_ids` instead."""

    wrapper_router: object | None = None
    """The lane router's `uvicorn.Server` when `AMD_WRAPPER_LANES` is above one, else `None`.

    `None` is the single-lane deployment, where no router exists and the lane has the port the
    client names. Kept here rather than in a module global so a second app in one process (the
    test suite builds many) cannot inherit a server it did not start."""

    wrapper_router_task: asyncio.Task | None = None
    """The serving task, so shutdown can wait for it rather than only asking it to stop."""

    wrapper_router_client: object | None = None
    """The router's own `httpx` client, closed last -- after the lanes have stopped."""

    cached_problem: str | None = None
    """The last readiness answer, and it is *never read as an answer* -- every claim
    follows a fresh probe. Exists so status callers skip a round-trip."""

    degraded_roots: tuple[str, ...] = ()
    """The last unreadable-root set, for once-per-change warnings only."""

    ripping_adam_ids: dict[str, int] = field(default_factory=dict)
    """The one in-flight table per process: adam_id -> job id. `adam_id`-only because
    that is the key upstream's task table answers on; two codecs, one rip. Also how a
    progress reading finds its row, since a track is in flight at most once."""

    session_generation: int = 0
    """Logout bumps it; bumping retires every token ever issued. Written by
    `hub.api` on logout only."""

    recent_log: RecentLog = field(default_factory=RecentLog)
    """The last log lines, numbered, for the snapshot a newly opened tab starts from.
    Written by `hub.api.jobs.publish_log` only."""
