"""The entry point is last, and a module that starts a server has to keep it that way.

`python -m hub.app` executes the module top to bottom. The `if __name__ == "__main__"` guard
calls `main()`, and `main()` runs uvicorn -- which does not return. So **nothing below that guard
ever executes in the process that matters**, and a name defined there is a `NameError` at the
first request a lifespan makes, not at import time.

That is exactly how a lane router shipped broken: two functions were appended to the end of
`hub/app.py`, after the guard, and the suite was green because every test built the app with
`autostart=False` -- so the lifespan branch that calls them never ran. The unit tests for the
router were green, the pool was green, and the container crash-looped:

    NameError: name '_start_lane_router' is not defined

The two tests here are cheap and they do not need a socket. The first pins the structural rule;
the second makes the *lifespan's own references* resolvable, which is the property the crash
violated. Neither replaces a real lanes>1 boot -- `test_the_lane_router_serves_status_over_real_ports`
does that -- but both fail in milliseconds on the mistake that caused this.
"""

from __future__ import annotations

import ast
import asyncio
import contextlib
from pathlib import Path

APP = Path(__file__).resolve().parents[1] / "hub" / "app.py"

#: The same two values `conftest` uses, so this file needs no fixture for them.
PASSWORD = "correct horse battery staple"
SECRET = "0123456789abcdef" * 3


def test_the_entry_point_guard_is_the_last_statement_in_the_module():
    """Anything after `if __name__ == "__main__": main()` is unreachable in production.

    This is not a style rule. `main()` starts uvicorn and blocks for the life of the process, so
    a definition placed below the guard is absent from the only execution that ever calls it --
    while being perfectly importable, which is why every test still passed. The rule has to be
    about position, because that is the thing that was wrong.
    """
    tree = ast.parse(APP.read_text(encoding="utf-8"))
    guards = [
        index
        for index, node in enumerate(tree.body)
        if isinstance(node, ast.If)
        and "__main__" in ast.unparse(node.test)
    ]
    assert len(guards) == 1, f"expected exactly one `__main__` guard, found {len(guards)}"
    assert guards[0] == len(tree.body) - 1, (
        "there is code after the `__main__` guard, and at run time it does not execute: "
        "`main()` runs uvicorn and never returns. Move the definitions above it."
    )


def test_every_name_the_lifespan_calls_is_defined_where_the_guard_can_reach_it():
    """The specific property the crash violated, without needing to start anything.

    A `NameError` from inside a lifespan is the worst place to find a missing function: the app
    answers nothing, the container restarts, and the traceback points at dependency-injection
    frames rather than at the mistake. Resolving the names the lifespan references -- and
    requiring them to be *above* the guard -- turns that into a red test.
    """
    from hub import app as app_module

    source = APP.read_text(encoding="utf-8")
    tree = ast.parse(source)
    guard_index = next(
        index
        for index, node in enumerate(tree.body)
        if isinstance(node, ast.If) and "__main__" in ast.unparse(node.test)
    )
    reachable = set()
    for node in tree.body[:guard_index]:
        if isinstance(node, ast.FunctionDef | ast.AsyncFunctionDef | ast.ClassDef):
            reachable.add(node.name)
        elif isinstance(node, ast.Assign):
            reachable.update(t.id for t in node.targets if isinstance(t, ast.Name))

    # The names the lifespan body reaches for in this module's own namespace. Read from the
    # source rather than listed here, so a future addition is covered without editing a list.
    lifespan = next(
        node
        for node in ast.walk(tree)
        if isinstance(node, ast.AsyncFunctionDef) and node.name == "lifespan"
    )
    called_locally = {
        node.func.id
        for node in ast.walk(lifespan)
        if isinstance(node, ast.Call)
        and isinstance(node.func, ast.Name)
        and node.func.id.startswith("_")
        and not hasattr(app_module, "__all__")
    }
    assert called_locally, (
        "no private helpers found in the lifespan; this test has stopped measuring the thing it "
        "was written for, so check whether the helper names changed"
    )
    unreachable = sorted(name for name in called_locally if name not in reachable)
    assert not unreachable, (
        f"the lifespan calls {unreachable}, which are defined below the `__main__` guard or not "
        f"at all -- so they do not exist in the process `python -m hub.app` starts. This is the "
        f"crash that shipped: `NameError: name '_start_lane_router' is not defined`."
    )


async def test_the_router_start_binds_the_port_the_client_names(tmp_path):
    """And the two helpers actually do what the lifespan expects of them.

    `_start_lane_router` returns a server whose config names the client's port: `[instance] url`
    is baked into the image, so the router has to be on that port and the lanes above it.
    Asserted through the returned object rather than by opening a socket -- a boot is covered
    by `test_the_lane_router_serves_status_over_real_ports`, and this stays a 5 ms check.
    """
    from hub.app import _start_lane_router
    from hub.config import load_settings
    from hub.wrapper_pool import WrapperPool, lane_specs

    settings = load_settings(
        {
            "AMD_PASSWORD": "x" * 12,
            "AMD_LIBRARY_ROOTS": str(tmp_path / "library"),
            "AMD_DB_PATH": str(tmp_path / "hub.db"),
            "AMD_WRAPPER_LANES": "2",
            "AMD_WRAPPER_PORT": "22340",
        }
    )
    (tmp_path / "library").mkdir(exist_ok=True)

    # A real pool, because `_start_lane_router` reads its `specs` to know which lanes exist.
    # Constructing the supervisors starts nothing -- only `start()` does -- so this stays a
    # pure wiring check.
    pool = WrapperPool(
        lane_specs(settings),
        binary=tmp_path / "rootfs" / "wrapper-lite-rootless",
        host=settings.wrapper_host,
        log_sink=lambda line: None,
    )

    class State:
        supervisor = pool
        wrapper_router = None
        wrapper_router_task = None
        wrapper_router_client = None

    state = State()
    state.settings = settings
    server = _start_lane_router(state)
    try:
        assert server.config.port == settings.wrapper_port, (
            "the router is not on the port the client's config.toml names, so the client would "
            "talk to a lane directly -- or to nothing"
        )
        # And no lane is on that port: they start one above it, which is what makes the router
        # reachable rather than racing a lane for the same socket.
        assert settings.wrapper_port not in {spec.port for spec in lane_specs(settings)}
        assert state.wrapper_router_client is not None
    finally:
        # The serving task is real; stop it without entering the server's own shutdown dance.
        state.wrapper_router_task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await state.wrapper_router_task
        await state.wrapper_router_client.close()

async def test_two_lanes_boot_through_the_lifespan_and_answer_on_the_clients_port(tmp_path):
    """The test that would have caught the crash, because it boots the way the container does.

    Every other test builds the app with `autostart=False`, so the lifespan branch guarded by
    `AMD_WRAPPER_LANES > 1` was never executed -- which is how a `NameError` inside it reached a
    running container. This one starts the lanes, starts the router, and asks the router for
    `/status` over a real socket on the port the client's `config.toml` names.

    The lanes are doubles (no `wrapper-lite` here, and no Apple account to log in with), so what
    is proven is the *wiring*: the router binds the client's port, it reaches the lanes, and the
    aggregate carries their regions. `test_wrapper_router.py` covers the routing decisions, and
    the container covers the real processes.
    """
    import httpx
    from web_support import FakeSupervisor

    from hub.app import create_app
    from hub.config import load_settings

    library = tmp_path / "library"
    library.mkdir()
    port = _free_port()
    settings = load_settings(
        {
            "AMD_PASSWORD": PASSWORD,
            "AMD_SESSION_SECRET": SECRET,
            "AMD_LIBRARY_ROOTS": str(library),
            "AMD_DB_PATH": str(tmp_path / "hub.db"),
            "AMD_WRAPPER_LANES": "2",
            "AMD_WRAPPER_PORT": str(port),
            "AMD_WRAPPER_BINARY": str(tmp_path / "rootfs" / "wrapper-lite-rootless"),
        }
    )

    started: list[str] = []

    class TwoLaneSupervisor(FakeSupervisor):
        """A lane that is up and logged in, and says which lane it is."""

        def __init__(self, **kwargs) -> None:
            super().__init__(regions=["jp"])
            self._base = kwargs["base_dir"]
            self._lane_port = kwargs["port"]
            started.append(self._base.name)

        async def start(self) -> None:
            # A real listener on the lane's port, because the router reaches lanes over HTTP:
            # a double that answered `status()` in-process would leave the one wire this test
            # exists to check untested.
            self._listener = await _lane_listener(self._lane_port, self.regions)
            self.started = True
            self._running = True

        async def stop(self) -> None:
            self.started = False
            self._running = False
            server, task = self._listener
            server.should_exit = True
            with contextlib.suppress(asyncio.CancelledError, Exception):
                await asyncio.wait_for(task, timeout=5)

        async def status(self) -> dict:
            return {"regions": list(self.regions)}

    # The lifespan refuses to start when the client's download root is outside the scan roots,
    # and the real `<repo>/AppleMusicDecrypt/config.toml` is a developer's file. A config that
    # points inside this test's library is what a correct deployment has.
    config = tmp_path / "vendor.toml"
    config.write_text(
        f'[download]\ndirPathFormat = "{library}/{{album_artist}}/{{album}}"\n',
        encoding="utf-8",
    )

    import hub.wrapper_pool as pool_module

    original = pool_module.WrapperSupervisor
    pool_module.WrapperSupervisor = TwoLaneSupervisor
    try:
        app = create_app(
            settings,
            ripper=_NullRipper(),
            autostart=True,
            ripper_config_path=config,
        )
        async with app.router.lifespan_context(app):
            # The router is up on the client's port, and it is not a lane that answered.
            async with httpx.AsyncClient(timeout=5.0) as client:
                response = await client.get(f"http://127.0.0.1:{port}/status")
            payload = response.json()
            assert payload["code"] == 0, payload
            assert payload["data"]["regions"] == ["jp"], payload
            # Both lanes were constructed and started through the same lifespan.
            assert started == ["wrapper", "wrapper-1"], started
    finally:
        pool_module.WrapperSupervisor = original


class _NullRipper:
    """The seam, doing nothing. The boot under test is the wrapper's, not the client's."""

    started = False

    async def start(self) -> None:
        self.started = True

    async def close(self) -> None:
        self.started = False


def _free_port() -> int:
    """A port nothing is listening on. Racy in principle, and the alternative is a fixed port
    that collides on a machine already running the hub -- which is this repository's own host.
    """
    import socket

    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        return probe.getsockname()[1]


async def _lane_listener(port: int, regions: list[str]):
    """A minimal stand-in for `wrapper-lite`, on a real socket.

    Only `/status`, because that is the one call the router answers itself -- everything else is
    forwarded verbatim and is covered by `test_wrapper_router.py`.
    """
    import uvicorn
    from starlette.applications import Starlette
    from starlette.responses import JSONResponse
    from starlette.routing import Route

    async def status(request):
        return JSONResponse({"code": 0, "msg": "SUCCESS", "data": {"regions": regions}})

    server = uvicorn.Server(
        uvicorn.Config(
            Starlette(routes=[Route("/status", status)]),
            host="127.0.0.1",
            port=port,
            log_config=None,
            access_log=False,
            lifespan="off",
        )
    )
    task = asyncio.create_task(server.serve())
    for _ in range(200):
        if server.started:
            return server, task
        await asyncio.sleep(0.01)
    raise AssertionError(f"lane listener on {port} never came up")
