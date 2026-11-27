"""The endpoint the client talks to, spread across lanes.

The client has exactly one URL. `WrapperClient` is a `creart` singleton built from
`<vendor>/config.toml`'s `[instance] url`, that URL is baked into the image at build time, and
the rip path reaches the client through `it(WrapperClient)` with no per-job override. So
"several wrappers" cannot mean "several URLs" -- it has to mean **one URL that is not a
wrapper**, which is this:

    client ──▶ router (AMD_WRAPPER_PORT) ──▶ lane 0 (port+0)
                                        ├──▶ lane 1 (port+1) …
                                        └──▶ lane n

**Why not round-robin.** A single track is served by several calls -- `/m3u8` for the manifest,
`/key` for the FairPlay key, `/lyrics`, `/webplayback`, sometimes `/license`. Upstream's
`wrapper-manager` learned the same lesson and keeps an affinity cache keyed by `adamId`
(`routing.go`), for the reason that matters here: the calls for one track describe one device's
view of it. Spreading them at random works most of the time and fails in a way that reads as
"decryption failed" -- the class of failure this repository treats as the worst kind. So a track
stays on the lane that served its first call, for as long as that lane remains usable.

**Why `regions` is a union and nothing else is added.** `regions` is what the client (and the
hub's readiness gate) reads to decide an account is logged in. `clientCount` and `ready` are
deliberately **not** added: those are the marks of `wrapper-manager`, and the client branches on
them to enable its own HTTP login. Here the hub owns login -- each lane is logged in through its
launcher's `--login` child -- so reporting a manager's shape would invite the client to try to
log in to something that is only a router.

**What a lane failure must not do.** One lane dying must not fail the request if another can
serve it, and must not be remembered as the answer for the track. Failures are retried across
the other ready lanes in a shuffled order, and the track's affinity is only recorded on success.
"""

from __future__ import annotations

import json
import random
import time
from collections.abc import Iterable, Mapping
from dataclasses import dataclass

import httpx

#: How long a track keeps its lane. Upstream uses thirty minutes (`routing.go`), which is
#: comfortably longer than a track's own fetch: the point is to cover the handful of calls for
#: one song, not to remember which device served it this morning.
AFFINITY_TTL_SECONDS = 30 * 60.0

#: Endpoints that carry an `adamId` and are therefore routable per track. Everything else is
#: answered by the router itself or refused.
ROUTED_PATHS = frozenset({"/m3u8", "/key", "/lyrics", "/webplayback", "/license"})

ENVELOPE_OK = '{"code":0,"msg":"SUCCESS","data":%s}'

#: The vendor client's own terminal marker. `src/wrapper.py::_retry_policy` retries every
#: `WrapperError` unless its message contains this substring (`_retry_unless_terminal`, and the
#: user-facing reason is at `src/wrapper.py:60-90`). A router refusal is delivered inside a
#: 200 envelope, so `wrapper.py` turns its `msg` into the `WrapperError` message -- which makes
#: the message string the **only** channel this protocol offers for "do not retry".
#:
#: Used narrowly, and only when every lane's observed state really is `no-account`: that state
#: needs a login and no amount of waiting will clear it. A `down`/`unreachable` lane is
#: transient (the supervisor restarts in 0.5 s), so its refusal stays retryable.
TERMINAL_MARKER = "no such account"


@dataclass(frozen=True, slots=True)
class ReadinessView:
    """What the app observed about every lane, for one routed request.

    `ports` is the serving subset the router may use; `states` keeps every lane's verdict
    (including the excluded ones) so a refusal can say *why* -- "lane0=down, lane1=no-account"
    is the sentence that turns a generic failure into an actionable one. A bare list is still
    accepted by `create_router_app` for the tests that only care about the set.
    """

    ports: list[int]
    states: Mapping[int, str]

    def refusal(self, path: str) -> str:
        """The sentence `LaneUnavailable` carries for this view.

        Only an all-`no-account` set is terminal for the vendor client. Everything else keeps
        the retryable wording, because a lane that is restarting will usually be back before
        the client's own first retry.
        """
        if not self.states:
            return f"no wrapper lane can serve {path}: none is ready"
        detail = ", ".join(f"{port}={kind}" for port, kind in self.states.items())
        if all(kind == "no-account" for kind in self.states.values()):
            return (
                f"no such account: no Apple account is logged in on any wrapper lane, so "
                f"{path} cannot be served. Log in on the queue page and the hub will resume "
                f"the job ({detail})."
            )
        return (
            f"no wrapper lane can serve {path}: no lane is ready ({detail}). The hub parks "
            f"the job and retries it when a lane can serve."
        )


class LaneRouter:
    """Picks a lane per request and forwards, verbatim, to it.

    Deliberately not an ASGI app in its own right: it holds the affinity table and the decision,
    and `create_router_app` gives that decision an HTTP face. That split is what lets the
    decision be tested without a socket.
    """

    def __init__(
        self,
        lanes: Iterable[int],
        *,
        host: str,
        timeout: float = 30.0,
    ) -> None:
        self._ports = list(lanes)
        self._host = host
        self._affinity: dict[str, tuple[int, float]] = {}
        self._client = httpx.AsyncClient(timeout=timeout, trust_env=False)

    def lane_ports(self) -> list[int]:
        return list(self._ports)

    def _forget_stale(self, now: float) -> None:
        for key, (_, expires) in list(self._affinity.items()):
            if expires <= now:
                del self._affinity[key]

    def _preferred(self, key: str, available: list[int], now: float) -> int | None:
        recorded = self._affinity.get(key)
        if recorded is None or recorded[1] <= now:
            return None
        port, _ = recorded
        return port if port in available else None

    def choose(self, key: str, available: list[int], *, now: float | None = None) -> list[int]:
        """Every lane to try, in order. Never empty when `available` is not.

        The affinity's lane first when it is still usable, then the rest in shuffled order --
        shuffled rather than sorted so that a fleet of equal lanes does not make lane 1 the
        default for everything the moment the affinity table is cold, and rather than
        round-robin so that the *order* carries no state that could drift from the table.
        """
        now = time.monotonic() if now is None else now
        self._forget_stale(now)
        preferred = self._preferred(key, available, now)
        rest = [port for port in available if port != preferred]
        random.shuffle(rest)
        return ([preferred] if preferred is not None else []) + rest

    def _reserve(self, key: str, available: list[int], now: float) -> int:
        """Pick this track's lane and remember it *before* the request is sent.

        `remember`-on-success is a race under concurrency, and the client issues the calls for
        one track together: `/m3u8`, `/lyrics` and `/key` can all be in flight at once. With
        only a success cache, two of those calls choose independently, land on different lanes,
        and the last success re-points the track -- the split the module's docstring calls the
        worst failure. Reserving at choice time makes the choice atomic in the event loop, so
        every call for one `adamId` sees the same lane.
        """
        preferred = self._preferred(key, available, now)
        if preferred is not None:
            return preferred
        first = self.choose(key, available, now=now)[0]
        self._affinity[key] = (first, now + AFFINITY_TTL_SECONDS)
        return first

    def remember(self, key: str, port: int, *, now: float | None = None) -> None:
        now = time.monotonic() if now is None else now
        self._affinity[key] = (port, now + AFFINITY_TTL_SECONDS)

    def forget(self, key: str) -> None:
        self._affinity.pop(key, None)

    async def forward(
        self,
        method: str,
        path: str,
        *,
        params: dict | None,
        body: bytes | None,
        key: str,
        available: list[int] | None = None,
        refusal: str | None = None,
    ) -> tuple[int, bytes, str]:
        """Try each lane in turn; return the first answer that is not a lane failure.

        The distinction that matters is **whose fault the failure is**, and the status code is
        the only evidence the router has:

        * a **4xx** is a verdict about the request -- the track does not exist, the parameter is
          wrong -- and asking a sibling would ask the same question again. Returned as-is.
        * a **5xx** is the lane failing to do its job: out of memory, its account logged out
          underneath it, its `/proc` wedged. The request may be perfectly good, so the next
          lane gets it. Treating 5xx as an answer was a real defect: a wedged lane answered
          `503` for every track whose affinity pointed at it, and the client reported a
          decryption failure rather than the router moving on.
        * a **transport error** (connection refused, timeout) is the same class as 5xx and is
          handled the same way.

        A track's affinity is recorded only on the answer that is actually returned, so a lane
        that failed never becomes a track's remembered lane.
        """
        # `available` is what can *serve*, not what exists: a lane that is up but has no
        # account answers every request with `code != 0`, and routing a track there turns a
        # healthy deployment into one that fails half its downloads. The caller passes the
        # readiness-filtered list; the configured set is only the fallback for a caller that
        # has no readiness view (a unit test).
        ports = list(available) if available is not None else self.lane_ports()
        if not ports:
            raise LaneUnavailable(
                refusal or f"no wrapper lane can serve {path}: none is ready"
            )
        # Reserved before the first await, so concurrent calls for one track agree.
        self._reserve(key, ports, time.monotonic())
        last_answer: tuple[int, bytes, str] | None = None
        last_error: Exception | None = None
        tried: set[int] = set()
        # `choose` is evaluated once, and `tried` is what stops a lane being asked twice: the
        # order it returns is a preference, not a queue that grows as lanes fail.
        for port in self.choose(key, ports):
            if port in tried:
                continue
            tried.add(port)
            try:
                response = await self._client.request(
                    method,
                    f"http://{self._host}:{port}{path}",
                    params=params,
                    content=body,
                )
            except httpx.HTTPError as exc:  # transport
                last_error = exc
                continue
            if response.status_code >= 500:
                # The lane could not serve, so the track tries a sibling. Kept as the last
                # error so a total failure names what actually went wrong.
                last_error = RuntimeError(
                    f"{port} answered {response.status_code} for {path}"
                )
                continue
            content_type = response.headers.get("content-type", "application/json")
            answer = (response.status_code, response.content, content_type)
            if 200 <= response.status_code < 300 and _envelope_failed(response.content):
                # A 2xx carrying `code != 0` is the lane *declining*: no account on it, its
                # tokens expired, its FairPlay lease wedged. `lite` reports every error inside
                # the envelope, so the status cannot tell that apart from a verdict about the
                # request -- a sibling attempt can: if every lane declines, the last answer is
                # returned and the client sees the catalogue's own refusal, which is what makes
                # this safe to try rather than a way to hide a real 404.
                #
                # Deliberately not applied to 4xx: that status is the lane saying the *request*
                # is wrong, and asking a sibling would ask the same question again.
                last_answer = answer
                continue
            self.remember(key, port)
            return answer
        # Nothing served, so the reservation made above is only a guess that was wrong.
        # Leaving it would pin the next attempt to a lane that has just failed.
        self.forget(key)
        if last_answer is not None:
            return last_answer
        raise LaneUnavailable(
            f"no wrapper lane could serve {path}: {last_error!r}" if last_error else
            f"no wrapper lane could serve {path}"
        )

    async def close(self) -> None:
        await self._client.aclose()


def _envelope_failed(content: bytes) -> bool:
    """Whether a 200 body is actually a refusal.

    `lite` and the client agree that `code == 0` is success and anything else is an error, and
    the transport status is always 200 for both. Anything unparseable is treated as failure so
    a broken lane is retried rather than returned.
    """
    try:
        payload = json.loads(content)
    except (ValueError, TypeError):
        return True
    if not isinstance(payload, dict):
        return True
    return payload.get("code", 0) != 0


class LaneUnavailable(RuntimeError):
    """Every lane that could have served the request failed to answer."""


def create_router_app(router: LaneRouter, *, ready_ports):
    """The HTTP face: `/status` aggregated here, routable paths forwarded, the rest refused.

    Returns a Starlette app so the hub can serve it with the uvicorn it already depends on,
    on its own port, without a second framework.
    """
    from starlette.applications import Starlette
    from starlette.requests import Request
    from starlette.responses import JSONResponse, Response
    from starlette.routing import Route

    async def _ready_view() -> ReadinessView:
        """Normalise the app's probe result.

        A `WrapperPool` deployment passes a `ReadinessView` because a refusal needs the
        excluded lanes' states to be actionable; the unit tests pass a bare list of ports,
        which still describes a valid "all serving" view.
        """
        value = await ready_ports()
        if isinstance(value, ReadinessView):
            return value
        ports = list(value)
        return ReadinessView(ports=ports, states={port: "serving" for port in ports})

    async def status(request: Request) -> Response:
        ports = (await _ready_view()).ports
        regions: list[str] = []
        answered = False
        for port in ports:
            try:
                response = await router._client.get(f"http://{router._host}:{port}/status")
                payload = response.json()
            except (httpx.HTTPError, ValueError):
                continue
            answered = True
            for region in (payload.get("data") or {}).get("regions") or ():
                if region not in regions:
                    regions.append(region)
        if not answered:
            # The client shows this as "cannot reach the wrapper", which is the truth: no lane
            # answered. Not a 200 with empty regions, which would read as "logged out".
            return JSONResponse({"code": -1, "msg": "no wrapper lane answered", "data": None})
        return Response(
            ENVELOPE_OK % _json({"regions": regions}),
            media_type="application/json",
        )

    async def routed(request: Request) -> Response:
        path = request.url.path
        params = dict(request.query_params)
        key = params.get("adamId")
        if request.method == "POST":
            body = await request.body()
            # `/license` carries its `adamId` in the body rather than the query, and the
            # affinity key has to be the same one the GETs use or the track is split.
            try:
                import json

                key = key or (json.loads(body).get("adamId") if body else None)
            except ValueError:
                pass
        else:
            body = None
        if not key:
            # No track identity means no lane can be chosen consistently, and guessing would
            # put two calls of one track on two devices. Refused loudly instead.
            return JSONResponse(
                {
                    "code": -1,
                    "msg": f"{path} needs an adamId so the same lane serves one track",
                    "data": None,
                }
            )
        try:
            # The ready lanes, per request: a lane can finish logging in, or lose its account,
            # at any moment, and a cached list would keep sending tracks to it either way.
            view = await _ready_view()
            status_code, content, content_type = await router.forward(
                request.method,
                path,
                params=params,
                body=body,
                key=str(key),
                available=view.ports,
                refusal=view.refusal(path),
            )
        except LaneUnavailable as exc:
            return JSONResponse({"code": -1, "msg": str(exc), "data": None})
        return Response(content, status_code=status_code, media_type=content_type)

    async def everything_else(request: Request) -> Response:
        # Not a 404: `lite` reports unknown paths inside a 200 envelope, and the client reads
        # 404 from `/login` as "this backend has no management API" -- which is true, and is
        # also not what an unknown path means here.
        return JSONResponse(
            {"code": -1, "msg": f"{request.url.path} is not served by the lane router",
             "data": None}
        )

    return Starlette(
        routes=[
            Route("/status", status, methods=["GET"]),
            *(
                Route(path, routed, methods=["GET", "POST"])
                for path in sorted(ROUTED_PATHS)
            ),
            Route("/{rest:path}", everything_else),
        ]
    )


def _json(payload: object) -> str:
    import json

    return json.dumps(payload, separators=(",", ":"))

