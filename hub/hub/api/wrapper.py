"""The wrapper's lifecycle, its Apple login, and the hub's own status.

Three rules in this file are load-bearing, and each of them exists because the alternative
produces a state the user cannot tell from a broken one.

**A successful login is followed by a restart.** The payload reads its token cache at process
start (`lite_main.cpp:614`), so a wrapper that was already serving when the account was
logged into keeps serving with the *old* -- or no -- account. Reporting success on the login
call alone therefore leaves a serving-but-unauthenticated wrapper: `regions` stays empty, every
download returns nothing, and the page says "logged in". So `_finish_login` restarts before
it answers, and only reports success once a restarted wrapper actually reports regions.

**`regions: []` is not ready, and it is not the same as "not running".** The supervisor says
so in two different sentences that ask two different things of the user -- "log in" and
"wait / look at the launcher's output" -- and the hub passes both through verbatim. What it
adds is `problem`, a machine-readable key with two values, so a template can pick the right
button without matching on English prose. `test_status_reports_the_two_unready_states_
differently` holds the distinction; `test_a_start_failure_keeps_the_supervisors_own_wording`
holds the wording.

**The 2FA window is 60 seconds, not five minutes.** `auth.cpp:83-88` polls `20 x sleep(3)`
and then exits, so a deadline longer than that offers the user a code nobody will read. The
deadline is applied here as well as in the supervisor because the supervisor's own
`twofa_ttl` is configurable and this is the value the *response* promises.

**A lane is addressed, never inferred.** With more than one lane there is more than one login
child and more than one challenge, so the un-suffixed routes keep meaning "lane 0" -- the
primary, the one a single-wrapper deployment has -- and the per-lane routes name their lane in
the URL. The one place that could be ambiguous is the un-suffixed `login/2fa` with several
challenges outstanding, and it refuses (409) rather than picking one: finishing an account the
caller did not name, while leaving the other child waiting for a code nobody will type, is
worse than an error. That branch cannot be reached with one lane, which is why it is an
addition rather than a change to what existing clients see. The lane listing reuses the status
contract's own words instead of inventing a second vocabulary for the same facts.
"""

from __future__ import annotations

import asyncio
import time

from fastapi import Request
from fastapi.responses import Response
from pydantic import BaseModel

from hub.api import fail, guarded
from hub.wrapper_supervisor import (
    LoginChallenge,
    Readiness,
    SupervisorError,
    observe_readiness,
)

router = guarded()

#: The payload's own poll loop, `20 x 3s`. Not the supervisor's configurable
#: `twofa_ttl` -- this is what the hub tells the user it will wait, and it must not promise
#: more than the child honours.
TWOFA_DEADLINE = 60.0

# The supervisor's two readiness messages, quoted. `classify_supervisor_failure` is a
# fallback, not the primary path: wherever the state can be *observed* it is, and these are
# only read for the state that cannot be re-probed. See that function for why.
NO_ACCOUNT_MARKER = "no account is logged in on the wrapper"
NOT_READY_MARKER = "did not become ready"

#: What the hub says when it can observe the state itself: the wrapper is up, `/status`
#: answers, and `regions` is empty. Written so that the two states cannot be confused by a
#: reader -- it says "nothing needs to be waited for", because that is the part the
#: supervisor's own wording is careful about and the part a user acts on.
NO_ACCOUNT_DETAIL = (
    "no account is logged in on the wrapper: it is up and answering /status, but regions is "
    "empty, so it cannot serve a download. Log in from this page; the wrapper itself is "
    "ready, so there is nothing to wait for."
)

NOT_RUNNING_DETAIL = (
    "no wrapper is running. Start it from this page; if it was started and stopped, the "
    "reason is in the log below."
)


def classify_supervisor_failure(message: str) -> str:
    """`"no-account"` or `"unavailable"`, from the supervisor's own wording.

    **A live probe is better and is used wherever it can be.** `_wrapper_state` asks the
    wrapper what is actually true, and that is the answer this function only approximates
    here. The case it exists for is a `start()` that *failed*: `_wait_ready` tears the child
    down before it raises, so by the time the hub sees the error there is nothing left to
    ask, and the message is the only evidence left in existence.

    Matching on the collaborator's prose is a real dependence and worth naming: if upstream
    rewrites either sentence, this returns `"unavailable"` for a no-account state -- which
    shows the *correct* message (the verbatim one is always what reaches the user) with a
    coarser key beside it. So the failure is "the button is the generic one", not "the user
    is told to wait". `test_a_start_failure_keeps_the_supervisors_own_wording` holds the
    wording itself, which is the half that matters.
    """
    if NO_ACCOUNT_MARKER in message:
        return "no-account"
    return "unavailable"


# --------------------------------------------------------------------------- #
# Lane plumbing
# --------------------------------------------------------------------------- #
def _lanes(state) -> list:
    """Every lane's supervisor; a bare supervisor is the degenerate one-lane case.

    Production is always a `WrapperPool` -- `create_app` builds one even for a single lane --
    and its `lanes` is the list. The other shape is a *test's* injected supervisor, and the
    un-suffixed routes have always spoken to it directly, so it is treated as lane 0 rather
    than as an app with no lanes: the alternative is a listing endpoint that raises on every
    fixture in the suite, and per-lane routes that cannot address the wrapper they exist to
    address.
    """
    lanes = getattr(state.supervisor, "lanes", None)
    return list(lanes) if lanes is not None else [state.supervisor]


def _lane(state, index: int):
    """The supervisor for `index`, or `None` when no such lane is configured.

    Range-checked here rather than trusted from the URL: an index past the configured count
    is a caller working from a stale deployment, and the answer has to be a 404 that says so
    rather than an `IndexError` rendered as a 500.
    """
    lanes = _lanes(state)
    if 0 <= index < len(lanes):
        return lanes[index]
    return None


def _ripping_index(state) -> int:
    """The lane the un-suffixed endpoints target -- `WrapperPool.ripping_lane`'s index.

    Derived from the pool's own answer rather than hardcoding `0`, so the aggregate status
    contract and the lane listing cannot disagree about *which* wrapper `/api/wrapper` is
    describing. The fallback is `0` because a bare supervisor is lane 0 by definition.
    """
    ripping = getattr(state.supervisor, "ripping_lane", None)
    if ripping is not None:
        for index, lane in enumerate(_lanes(state)):
            if lane is ripping:
                return index
    return 0


def _lane_port(state, index: int) -> int:
    """The port a lane is *configured* for; the bound port when there is no spec to read.

    Configured rather than bound because a lane entry exists so an operator can see the lanes
    *before* any of them is up, and `bound_port` is 0 until a start. The single-supervisor
    fallback has no `LaneSpec`, so its bound port is all the truth there is.
    """
    specs = getattr(state.supervisor, "specs", None)
    if specs is not None and index < len(specs):
        return specs[index].port
    return _lanes(state)[index].bound_port


def _lane_id(state, index: int) -> str:
    specs = getattr(state.supervisor, "specs", None)
    if specs is not None and index < len(specs):
        return specs[index].id
    return f"lane{index}"


async def _lane_readiness(state) -> list[Readiness]:
    """One verdict per lane, concurrently -- the pool's own observation when it has one.

    `WrapperPool.lane_readiness()` is the implementation and is used whenever it exists; a
    bare supervisor is probed with the same `observe_readiness`, so the two shapes share the
    readiness vocabulary instead of the fallback re-deriving what "ready" means.
    """
    read_all = getattr(state.supervisor, "lane_readiness", None)
    if read_all is not None:
        return list(await read_all())
    return [await observe_readiness(lane) for lane in _lanes(state)]


# --------------------------------------------------------------------------- #
# Wrapper state
# --------------------------------------------------------------------------- #
def _wrapper_payload(
    supervisor,
    readiness: Readiness,
    *,
    startup_error: str | None = None,
    port: int | None = None,
) -> dict:
    """One wrapper's state, in the single vocabulary the status contract is written in.

    Factored out of `wrapper_state` so that a *lane* is described by the same code as the
    deployment: `/api/wrapper/lanes` is not a second set of words for `running`/`regions`/
    `problem`, it is the same sentence asked of one lane. `readiness` is passed in rather than
    probed here because the lane listing probes every lane at once, and a function that
    probed would either serialise them or probe twice.

    `port` is the one field that differs between the two audiences: the status contract
    reports `bound_port` (what the process actually holds, 0 before a start), while a lane
    entry reports the configured port, which is the only useful answer for a lane that is not
    up yet. Everything else is identical by construction.
    """
    running = bool(supervisor.running)
    regions = list(readiness.regions)
    problem: str | None = None
    detail: str | None = None
    failure = getattr(supervisor, "failure", None)
    failure_detail = getattr(supervisor, "failure_detail", "")

    if running:
        if readiness.kind == "no-account":
            # The distinct state: serving, healthy, and unable to serve a download
            # because no account is on it. `NOT_READY_MARKER` is deliberately absent
            # from `detail` so that the two messages cannot be read as one.
            problem = "no-account"
            detail = NO_ACCOUNT_DETAIL
        elif readiness.kind in {"unreachable", "fatal"}:
            # "Cannot be asked", and the probe's own error is all that may honestly
            # be said about the wrapper. A `fatal` observation is stronger: the lane said
            # something Apple-side that makes it unserviceable even though it is still
            # answering, and that sentence is the one to show.
            problem = "unavailable"
            detail = failure_detail or readiness.detail
    else:
        # A `start()` that failed is the one case where nothing can be probed, and the
        # message it left behind is the only evidence there is. It is classified rather than
        # collapsed, because "the wrapper is not running because nobody has logged in" and
        # "the wrapper is not running because it did not start" need different buttons --
        # and the first is the state every fresh install is in. A retained fatal reason is
        # *more* specific than either, and outranks both.
        detail = failure_detail or startup_error or NOT_RUNNING_DETAIL
        if failure_detail:
            problem = "unavailable"
        elif startup_error:
            problem = classify_supervisor_failure(detail)
        else:
            problem = "unavailable"

    return {
        "running": running,
        "adopted": bool(supervisor.adopted),
        "pid": supervisor.pid,
        "port": supervisor.bound_port if port is None else port,
        "regions": regions,
        "ready": problem is None,
        "problem": problem,
        "reason": failure.kind if failure is not None else None,
        "device_id": getattr(supervisor, "device_id", None),
        "detail": detail,
    }


def _lane_entry(state, index: int, lane, readiness: Readiness) -> dict:
    """One lane, as `/api/wrapper/lanes` lists it and as a lane action reports it.

    The same object `/api/status` calls `wrapper`, plus the lane's identity. `detail` is
    therefore `None` exactly when the lane is serving, and `problem` stays the status
    contract's key -- `"no-account"` / `"unavailable"` -- rather than the raw `Readiness.kind`
    (`"down"` and `"unreachable"` are facts for the hub's own gate; this contract has always
    folded them into one "unavailable" the page can act on).
    """
    return {
        "id": _lane_id(state, index),
        "index": index,
        **_wrapper_payload(lane, readiness, port=_lane_port(state, index)),
    }


async def wrapper_state(state) -> dict:
    """What the wrapper is doing, as the UI needs it.

    Every field is a fact about the wrapper rather than about this hub's opinion of it:
    `running` is the supervisor's own, `regions` is the payload's, and `detail` is either a
    message this module wrote (for the state it observed) or the supervisor's, unchanged.

    With several lanes this is the **aggregate** -- one object, as it has always been -- and
    `WrapperPool` is what makes it one: `running` is "any lane can serve" and `regions` is the
    union. The per-lane facts are `/api/wrapper/lanes`' job, not this shape's.
    """
    return _wrapper_payload(
        state.supervisor,
        await observe_readiness(state.supervisor),
        startup_error=state.startup_error,
    )


# --------------------------------------------------------------------------- #
# Lifecycle
# --------------------------------------------------------------------------- #
async def _start(state) -> Response:
    """Start the wrapper, or report the supervisor's own reason for not being able to.

    `state.startup_error` is kept so that a later `/api/status` can still explain a wrapper
    that is not running: without it, a failed start becomes "not running" with no reason
    the moment the request returns, which is the state the user has to debug from.
    """
    try:
        await state.supervisor.start()
    except SupervisorError as exc:
        state.startup_error = str(exc)
        return fail(502, str(exc), problem=classify_supervisor_failure(str(exc)))
    state.startup_error = None
    return await wrapper_state(state)


@router.post("/api/wrapper/start")
async def start(request: Request) -> Response:
    return await _start(request.app.state)


@router.post("/api/wrapper/stop")
async def stop(request: Request) -> dict:
    state = request.app.state
    await state.supervisor.stop()
    state.startup_error = None
    return await wrapper_state(state)


@router.post("/api/wrapper/restart")
async def restart(request: Request) -> Response:
    state = request.app.state
    await state.supervisor.stop()
    return await _start(state)


# --------------------------------------------------------------------------- #
# Apple login
# --------------------------------------------------------------------------- #
class _LoginBody(BaseModel):
    """Every field optional, so a missing one is a wrong password rather than a 422.

    A 422 would say "field required" where a 401 says "that did not work", and the second is
    both true and the only answer this route is allowed to give.
    """

    username: str = ""
    password: str = ""


class _TwoFaBody(BaseModel):
    challenge_id: str = ""
    code: str = ""


@router.post("/api/wrapper/login")
async def login(request: Request, body: _LoginBody | None = None) -> Response:
    """Start an Apple login on lane 0, and answer with a challenge or a finished restart.

    Two shapes of success, because upstream has two. `WrapperSupervisor.login` runs the
    launcher's login mode and returns once the child *asks for a 2FA code*; an account that
    needs none never gets that far, and the supervisor reports it as an error whose own text
    says "if this account needs no 2FA the login is done". So a raised `SupervisorError`
    here is not necessarily a failure, and the only honest way to tell is to restart the
    wrapper and look at `regions` -- which is what `_finish_login` does, for both paths.

    Lane 0 is the target because that is what this URL has always meant. A second lane's
    account is logged in through `/api/wrapper/lanes/1/login`, which is the route that names
    it.
    """
    state = request.app.state
    payload = body or _LoginBody()
    return await _login_on(state, 0, payload.username, payload.password)


async def _login_on(state, lane: int, username: str, password: str) -> Response:
    """Start a login in one lane's launcher, and answer with its challenge or its outcome.

    The lane's supervisor is called directly rather than through `WrapperPool.login(lane=...)`
    -- the pool method is exactly this delegation -- so the single-supervisor shape (a test's
    injected fake, and the one-wrapper deployment this API was written against) needs no
    `lane=` keyword it does not accept, and the two shapes cannot drift apart.
    """
    try:
        challenge = await _lanes(state)[lane].login(username, password)
    except SupervisorError as exc:
        # Kept, not raised: if the account needed no 2FA this is a success the supervisor
        # has no return value for, and the restart decides.
        return await _finish_login(state, lane=lane, login_error=exc)

    state.pending_2fa[lane] = challenge
    return {
        "challenge_id": challenge.id,
        "expires_at": challenge.expires_at,
        "expires_in": max(0.0, round(challenge.expires_at - time.time())),
    }


@router.post("/api/wrapper/login/2fa")
async def submit_2fa(request: Request, body: _TwoFaBody | None = None) -> Response:
    """Hand the code to the waiting child, then restart and only then report.

    The challenge id comes from this process's own memory of the outstanding login rather
    than from the request. Accepting a caller-supplied id would be accepting a second way of
    naming it for no gain; the wire shape's `{code}` is therefore enough.

    **It will not guess which lane.** With one lane there is exactly one challenge that can
    be live, and this is the route the page uses. With several lanes there can be one
    outstanding per lane, and a route that picked one would finish an account the caller did
    not name while leaving the other child waiting for a code nobody will type. So when more
    than one lane has an entry this answers 409 and names the per-lane route instead. That
    branch is unreachable in a one-lane deployment, which is why it is an addition rather
    than a change to the answer every existing client gets.
    """
    state = request.app.state
    payload = body or _TwoFaBody()
    outstanding = state.pending_2fa
    if not outstanding:
        return fail(
            400,
            "there is no 2FA code waiting for one. Start the login again: either the "
            "previous attempt was superseded, or that account needs no code at all.",
            problem="no-challenge",
        )
    if len(outstanding) > 1:
        waiting = sorted(outstanding)
        named = ", ".join(f"lane {index}" for index in waiting)
        return fail(
            409,
            f"{len(waiting)} lanes have a 2FA code waiting ({named}), so this route will not "
            f"choose one for you. Submit the code to the lane whose login asked for it with "
            f"POST /api/wrapper/lanes/{{index}}/login/2fa.",
            problem="ambiguous-lane",
            lanes=waiting,
        )
    lane, challenge = next(iter(outstanding.items()))
    if not payload.code.strip():
        return fail(400, "the 2FA code is empty, so there is nothing to hand the wrapper.")

    return await _submit_code(state, lane, challenge, payload.code.strip())


async def _submit_code(
    state, lane: int, challenge: LoginChallenge, code: str
) -> Response:
    """Hand one lane's code to its login child, inside the child's own deadline.

    Bounded, because the child is not: `auth.cpp` polls for 60 s and then `exit(1)`s. A hung
    `submit_2fa` past that point would leave the hub holding a challenge the wrapper will
    never read, and the user retyping a code that cannot arrive. The entry is dropped on both
    failure paths, so a second attempt is refused as "no challenge" rather than being written
    to a file no child is reading.
    """
    try:
        await asyncio.wait_for(
            _lanes(state)[lane].submit_2fa(challenge.id, code), timeout=TWOFA_DEADLINE
        )
    except TimeoutError:
        state.pending_2fa.pop(lane, None)
        return fail(
            400,
            f"the wrapper was still not reading the code after {TWOFA_DEADLINE:.0f}s, which "
            f"is the window it polls for (`20 x 3s`) before giving up. Log in again to get "
            f"a fresh code.",
            problem="expired",
        )
    except SupervisorError as exc:
        state.pending_2fa.pop(lane, None)
        return fail(400, str(exc), problem="rejected")

    state.pending_2fa.pop(lane, None)
    return await _finish_login(state, lane=lane, login_error=None)


async def _finish_login(state, *, lane: int, login_error) -> Response:
    """Restart one lane's wrapper, resume what was waiting, and report what is true.

    The order is the whole point of this function. `stop()` then `start()`, because the
    payload reads its token cache at start-up; then `resume_waiting()`, because a token
    expiry parks
    jobs in `waiting` rather than failing them and they should run as soon as there is an
    account; and only then an answer, so that "logged in" always means a wrapper that can
    serve a download.

    **Only the addressed lane is restarted.** A lane's account is its own -- the token cache
    lives in its base directory -- so restarting a sibling would interrupt a download on a
    lane whose account never changed. With one lane (and with the single injected supervisor
    the suite uses) this is the same two calls it always was.

    A failed restart is a failure of the *login*, not a footnote to it: the account is on
    disk and the wrapper that would use it is not up, and the user has to know that.
    """
    target = _lanes(state)[lane]
    try:
        await target.stop()
        await target.start()
    except SupervisorError as exc:
        # `state.startup_error` is the *deployment's* start failure -- what `/api/status`
        # explains a not-running wrapper with -- so only the primary lane writes it. A
        # sibling's failure recorded there would be shown as the primary's, and the caller
        # already has the verbatim message in this response.
        if lane == _ripping_index(state):
            state.startup_error = str(exc)
        return fail(
            502,
            str(exc),
            problem=classify_supervisor_failure(str(exc)),
            login_error=None if login_error is None else str(login_error),
        )

    if lane == _ripping_index(state):
        state.startup_error = None
    resumed = state.jobs.resume_waiting()
    current = _wrapper_payload(target, await observe_readiness(target))
    if current["problem"] is not None:
        return fail(
            502,
            current["detail"],
            problem=current["problem"],
            login_error=None if login_error is None else str(login_error),
        )
    return {"ok": True, "wrapper": current, "resumed": resumed}


# --------------------------------------------------------------------------- #
# Status
# --------------------------------------------------------------------------- #
@router.get("/api/status")
async def status(request: Request) -> dict:
    """The wrapper, the library's reachability, and the queue's shape.

    Three sources, none of them cached, and the reason is a deliberate rule: the library
    on disk is the only source of truth, so a drive that was unplugged a second ago has
    to show up here rather than in a cache's opinion of a minute ago.
    """
    from hub.api import _library_summary

    state = request.app.state
    return {
        "wrapper": await wrapper_state(state),
        "library": await _library_summary(state),
        "queue": state.jobs_counts(),
        "queue_paused": state.queue_paused,
        # The scheduler's live shape: who is mid-rip right now against the configured
        # ceiling. Uncached for the same reason as the library -- `2/4 ripping` read from
        # a cache is the number that misleads while a drive is actually moving.
        "pool": {
            "ripping": len(state.ripping_adam_ids),
            "limit": max(1, state.settings.rip_concurrency),
        },
        "dedup_artist_scope": state.settings.dedup_artist_scope,
    }


# --------------------------------------------------------------------------- #
# Lanes
# --------------------------------------------------------------------------- #
@router.get("/api/wrapper/lanes")
async def lanes(request: Request) -> dict:
    """Every lane, and which one the un-suffixed routes drive.

    `ripping` is not a second setting: it is `WrapperPool.ripping_lane`'s index -- the lane
    `/api/wrapper` (singular) talks to. It is in the payload because a page has to name
    *which* wrapper the card above the list describes once there are several, and "the first
    one" is a fact the API knows and the browser would otherwise hardcode.

    One entry per lane, probed live. `observe_readiness` is the same call `/api/status` makes,
    for the same reason: readiness is never cached, so a lane that died a second ago must not
    be listed as ready because an earlier answer said so. Concurrently, because a lane's probe
    is an HTTP round-trip and N of those in series is N times the page's latency.
    """
    state = request.app.state
    configured = _lanes(state)
    verdicts = await _lane_readiness(state)
    return {
        "ripping": _ripping_index(state),
        "lanes": [
            _lane_entry(state, index, lane, verdict)
            for index, (lane, verdict) in enumerate(zip(configured, verdicts, strict=True))
        ],
    }


async def _lane_state(state, index: int) -> dict:
    """The lane entry for `index`, re-observed -- every lane action's success answer.

    An action's answer is deliberately the same object the listing produces: the caller asked
    for lane 1 to restart and gets lane 1's *current* state, which is what it would have had
    to request `/api/wrapper/lanes` for otherwise. Re-observed rather than reused, because
    "what the start just did" is exactly the fact that must not come from a cache.
    """
    lane = _lanes(state)[index]
    return _lane_entry(state, index, lane, await observe_readiness(lane))


def _no_such_lane(state, index: int) -> Response:
    """A 404 that says how many lanes there are.

    Not a 500 and not a silent first-lane: an index past the configured count is a caller
    working from a stale deployment or a hand-written request, and both need to be told the
    lane they named does not exist rather than being answered by a different device.
    """
    count = len(_lanes(state))
    return fail(
        404,
        f"there is no lane {index}: this hub is configured with {count} lane(s), "
        f"numbered 0 to {count - 1}. GET /api/wrapper/lanes lists them.",
        problem="no-such-lane",
    )


@router.post("/api/wrapper/lanes/{index}/start")
async def lane_start(request: Request, index: int) -> Response:
    """Start one lane, and only that lane.

    The un-suffixed `start` is the pool's -- every lane at once -- because "start the
    wrapper" on the dashboard means "bring my backend back". This one is for the operator
    whose lane 1 died while lane 0 is mid-download: stopping the pool to bring one lane back
    would interrupt a rip that has nothing wrong with it.
    """
    state = request.app.state
    lane = _lane(state, index)
    if lane is None:
        return _no_such_lane(state, index)
    try:
        await lane.start()
    except SupervisorError as exc:
        # Deliberately *not* written to `state.startup_error`: that field is the deployment's
        # own start failure, and it is what `/api/status` explains a not-running wrapper
        # with. A sibling's failure recorded there would be shown as the primary's -- the
        # misattribution every per-lane route exists to avoid -- and the caller already has
        # this verbatim message.
        return fail(502, str(exc), problem=classify_supervisor_failure(str(exc)))
    return await _lane_state(state, index)


@router.post("/api/wrapper/lanes/{index}/stop")
async def lane_stop(request: Request, index: int) -> Response:
    """Stop one lane. The other lanes keep serving, which is the whole point of a pool."""
    state = request.app.state
    lane = _lane(state, index)
    if lane is None:
        return _no_such_lane(state, index)
    await lane.stop()
    return await _lane_state(state, index)


@router.post("/api/wrapper/lanes/{index}/restart")
async def lane_restart(request: Request, index: int) -> Response:
    """Stop and start one lane -- the un-suffixed `restart`'s rule applied to one lane.

    `stop()` then `start()` rather than the pool's `restart(lane=...)`, because that method
    is this same pair and spelling it out lets the single-supervisor shape (which has no
    `lane=` keyword) run the identical two calls instead of a branch.
    """
    state = request.app.state
    lane = _lane(state, index)
    if lane is None:
        return _no_such_lane(state, index)
    await lane.stop()
    try:
        await lane.start()
    except SupervisorError as exc:
        return fail(502, str(exc), problem=classify_supervisor_failure(str(exc)))
    return await _lane_state(state, index)


@router.post("/api/wrapper/lanes/{index}/login")
async def lane_login(
    request: Request, index: int, body: _LoginBody | None = None
) -> Response:
    """Start an Apple login in one lane, and answer with its challenge or its outcome.

    Same shape and same rules as the un-suffixed route (`_login_on` is the one
    implementation); the difference is that this one says *which* lane, so two accounts can
    be halfway through their 2FA at the same time. The credentials go to that lane's
    launcher only, and the answer never echoes them -- the supervisor's own log scrub is
    what makes the second half true for the log.
    """
    state = request.app.state
    if _lane(state, index) is None:
        return _no_such_lane(state, index)
    payload = body or _LoginBody()
    return await _login_on(state, index, payload.username, payload.password)


@router.post("/api/wrapper/lanes/{index}/login/2fa")
async def lane_submit_2fa(
    request: Request, index: int, body: _TwoFaBody | None = None
) -> Response:
    """Hand one lane's code to the child that asked for it.

    The lane is in the URL and the challenge comes from that lane's entry, so there is
    nothing to disambiguate -- which is why this is the answer the 409 on the un-suffixed
    route points at. Answering a challenge that belongs to another lane is impossible by
    construction: the entry is looked up by the index the caller named.
    """
    state = request.app.state
    if _lane(state, index) is None:
        return _no_such_lane(state, index)
    payload = body or _TwoFaBody()
    challenge = state.pending_2fa.get(index)
    if challenge is None:
        return fail(
            400,
            f"there is no 2FA code waiting for lane {index}. Start the login again: either "
            f"the previous attempt was superseded, or that account needs no code at all.",
            problem="no-challenge",
        )
    if not payload.code.strip():
        return fail(400, "the 2FA code is empty, so there is nothing to hand the wrapper.")

    return await _submit_code(state, index, challenge, payload.code.strip())
