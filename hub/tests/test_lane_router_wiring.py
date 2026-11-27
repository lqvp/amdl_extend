"""The seam the lane router's unit tests could not see: the app, two lanes, one logged in.

`hub/wrapper_router.py` decides *given* a ready set, and its tests hand that set in by hand.
`create_router_app`'s tests hand in a stub `ready_ports`. Nothing exercised the one line that
joins them -- the `routed` handler turning the supervisor's readiness into the router's input --
so that line could be (and was) absent while every test stayed green: a live deployment with two
lanes and one account sent `/m3u8`, `/key`, `/lyrics` and `/webplayback` to the lane that had no
account, which answered `{"code":500,"msg":"missing music/dev token, run --login first"}` inside
a 200 envelope. `src/wrapper.py` turns that into `WrapperError`, and the hub treats it as fatal.

Why this needs its own file rather than another case in `test_wrapper_router.py`: neither half
was wrong. The router was correct about the set it was given, and the app was correct about the
set it computed. The defect lived in between, so only a test that lets the app produce the set
and the router consume it can see it.

What is real here and what is not: the lanes are stand-in HTTP servers (there is no
`wrapper-lite` and no Apple account on the test host), but they speak the wire the router uses,
the router binds the port the client's `config.toml` names, and the verdicts come from the same
`observe_readiness` the deployment runs. The two verdicts under test -- `serving` and
`no-account` -- are the ones the live boot log showed.
"""

from __future__ import annotations

import asyncio
import contextlib
import socket

import httpx
import pytest
import uvicorn
from starlette.applications import Starlette
from starlette.responses import JSONResponse
from starlette.routing import Route

from hub import wrapper_router

TRACK = "1440826309"
HOST = "127.0.0.1"
PASSWORD = "correct horse battery staple"
SECRET = "0123456789abcdef" * 3
#: What `wrapper-lite` answers when its lane has no account: HTTP 200 carrying a refusal. The
#: client reads `code != 0` and raises, so this envelope is the whole failure mode.
NO_ACCOUNT = {"code": 500, "msg": "missing music/dev token, run --login first", "data": None}


class _Lane:
    """A lane as a real HTTP server, plus the two call logs the assertions read.

    `served` is the log that matters: a lane may be *probed* about its readiness at any time,
    and a lane must never be handed a download. Keeping the two apart is what lets the test say
    "the filter looked at lane 1 and excluded it" instead of "lane 1 was invisible".
    """

    def __init__(self, port: int, regions: list[str]) -> None:
        self.port = port
        self.regions = list(regions)
        self.probed = 0
        self.served: list[str] = []
        self._server: uvicorn.Server | None = None
        self._task: asyncio.Task | None = None

    def build(self) -> Starlette:
        async def status(request):
            return JSONResponse(
                {"code": 0, "msg": "SUCCESS", "data": {"regions": self.regions}}
            )

        async def routed(request):
            self.served.append(request.url.path)
            if not self.regions:
                return JSONResponse(NO_ACCOUNT)
            return JSONResponse({"code": 0, "msg": "SUCCESS", "data": {"lane": self.port}})

        routes = [Route("/status", status, methods=["GET"])]
        routes += [
            Route(path, routed, methods=["GET", "POST"])
            for path in ("/m3u8", "/key", "/lyrics", "/webplayback", "/license")
        ]
        return Starlette(routes=routes)

    async def start(self) -> None:
        self._server = uvicorn.Server(
            uvicorn.Config(
                self.build(),
                host=HOST,
                port=self.port,
                log_config=None,
                access_log=False,
                lifespan="off",
            )
        )
        self._task = asyncio.create_task(self._server.serve())
        for _ in range(500):
            if self._server.started:
                return
            await asyncio.sleep(0.01)
        raise AssertionError(f"the stand-in lane on {self.port} never came up")

    async def stop(self) -> None:
        if self._server is not None:
            self._server.should_exit = True
        if self._task is not None:
            with contextlib.suppress(BaseException):
                await asyncio.wait_for(self._task, timeout=5)


class _LaneSupervisor:
    """`WrapperSupervisor`'s public face over a `_Lane`: `running`, and `status()` over HTTP.

    `status()` really goes over the socket, because the verdict is only meaningful if it is the
    verdict the deployment would get: `observe_readiness` asks the lane that is listening, not
    this object's opinion of itself.
    """

    def __init__(self, lane: _Lane) -> None:
        self._lane = lane
        self._running = True

    @property
    def running(self) -> bool:
        return self._running

    async def start(self) -> None:
        return None

    async def stop(self) -> None:
        self._running = False

    async def status(self) -> dict:
        self._lane.probed += 1
        async with httpx.AsyncClient(timeout=5.0, trust_env=False) as client:
            response = await client.get(f"http://{HOST}:{self._lane.port}/status")
        return response.json()["data"]

    async def wait_until_unavailable(self):
        raise AssertionError("the pool only waits for this while a rip is in flight")


class _NullRipper:
    """The seam, doing nothing: the lane router is what is under test."""

    started = False

    async def start(self) -> None:
        self.started = True

    async def close(self) -> None:
        self.started = False


def _free_block(count: int) -> int:
    """A base port with `count` free ports above it: the router plus one per lane.

    Racy in principle, and the alternative is a fixed port that collides with a hub the
    developer already has running -- which is this repository's own host.
    """
    for base in range(24000, 32000):
        with contextlib.ExitStack() as stack:
            for offset in range(count):
                try:
                    sock = socket.socket()
                    stack.enter_context(sock)
                    sock.bind((HOST, base + offset))
                except OSError:
                    break
            else:
                return base
    raise AssertionError(f"no block of {count} free ports")


@pytest.fixture
def worst_case_order(monkeypatch):
    """Make the un-logged-in lane the one the router would pick *first*.

    `choose` shuffles its candidates on purpose, so a router that bypasses readiness hands the
    track to the wrong lane about half the time -- which is how this survived testing: it is a
    coin flip per track, not a constant. Reversing the shuffle turns "usually passes on a lucky
    draw" into a deterministic wrong answer, so the assertion is about the readiness filter and
    not about the seed.
    """
    monkeypatch.setattr(wrapper_router.random, "shuffle", lambda ports: ports.reverse())


async def test_a_routed_request_never_reaches_a_lane_without_an_account(
    tmp_path, worst_case_order
):
    """The trap: computing the ready set and then never giving it to the router.

    With `AMD_WRAPPER_LANES=2` and one account, lane 1 is *up* from the first second and answers
    every routed call with `regions: []` and a 500 envelope. So "running" is not "can serve",
    and a router that forwards over the configured lanes turns a healthy deployment into one
    that fails its downloads. Everything below is the live path: the client's `[instance] url`,
    a real socket, the app's own lifespan.
    """
    from hub.app import create_app
    from hub.config import load_settings
    from hub.wrapper_pool import lane_specs

    library = tmp_path / "library"
    library.mkdir()
    base = _free_block(3)
    settings = load_settings(
        {
            "AMD_PASSWORD": PASSWORD,
            "AMD_SESSION_SECRET": SECRET,
            "AMD_LIBRARY_ROOTS": str(library),
            "AMD_DB_PATH": str(tmp_path / "hub.db"),
            "AMD_WRAPPER_LANES": "2",
            "AMD_WRAPPER_PORT": str(base),
            "AMD_WRAPPER_HOST": HOST,
            "AMD_WRAPPER_BINARY": str(tmp_path / "rootfs" / "wrapper-lite-rootless"),
        }
    )
    ports = [spec.port for spec in lane_specs(settings)]
    assert ports == [base + 1, base + 2], "the lanes must sit above the router, not on it"

    # Lane 0 holds the account; lane 1 is the fresh one nobody has logged in yet.
    lane0 = _Lane(ports[0], ["jp"])
    lane1 = _Lane(ports[1], [])
    await lane0.start()
    await lane1.start()
    supervisors = {lane.port: _LaneSupervisor(lane) for lane in (lane0, lane1)}

    import hub.wrapper_pool as pool_module

    class StandInSupervisor:
        """What `WrapperPool` builds instead of the real launcher: this lane, already up."""

        def __init__(self, **kwargs: object) -> None:
            self._lane_supervisor = supervisors[kwargs["port"]]

        @property
        def running(self) -> bool:
            return self._lane_supervisor.running

        async def start(self) -> None:
            return None

        async def stop(self) -> None:
            return None

        async def status(self) -> dict:
            return await self._lane_supervisor.status()

        async def wait_until_unavailable(self):
            return await self._lane_supervisor.wait_until_unavailable()

    config = tmp_path / "vendor.toml"
    config.write_text(
        f'[download]\ndirPathFormat = "{library}/{{album_artist}}/{{album}}"\n',
        encoding="utf-8",
    )
    original = pool_module.WrapperSupervisor
    pool_module.WrapperSupervisor = StandInSupervisor
    try:
        app = create_app(
            settings,
            ripper=_NullRipper(),
            autostart=True,
            ripper_config_path=config,
        )
        async with app.router.lifespan_context(app):
            async with httpx.AsyncClient(timeout=10.0, trust_env=False) as client:
                status = await client.get(f"http://{HOST}:{base}/status")
                routed = {
                    "m3u8": f"/m3u8?adamId={TRACK}",
                    "key": f"/key?adamId={TRACK}&uri=x",
                    "lyrics": f"/lyrics?adamId={TRACK}&language=en&region=jp&syllable=false",
                    "webplayback": f"/webplayback?adamId={TRACK}",
                }
                answers = {
                    name: await client.get(f"http://{HOST}:{base}{path}")
                    for name, path in routed.items()
                }

            assert status.json()["code"] == 0, status.text
            assert status.json()["data"]["regions"] == ["jp"], status.text

            for name, answer in answers.items():
                payload = answer.json()
                assert payload["code"] == 0, (
                    f"/{name} was refused by a lane that cannot serve it: {answer.text}"
                )
                assert payload["data"]["lane"] == ports[0], (
                    f"/{name} was answered by port {payload['data']['lane']}, not by the lane "
                    f"that holds the account: readiness was bypassed on the routing path"
                )

            assert lane1.served == [], (
                "a lane with no account was handed download traffic: "
                f"{lane1.served}. It answers {NO_ACCOUNT['msg']!r} inside a 200 envelope, and "
                f"`src/wrapper.py` raises `WrapperError` on it -- the failure the hub treats as "
                f"fatal."
            )
            assert lane0.served == [path.split("?")[0] for path in routed.values()], (
                lane0.served
            )

            # The filter *asked* both lanes, which is what makes the exclusion a decision
            # rather than an accident: lane 1 answered `regions: []` and was dropped.
            assert lane1.probed > 0, "the router never looked at the second lane's readiness"

            lines = [entry["line"] for entry in app.state.recent_log.snapshot()["lines"]]
            serving = [line for line in lines if "lane router" in line]
            assert serving, (
                "the readiness decision is not in the hub's log, so an operator cannot tell "
                f"which lane is taking downloads: {lines}"
            )
            assert "lane1=no-account" in serving[-1], serving[-1]
    finally:
        pool_module.WrapperSupervisor = original
        await lane0.stop()
        await lane1.stop()

def test_the_lane_router_server_does_not_capture_sigterm():
    """The router is a task inside the main server's lifespan; the signal is not its.

    `uvicorn.Server.serve()` is `with self.capture_signals():`. Serving the router that way
    installed its handler *after* the main server's, so SIGTERM stopped the router first --
    and the 300 s drain that follows exists to let in-flight rips finish against a router
    that was already gone. The override is the whole fix, so it is pinned here without
    starting a server: the context manager must not touch the process's handler.
    """
    import signal

    from hub.app import SilentRouterServer

    server = SilentRouterServer.__new__(SilentRouterServer)
    before = signal.getsignal(signal.SIGTERM)
    with server.capture_signals():
        assert signal.getsignal(signal.SIGTERM) is before
    assert signal.getsignal(signal.SIGTERM) is before
