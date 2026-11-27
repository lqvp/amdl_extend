"""Tests for `hub.wrapper_router`.

The router exists because the client has exactly one URL and one process-wide HTTP client,
so "several wrappers" has to mean "one URL that is not a wrapper". The two failures that
motivates are both silent and expensive, and each test below is aimed at one of them:

* a track's `/m3u8`, `/key` and `/lyrics` landing on **different** lanes -- every call is
  valid on its own, so nothing errors; the client reports it as a decryption failure;
* a dead lane answering (or refusing) the request instead of the request moving to a live
  lane -- a 500 the client retries forever, or a wrong answer it believes.

No test opens a socket. `LaneRouter` holds the decision and takes its HTTP client from
`_client`, while `create_router_app` gives that decision an ASGI face, so a stub that records
which ports were asked is enough to say what the router actually did.
"""

from __future__ import annotations

import asyncio
from pathlib import Path

import httpx
import pytest

from hub import wrapper_router
from hub.wrapper_router import (
    AFFINITY_TTL_SECONDS,
    LaneRouter,
    LaneUnavailable,
    create_router_app,
)

# One track's calls all carry this, which is exactly why it is the affinity key.
TRACK = "1440826309"
LANE_A, LANE_B, LANE_C = 12340, 12341, 12342
ALL_LANES = (LANE_A, LANE_B, LANE_C)
HOST = "127.0.0.1"
JSON = "application/json"
OK_BODY = b'{"code":0,"msg":"SUCCESS","data":{}}'


def _router(lanes: tuple[int, ...] = ALL_LANES) -> LaneRouter:
    """A router over `lanes`. Callers replace `_client` whenever a request must happen."""
    return LaneRouter(lanes, host=HOST, timeout=5.0)


def _port_of(url: str) -> int:
    """The lane a URL was aimed at, e.g. `...:12341/m3u8` -> 12341."""
    return int(url.rsplit(":", 1)[1].split("/", 1)[0])


class _ForwardClient:
    """The router's one `httpx.AsyncClient`, replaced by a table of answers per lane port.

    It models precisely the distinction `forward` branches on: an exception is a lane that
    could not answer at all (transport), an `httpx.Response` is a lane that answered --
    including with a 4xx. `asked` records the order, because "moved on" and "asked a sibling
    anyway" differ only in that list.
    """

    def __init__(self, answers: dict[int, BaseException | httpx.Response]) -> None:
        self._answers = dict(answers)
        self.asked: list[int] = []

    async def request(self, method, url, *, params=None, content=None):
        port = _port_of(url)
        self.asked.append(port)
        answer = self._answers[port]
        if isinstance(answer, BaseException):
            raise answer
        return answer


class _StatusClient:
    """Answers `/status` from a table: a dict is a JSON body, an exception is a failure.

    A port missing from the table raises `ConnectError`, which is the ordinary shape of a
    lane that is not listening yet -- the case `/status` has to survive without turning into
    "no account".
    """

    def __init__(self, answers: dict[int, object]) -> None:
        self._answers = dict(answers)
        self.asked: list[int] = []

    async def get(self, url):
        port = _port_of(url)
        self.asked.append(port)
        answer = self._answers.get(port, httpx.ConnectError("connection refused"))
        if isinstance(answer, BaseException):
            raise answer
        return httpx.Response(200, json=answer)


async def _call(app, path: str, *, method: str = "GET", json_body=None):
    """One request against the ASGI app. `ASGITransport` calls it in-process."""
    transport = httpx.ASGITransport(app=app)
    kwargs = {} if json_body is None else {"json": json_body}
    async with httpx.AsyncClient(transport=transport, base_url="http://router") as client:
        return await client.request(method, path, **kwargs)


@pytest.fixture
def unshuffled(monkeypatch):
    """`choose`'s shuffle turned off, so an assertion about *order* is about the affinity.

    `choose` shuffles the non-preferred lanes on purpose (a fleet of equal lanes must not
    make one port the default). A test that says "the remembered lane is not first" would
    then pass by luck one run in n, so the shuffle is removed here and only the affinity
    decides the order.
    """
    monkeypatch.setattr(wrapper_router.random, "shuffle", lambda ports: None)


# -- choose: the affinity ---------------------------------------------------


def test_choose_puts_the_remembered_lane_first(unshuffled):
    """The trap: without the affinity, one track's `/m3u8`, `/key` and `/lyrics` land on
    different lanes. Each call succeeds, so the only symptom is a decryption failure that
    looks like the payload's fault rather than the router's.
    """
    router = _router()
    router.remember(TRACK, LANE_C, now=100.0)

    order = router.choose(TRACK, list(ALL_LANES), now=101.0)

    assert order[0] == LANE_C
    # Still every lane exactly once: `forward` walks this list on a failure.
    assert order == [LANE_C, LANE_A, LANE_B]


def test_choose_never_returns_a_port_outside_available(unshuffled):
    """The trap: a remembered port handed back after its lane has gone. `forward` would then
    aim every retry of a track at a dead port, and the request could never be served even
    though a live lane was named in `available`.
    """
    router = _router()
    router.remember(TRACK, LANE_C, now=100.0)

    for available in ([LANE_A], [LANE_A, LANE_B], [LANE_B, LANE_C]):
        chosen = router.choose(TRACK, list(available), now=101.0)
        assert set(chosen) <= set(available)


def test_the_affinity_expires_at_the_ttl(unshuffled):
    """The trap: an affinity that never expires pins a track to a lane chosen long ago.

    Lanes restart and ports get reused, so a reader that ignores the expiry can serve one
    track from two different devices -- the same split the affinity exists to prevent. The
    entry has to be *dropped*, not only skipped: `choose` runs once per request against a
    table keyed by track, so a stale entry left behind is a table that only ever grows.
    `now` is injected rather than slept through, so the boundary is exact and the test is
    instant.
    """
    router = _router()
    router.remember(TRACK, LANE_C, now=100.0)

    just_inside = router.choose(TRACK, list(ALL_LANES), now=100.0 + AFFINITY_TTL_SECONDS - 0.001)
    assert just_inside[0] == LANE_C, "the affinity was dropped before its own TTL"
    assert TRACK in router._affinity

    at_the_ttl = router.choose(TRACK, list(ALL_LANES), now=100.0 + AFFINITY_TTL_SECONDS)
    assert at_the_ttl == [LANE_A, LANE_B, LANE_C], (
        "a lane remembered at the start of the TTL window is still preferred when the TTL "
        "has run out"
    )
    assert TRACK not in router._affinity, "the expired affinity was kept in the table"


def test_a_lane_that_disappeared_is_not_chosen_again(unshuffled):
    """The trap: a track remembered on a lane the pool no longer exposes. Returning it (or
    raising instead of falling back) makes that track unservable for the whole TTL, even
    though `available` names lanes that are running.
    """
    router = _router()
    router.remember(TRACK, LANE_C, now=100.0)

    order = router.choose(TRACK, [LANE_A, LANE_B], now=101.0)

    assert order == [LANE_A, LANE_B]


def test_choose_lists_every_available_lane_exactly_once(unshuffled):
    """The trap: an omission is a live lane `forward` can never reach when the first ones
    fail, and a duplicate is a dead lane retried in the same request. `forward` iterates
    this list once, so the list *is* the set of chances a request gets.
    """
    router = _router()
    router.remember(TRACK, LANE_B, now=100.0)

    for available in ([LANE_A], [LANE_B], [LANE_C], [LANE_A, LANE_B],
                      [LANE_B, LANE_C], [LANE_C, LANE_A], list(ALL_LANES)):
        order = router.choose(TRACK, list(available), now=101.0)
        assert sorted(order) == sorted(available)
        assert len(order) == len(set(order)) == len(available)


# -- forward: a dead lane must be invisible ---------------------------------


async def test_forward_moves_on_after_a_transport_error(unshuffled):
    """The trap: a lane that has died making the request fail. The client has one URL and no
    idea there are others, so a request that a sibling could serve arrives as an error.
    Only a transport failure may move on -- nothing was answered.
    """
    router = _router((LANE_A, LANE_B))
    client = _ForwardClient(
        {
            LANE_A: httpx.ConnectError("connection refused"),
            LANE_B: httpx.Response(200, content=OK_BODY, headers={"content-type": JSON}),
        }
    )
    router._client = client

    answer = await router.forward(
        "GET", "/m3u8", params={"adamId": TRACK}, body=None, key=TRACK
    )

    assert answer == (200, OK_BODY, JSON)
    assert client.asked == [LANE_A, LANE_B]


async def test_a_lane_that_answers_5xx_is_retried_not_returned(unshuffled):
    """The trap: treating 5xx like 4xx. Both are "not 2xx", and only one of them is about the
    request.

    A lane that answers `503` is a lane failing at its job -- its account logged out underneath
    it, its `/proc` wedged, its memory gone -- and the request may be perfectly good. Returning
    that answer hands the client a decryption error for a track another lane could have served.
    This was a real defect, found by running the router against a deliberately dead lane rather
    than by reading it: the smoke test printed `503` where a live lane's `200` was expected.
    """
    router = _router((LANE_A, LANE_B))
    client = _ForwardClient(
        {
            LANE_A: httpx.Response(503, content=b'{"boom":true}', headers={"content-type": JSON}),
            LANE_B: httpx.Response(200, content=OK_BODY, headers={"content-type": JSON}),
        }
    )
    router._client = client

    status, content, content_type = await router.forward(
        "GET", "/m3u8", params={"adamId": TRACK}, body=None, key=TRACK
    )

    assert (status, content, content_type) == (200, OK_BODY, JSON)
    # And the failing lane is not remembered: the next call for this track must not go back to
    # it, or every track that met the wedged lane would pay the retry for its whole TTL.
    assert router.choose(TRACK, [LANE_A, LANE_B])[0] == LANE_B


async def test_forward_does_not_move_on_for_a_non_2xx_answer(unshuffled):
    """The trap: treating a 4xx as a lane failure. A 4xx is a verdict about the *request*
    (a track missing from the account's storefront, a bad argument), so asking a sibling
    spends another device's call to get the same refusal -- and hands back whichever lane
    answered first as if the verdict were the lane's.
    """
    router = _router((LANE_A, LANE_B))
    refusal = httpx.Response(
        400, json={"code": -1, "msg": "no such track"}, headers={"content-type": JSON}
    )
    client = _ForwardClient(
        {
            LANE_A: refusal,
            LANE_B: httpx.Response(200, content=OK_BODY, headers={"content-type": JSON}),
        }
    )
    router._client = client

    status, content, content_type = await router.forward(
        "GET", "/m3u8", params={"adamId": TRACK}, body=None, key=TRACK
    )

    assert (status, content_type) == (400, JSON)
    assert b"no such track" in content
    assert client.asked == [LANE_A], "a 4xx was retried on a sibling lane"


async def test_forward_remembers_the_lane_that_answered(unshuffled):
    """The trap: recording the affinity for the lane that *failed* first. The track would
    spend its whole TTL paying the full retry of a dead lane before reaching the one that
    can serve it -- and with several dead lanes, on every single call.
    """
    router = _router((LANE_A, LANE_B))
    router._client = _ForwardClient(
        {
            LANE_A: httpx.ConnectError("connection refused"),
            LANE_B: httpx.Response(200, content=OK_BODY, headers={"content-type": JSON}),
        }
    )

    await router.forward("GET", "/key", params={"adamId": TRACK}, body=None, key=TRACK)

    assert router.choose(TRACK, [LANE_A, LANE_B]) == [LANE_B, LANE_A]


async def test_forward_records_nothing_when_every_lane_fails(unshuffled):
    """The trap: remembering the lane *before* knowing it answered. The track is then pinned
    to a lane that has already failed, so every later call for it starts on a dead lane --
    the affinity has become a parking space for the failure.
    """
    router = _router((LANE_A, LANE_B))
    router._client = _ForwardClient(
        {
            LANE_A: httpx.ConnectError("connection refused"),
            LANE_B: httpx.ReadTimeout("timed out"),
        }
    )

    with pytest.raises(LaneUnavailable):
        await router.forward("GET", "/lyrics", params={"adamId": TRACK}, body=None, key=TRACK)

    assert router.choose(TRACK, [LANE_A, LANE_B]) == [LANE_A, LANE_B]


async def test_forward_raises_lane_unavailable_when_every_lane_fails(unshuffled):
    """The trap: letting the last transport error escape as itself (or a bare `Exception`).
    The ASGI layer converts exactly `LaneUnavailable` into an envelope the client can read;
    anything else becomes a 500, which is the client retrying a request nothing can serve.
    """
    router = _router((LANE_A, LANE_B))
    router._client = _ForwardClient(
        {
            LANE_A: httpx.ConnectError("connection refused"),
            LANE_B: httpx.ConnectError("connection refused"),
        }
    )

    with pytest.raises(LaneUnavailable) as excinfo:
        await router.forward("GET", "/m3u8", params={"adamId": TRACK}, body=None, key=TRACK)

    assert isinstance(excinfo.value, RuntimeError)
    assert "/m3u8" in str(excinfo.value)


# -- create_router_app: what the client is told -----------------------------


async def test_status_unions_regions_from_every_ready_lane():
    """The trap: reporting one lane's answer. `regions` is what the client and the hub's
    readiness gate read to decide an account is logged in, and storefronts are per account
    -- so a deployment whose second lane holds the logged-in account would read as logged
    out while a lane beside it was serving.
    """
    router = _router((LANE_A, LANE_B))
    client = _StatusClient(
        {
            LANE_A: {"code": 0, "data": {"regions": ["jp"]}},
            LANE_B: {"code": 0, "data": {"regions": ["us", "jp"]}},
        }
    )
    router._client = client

    async def ready_ports() -> list[int]:
        return [LANE_A, LANE_B]

    response = await _call(create_router_app(router, ready_ports=ready_ports), "/status")

    assert response.json() == {"code": 0, "msg": "SUCCESS", "data": {"regions": ["jp", "us"]}}
    assert client.asked == [LANE_A, LANE_B]


async def test_status_without_an_answering_lane_is_an_error_not_empty_regions():
    """The trap: answering `{"code": 0, "data": {"regions": []}}` when nothing answered.
    Empty regions is a *fact about the account* ("no storefront"), so that 200 reads as
    "logged out" -- the operator is sent to the login page for a lane that is merely
    unreachable. The client shows a non-zero code as "cannot reach the wrapper", which is
    the truth. Both shapes of "nothing answered" are pinned: no lane ready, and lanes that
    fail or answer unparseably.
    """
    router = _router((LANE_A, LANE_B))
    router._client = _StatusClient(
        {LANE_A: httpx.ConnectError("refused"), LANE_B: ValueError("not json")}
    )

    async def two_ready() -> list[int]:
        return [LANE_A, LANE_B]

    async def none_ready() -> list[int]:
        return []

    for app in (
        create_router_app(router, ready_ports=two_ready),
        create_router_app(router, ready_ports=none_ready),
    ):
        response = await _call(app, "/status")
        payload = response.json()
        assert payload["code"] != 0
        assert payload["data"] is None
        assert "regions" not in response.text, (
            "an empty regions list is indistinguishable from 'no account logged in'"
        )


async def test_status_never_looks_like_a_wrapper_manager():
    """`clientCount` and `ready` are deliberately absent, and this asserts the absence.

    Those two fields are `wrapper-manager`'s shape. The client branches on them to enable
    its own HTTP login, and here the hub owns login -- each lane was logged in through its
    launcher's `--login` child. Reporting a manager's shape invites the client to POST its
    own `/login` at a router that only routes, and to read the refusal as "this backend has
    no management API".
    """
    router = _router((LANE_A,))
    router._client = _StatusClient({LANE_A: {"code": 0, "data": {"regions": ["jp"]}}})

    async def ready_ports() -> list[int]:
        return [LANE_A]

    response = await _call(create_router_app(router, ready_ports=ready_ports), "/status")

    assert set(response.json()["data"]) == {"regions"}
    assert "clientCount" not in response.text
    assert '"ready"' not in response.text


async def test_a_routable_path_without_an_adam_id_is_refused():
    """The trap: forwarding a request with no track identity. There is no lane that can be
    chosen consistently for it, so guessing would put the calls of one track on two devices
    -- the silent split this router exists to prevent -- and remembering it under an empty
    key would make every such request share one lane.
    """
    router = _router((LANE_A,))
    client = _ForwardClient(
        {LANE_A: httpx.Response(200, content=OK_BODY, headers={"content-type": JSON})}
    )
    router._client = client

    async def ready_ports() -> list[int]:
        return [LANE_A]

    app = create_router_app(router, ready_ports=ready_ports)

    # GET: the identity would have to be in the query.
    get_response = await _call(app, "/m3u8?storefront=jp")
    assert get_response.json()["code"] != 0
    assert "adamId" in get_response.json()["msg"]

    # POST: `/license` carries it in the JSON body, so an absent one is refused there too.
    post_response = await _call(app, "/license", method="POST", json_body={"challenge": "x"})
    assert post_response.json()["code"] != 0

    assert client.asked == [], "a request with no track identity reached a lane"


async def test_license_takes_its_adam_id_from_the_body(unshuffled):
    """The trap: forgetting `/license`'s `adamId` lives in the body, not the query. Its key
    would then never match the GETs of the same track, so the key request lands on one device
    and the licence request on another -- `/license` is a music-video path, and the failure
    reads as a decryption error there too.
    """
    router = _router((LANE_A, LANE_B))
    client = _ForwardClient(
        {
            LANE_A: httpx.ConnectError("connection refused"),
            LANE_B: httpx.Response(200, content=OK_BODY, headers={"content-type": JSON}),
        }
    )
    router._client = client

    async def ready_ports() -> list[int]:
        return [LANE_A, LANE_B]

    app = create_router_app(router, ready_ports=ready_ports)
    response = await _call(app, "/license", method="POST", json_body={"adamId": TRACK})

    assert response.status_code == 200
    assert response.content == OK_BODY
    assert client.asked == [LANE_A, LANE_B]
    # The affinity is keyed by the body's `adamId`, which is what makes the next call for
    # this track -- a GET -- land on the same lane.
    assert router.choose(TRACK, [LANE_A, LANE_B]) == [LANE_B, LANE_A]
    assert router.choose("999999", [LANE_A, LANE_B]) == [LANE_A, LANE_B]


async def test_lane_unavailable_becomes_an_envelope_not_a_500():
    """The trap, from the client's side: `LaneUnavailable` is the one exception the app
    converts into an envelope. Left to propagate it is a 500, which the client retries as
    a broken backend instead of reporting "cannot reach the wrapper".
    """

    async def unavailable(*args, **kwargs):
        raise LaneUnavailable("no wrapper lane could serve /m3u8")

    router = _router((LANE_A,))
    router._client = _StatusClient({LANE_A: {"code": 0, "data": {"regions": ["jp"]}}})
    router.forward = unavailable

    async def ready_ports() -> list[int]:
        return [LANE_A]

    app = create_router_app(router, ready_ports=ready_ports)
    response = await _call(app, "/m3u8?adamId=" + TRACK)

    assert response.status_code == 200
    assert response.json()["code"] != 0
    assert "no wrapper lane could serve" in response.json()["msg"]

async def test_a_lane_that_declines_in_its_envelope_is_retried(unshuffled):
    """The trap: `lite` answers everything with HTTP 200, so `code != 0` is the only evidence.

    A lane that is up but has no Apple account answers `/m3u8` with `{"code": 404, ...}` and a
    200 status. Treating that as "the answer" gives the track to a device that cannot serve it,
    records the affinity there, and the client reports a download failure for a track another
    lane would have fetched. It is also the *expected* state of every lane above the first until
    somebody logs in, so it is the common case, not an edge one.
    """
    router = _router((LANE_A, LANE_B))
    declining = httpx.Response(
        200,
        content=b'{"code":404,"msg":"failed to get m3u8","data":null}',
        headers={"content-type": JSON},
    )
    client = _ForwardClient(
        {
            LANE_A: declining,
            LANE_B: httpx.Response(200, content=OK_BODY, headers={"content-type": JSON}),
        }
    )
    router._client = client

    status, content, _ = await router.forward(
        "GET", "/m3u8", params={"adamId": TRACK}, body=None, key=TRACK
    )

    assert (status, content) == (200, OK_BODY)
    assert router.choose(TRACK, [LANE_A, LANE_B])[0] == LANE_B, (
        "the declining lane must not become the track's lane"
    )


async def test_when_every_lane_declines_the_client_sees_the_refusal(unshuffled):
    """And the other half: a genuine "this track is not available" must still reach the caller.

    Every lane declining is the catalogue's answer, not a routing problem -- so the last one is
    returned rather than turned into a router error, which would replace a precise message with
    a generic one.
    """
    router = _router((LANE_A, LANE_B))
    refusal = b'{"code":404,"msg":"no such track","data":null}'
    client = _ForwardClient(
        {
            LANE_A: httpx.Response(200, content=refusal, headers={"content-type": JSON}),
            LANE_B: httpx.Response(200, content=refusal, headers={"content-type": JSON}),
        }
    )
    router._client = client

    status, content, _ = await router.forward(
        "GET", "/m3u8", params={"adamId": TRACK}, body=None, key=TRACK
    )

    assert status == 200
    assert b"no such track" in content


async def test_a_track_is_never_sent_to_a_lane_that_cannot_serve_it(unshuffled):
    """The trap: routing over the *configured* lanes instead of the ready ones.

    A lane is up the whole time it waits for somebody to log in, so "running" is not "can
    serve". Routing a track there produces a failure the user reads as a broken download, and
    the live deployment showed it: with two lanes and one account, the un-logged-in lane took
    the majority of the metadata calls.
    """
    router = _router((LANE_A, LANE_B))
    client = _ForwardClient(
        {LANE_B: httpx.Response(200, content=OK_BODY, headers={"content-type": JSON})}
    )
    router._client = client

    # Only lane B is ready.
    status, content, _ = await router.forward(
        "GET", "/m3u8", params={"adamId": TRACK}, body=None, key=TRACK, available=[LANE_B]
    )

    assert (status, content) == (200, OK_BODY)
    assert client.asked == [LANE_B], (
        f"a lane outside the ready set was asked: {client.asked}"
    )


async def test_no_ready_lane_is_an_error_not_a_guess(unshuffled):
    """And when nothing is ready, say so instead of asking a lane that cannot answer."""
    router = _router((LANE_A, LANE_B))
    router._client = _ForwardClient({})

    with pytest.raises(LaneUnavailable):
        await router.forward(
            "GET", "/m3u8", params={"adamId": TRACK}, body=None, key=TRACK, available=[]
        )


async def test_the_asgi_route_hands_the_ready_set_to_the_router():
    """The trap: computing who can serve and then forwarding to the configured set anyway.

    `forward` already refuses to ask a lane outside the `available` list it is given, which is
    worth nothing if `routed` never gives it one -- and no test here could notice, because these
    tests call `forward` themselves. This is the one line between the app and the router, so it
    is pinned where the app actually serves the request: through the ASGI handler, with the same
    `ready_ports` callback the lifespan builds.
    """
    router = _router((LANE_A, LANE_B))
    seen: list[tuple[list[int] | None, str | None]] = []

    async def recorder(method, path, *, params, body, key, available=None, refusal=None):
        # The refusal is the *reason* half of the same hand-off: a list of ports alone cannot
        # tell the vendor client "this is a login problem, do not retry eight times".
        seen.append((available, refusal))
        return 200, OK_BODY, JSON

    router.forward = recorder

    async def only_lane_a() -> list[int]:
        return [LANE_A]

    app = create_router_app(router, ready_ports=only_lane_a)
    response = await _call(app, f"/m3u8?adamId={TRACK}")

    assert response.status_code == 200
    assert [ports for ports, _refusal in seen] == [[LANE_A]], (
        "the routed handler forwarded without the readiness-filtered list, so the router was "
        "free to choose a lane that is up but has no account -- the live failure"
    )


async def test_concurrent_calls_for_one_track_stay_on_one_lane():
    """The reservation, not the success cache, is what keeps a track on one device.

    `remember`-on-success is a race when the client issues `/m3u8`, `/lyrics` and `/key`
    together: with only that cache, two calls choose independently and the last success
    re-points the track -- the split this module calls the worst failure. A blocked client
    makes the interleaving deterministic, and twenty rounds make a lucky shuffle impossible.
    """
    for _ in range(20):
        router = _router((LANE_A, LANE_B))

        class _Blocking:
            def __init__(self) -> None:
                self.asked: list[int] = []

            async def request(self, method, url, *, params=None, content=None):
                # The delay is inside the request, *after* the choice: without the
                # reservation the second call reaches `choose` during this await.
                self.asked.append(_port_of(url))
                await asyncio.sleep(0.01)
                return httpx.Response(
                    200, json={"code": 0, "msg": "SUCCESS", "data": {}}
                )

        client = _Blocking()
        router._client = client  # type: ignore[assignment]
        await asyncio.gather(
            router.forward(
                "GET", "/m3u8", params={"adamId": TRACK}, body=None, key=TRACK,
                available=[LANE_A, LANE_B],
            ),
            router.forward(
                "GET", "/lyrics", params={"adamId": TRACK}, body=None, key=TRACK,
                available=[LANE_A, LANE_B],
            ),
        )
        assert len(set(client.asked)) == 1, client.asked


def test_an_all_no_account_refusal_is_terminal_for_the_vendor_client():
    """The vendor retries a `WrapperError` eight times unless the message names the account.

    There is no status code or header the client offers for "do not retry", so the message is
    the only channel. It is used only when every observed lane really is `no-account`: a
    `down`/`unreachable` lane is transient (the supervisor restarts in half a second), so its
    refusal has to stay retryable.
    """
    terminal = wrapper_router.ReadinessView(
        ports=[], states={LANE_A: "no-account", LANE_B: "no-account"}
    ).refusal("/key")
    assert wrapper_router.TERMINAL_MARKER in terminal
    assert "log in" in terminal.lower()

    for kind in ("down", "unreachable", "fatal", "serving"):
        retryable = wrapper_router.ReadinessView(
            ports=[], states={LANE_A: kind}
        ).refusal("/key")
        assert wrapper_router.TERMINAL_MARKER not in retryable, kind


def test_the_terminal_marker_still_matches_the_vendors_predicate():
    """A re-pin that renames the marker has to fail here, not in a retry storm.

    The marker is the vendor's own substring (`src/wrapper.py`), so it is a contract with the
    tree the Dockerfile pins. Reading the vendored file keeps the two in step; on a fresh
    clone without the tree, there is nothing to compare and the test skips.
    """
    vendor = Path(__file__).resolve().parents[2] / "AppleMusicDecrypt" / "src" / "wrapper.py"
    if not vendor.exists():
        pytest.skip("the vendor tree is not checked out")
    text = vendor.read_text(encoding="utf-8")
    assert wrapper_router.TERMINAL_MARKER in text
