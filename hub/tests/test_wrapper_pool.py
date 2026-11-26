"""Tests for `hub.wrapper_pool`.

`wrapper_pool` answers one question -- how one Apple ID's ten device slots become several
wrapper processes behind one URL -- and the two mistakes it exists to prevent are invisible
from inside a running hub:

* **lanes that are secretly one device.** `lite` derives its Android ID from a hash of the
  account name and caches it in `<base-dir>/ANDROID_ID`, so two lanes with different base
  directories, different ports and the same account are still one device to Apple. Nothing
  errors; the parallel allowance is simply never reached.
* **a pool reported as lost while a lane is ripping.** `running`, `status()` and
  `wait_until_unavailable()` keep the single-wrapper meaning, and the scheduler uses them to
  cancel work. "Any lane up" and "every lane down" are the only two answers that are true.

The device-identity tests stay inside `tmp_path`: `wrapper_binary` is pointed at a temporary
tree, so the `rootfs/data/...` mapping the launcher really uses is exercised without writing
into an image layout.
"""

from __future__ import annotations

import asyncio
import re
import time
from pathlib import Path

import pytest

from hub import wrapper_pool
from hub.config import Settings, load_settings
from hub.wrapper_pool import (
    DEVICE_ID_FILE,
    DEVICE_INFO_PREFIX,
    LaneSpec,
    WrapperPool,
    lane_specs,
    router_port,
)
from hub.wrapper_supervisor import SupervisorError

HOST = "127.0.0.1"
# The production shape: `--base-dir` is a path inside the launcher's chroot, and the hub
# maps it back out. Never written to -- the binary is under `tmp_path` in every test.
BASE = Path("/data/wrapper")
BINARY_NAME = "wrapper-lite-rootless"
HEX16 = re.compile(r"^[0-9a-f]{16}$")


def _settings(*, lanes: int = 1, binary: Path, port: int = 12340) -> Settings:
    """`Settings` as `load_settings` would build it, with the wrapper under `binary`."""
    return load_settings(
        {
            "AMD_PASSWORD": "x",
            "AMD_LIBRARY_ROOTS": "/library",
            "AMD_WRAPPER_BINARY": str(binary),
            "AMD_WRAPPER_BASE_DIR": str(BASE),
            "AMD_WRAPPER_PORT": str(port),
            "AMD_WRAPPER_LANES": str(lanes),
        }
    )


def _binary(tmp_path: Path) -> Path:
    return tmp_path / "bin" / BINARY_NAME


def _ninth_field(device_info: str) -> str:
    """The Android ID: field nine of the nine-field device string."""
    return device_info.split("/")[-1]


# -- lane_specs: ports and base directories ---------------------------------


def test_one_lane_is_the_configured_wrapper_unchanged(tmp_path):
    """The trap: giving lane 0 a generated `--device-info` (or its own base directory) while
    making the lanes feature available. `lite` would then present a device Apple has never
    seen, spending a *new* slot on upgrade and orphaning the identity an existing deployment
    already registered. `device_info is None` is load-bearing: it means the flag is absent,
    not "the default value written out".
    """
    settings = _settings(lanes=1, binary=_binary(tmp_path))

    specs = lane_specs(settings)

    assert len(specs) == 1
    (lane,) = specs
    assert (lane.index, lane.base_dir, lane.port) == (
        0,
        settings.wrapper_base_dir,
        settings.wrapper_port,
    )
    assert lane.device_info is None


def test_lanes_above_zero_move_their_base_dir_and_port(tmp_path):
    """The trap: two lanes sharing a base directory (and so one `ANDROID_ID`, one token
    cache and one provisioning) or a port. Lanes 1..n-1 must be moved off both.

    The router's port is `settings.wrapper_port` -- the port the client's baked
    `[instance] url` names -- so **no lane may take it, including lane 0**. A lane on that
    port is either unreachable (the router binds first) or, under `SO_REUSEPORT`, shares the
    socket so one track's calls are answered by different devices.

    Lane 0 moving is the part that looks wrong until you write it down: with one lane the lane
    *is* the port the client names, and with several it cannot be. This test pins the
    distinction so a future "lane 0 keeps its port" simplification fails here rather than at
    run time as an `EADDRINUSE` nobody can attribute.
    """
    settings = _settings(lanes=3, binary=_binary(tmp_path))

    specs = lane_specs(settings)

    assert [lane.base_dir for lane in specs] == [
        BASE,
        BASE.with_name("wrapper-1"),
        BASE.with_name("wrapper-2"),
    ]
    assert [lane.port for lane in specs] == [
        settings.wrapper_port + 1,
        settings.wrapper_port + 2,
        settings.wrapper_port + 3,
    ]

    assert router_port(settings) == settings.wrapper_port
    # The decisive assertion, over every lane rather than the ones above zero: the router owns
    # the client's port, so a lane on it is a bind conflict or a silent `SO_REUSEPORT` share.
    assert router_port(settings) not in [lane.port for lane in specs]


# -- lane_specs: device identity --------------------------------------------


def test_each_lane_above_zero_gets_its_own_device_id(tmp_path):
    """The trap: lanes that differ only in base directory and port. The Android ID is a hash
    of the *account* and is cached per base directory, so without an override every lane
    reports the same device and Apple's parallel allowance is unreachable -- silently,
    because each lane still works.
    """
    settings = _settings(lanes=3, binary=_binary(tmp_path))

    lanes = lane_specs(settings)[1:]

    ids = [_ninth_field(lane.device_info) for lane in lanes]
    assert all(HEX16.match(value) for value in ids), ids
    assert len(set(ids)) == len(ids), "two lanes present the same device to Apple"
    for lane, value in zip(lanes, ids, strict=True):
        assert lane.device_info == f"{DEVICE_INFO_PREFIX}/{value}"
        assert len(lane.device_info.split("/")) == 9, "not the nine-field device string"

    # Written where the launcher -- after `chroot` -- will read it, and only inside the
    # temporary tree this test owns.
    for index in (1, 2):
        written = tmp_path / "bin" / "rootfs" / "data" / f"wrapper-{index}" / DEVICE_ID_FILE
        assert written.is_file()
        assert written.read_text(encoding="utf-8").strip() == ids[index - 1]


def test_device_ids_are_stable_across_calls(tmp_path):
    """The trap: regenerating the ID on every call. It is read at every process start, so an
    unstable one consumes a new Apple device slot per restart until the account is full --
    and the lanes that were working stop being able to log in.
    """
    settings = _settings(lanes=3, binary=_binary(tmp_path))

    first = [lane.device_info for lane in lane_specs(settings)]
    second = [lane.device_info for lane in lane_specs(settings)]

    assert first == second
    assert first[1] is not None and first[1] == second[1]


def test_the_identity_root_hook_writes_where_it_is_told(tmp_path):
    """`identity_root` exists so a test never writes into an image layout, and this pins
    that it is honoured: the generated ID lands under the root it was given and the
    launcher's own `rootfs/data/...` tree is not touched.

    That root currently names **one** file for every lane, so it can only answer "where does
    the ID live" and "is it reused". A *distinctness* test must go through the launcher's
    real per-lane root (see `test_each_lane_above_zero_gets_its_own_device_id`), because this
    hook makes lanes 1..n read the same file.
    """
    root = tmp_path / "identities"
    root.mkdir()
    settings = _settings(lanes=3, binary=_binary(tmp_path / "unused"))

    lanes = lane_specs(settings, identity_root=root)

    written = sorted(root.rglob(DEVICE_ID_FILE))
    assert written, "no device id was written under identity_root"
    stored = {path.read_text(encoding="utf-8").strip() for path in written}
    assert all(HEX16.match(value) for value in stored)
    assert {_ninth_field(lane.device_info) for lane in lanes[1:]} <= stored
    # The launcher's own layout is derived from `wrapper_binary`, and that tree must not
    # have been created: `identity_root` replaced it rather than adding to it.
    assert not (tmp_path / "unused").exists()


def test_lane_zero_and_lane_one_are_not_the_same_device(tmp_path):
    """The trap the whole module exists for: base directories alone do not make two devices.

    Lane 0 runs with **no** override, so it keeps the account-hash identity it already has
    registered with Apple; lane 1 carries a generated one. The two are therefore different
    devices even though their base directories differ, which is the property base
    directories by themselves do not provide.
    """
    settings = _settings(lanes=2, binary=_binary(tmp_path))

    lane0, lane1 = lane_specs(settings)

    assert lane0.device_info is None, "lane 0 must keep the identity Apple already knows"
    assert lane1.device_info is not None
    assert lane1.device_info != lane0.device_info
    assert HEX16.match(_ninth_field(lane1.device_info))


# -- WrapperPool: the single-wrapper surface --------------------------------


class _StubSupervisor:
    """A lane double: the pool may only use what `observe_readiness` uses, plus waiting.

    `hub.wrapper_supervisor.observe_readiness` is a free function over `running` and
    `status()`, so a double carrying those two members is observed exactly like the real
    supervisor -- no process is started, and the pool's delegation is what is measured.
    """

    plan: dict[int, dict] = {}
    built: list[_StubSupervisor] = []

    def __init__(
        self, *, binary, base_dir, host, port, log_sink, device_info=None, **kwargs
    ) -> None:
        plan = _StubSupervisor.plan.get(port, {})
        self.port = port
        self.base_dir = base_dir
        self.device_info = device_info
        self.log_sink = log_sink
        self.running = plan.get("running", True)
        self.status_calls = 0
        self.entered_wait = asyncio.Event()
        self.release = asyncio.Event()
        _StubSupervisor.built.append(self)

    async def status(self) -> dict:
        self.status_calls += 1
        answer = _StubSupervisor.plan.get(self.port, {}).get("status", {"regions": ["jp"]})
        if isinstance(answer, BaseException):
            raise answer
        return answer

    async def start(self) -> None:
        return None

    async def stop(self) -> None:
        return None

    async def wait_until_unavailable(self) -> None:
        self.entered_wait.set()
        await self.release.wait()


@pytest.fixture
def supervisors(monkeypatch):
    """Patch the class the pool constructs, with a fresh plan for every test."""
    _StubSupervisor.plan = {}
    _StubSupervisor.built = []
    monkeypatch.setattr(wrapper_pool, "WrapperSupervisor", _StubSupervisor)
    return _StubSupervisor


def _spec(index: int) -> LaneSpec:
    return LaneSpec(
        index=index,
        base_dir=BASE.with_name("wrapper" if index == 0 else f"wrapper-{index}"),
        port=12340 + index,
        # The shape `lane_specs` produces: lane 0 without an override, lanes above it with
        # one each. The pool is the only thing that carries these to the supervisors.
        device_info=None if index == 0 else f"{DEVICE_INFO_PREFIX}/{index:016x}",
    )


def _pool(lanes: int) -> WrapperPool:
    return WrapperPool(
        [_spec(index) for index in range(lanes)],
        binary=Path("/usr/local/bin") / BINARY_NAME,
        host=HOST,
        log_sink=lambda line: None,
    )


async def _until(predicate, *, timeout: float = 2.0) -> None:
    """Wait until `predicate()` is true, or fail with what was being waited for."""
    deadline = time.monotonic() + timeout
    while not predicate():
        if time.monotonic() > deadline:
            raise AssertionError("the pool never reached the wait it was supposed to")
        await asyncio.sleep(0.005)


def test_every_lane_is_handed_its_own_device_info(supervisors):
    """The trap: losing the override on the way from `LaneSpec` to the supervisor, or handing
    every lane lane 0's `None`. Each lane would keep the account-hash identity cached in its
    base directory, so the deployment runs several processes that Apple counts as **one**
    device -- every lane still works, so nothing reports it and the throughput simply never
    appears.
    """
    pool = _pool(3)

    handed = [lane.device_info for lane in pool.lanes]

    assert handed[0] is None, "lane 0 must run with the flag absent"
    assert len(set(handed[1:])) == 2, "two lanes were handed the same device string"
    assert all(HEX16.match(_ninth_field(value)) for value in handed[1:])


def test_a_pool_is_running_while_any_lane_runs(supervisors):
    """The trap: `running = all(lane.running ...)`. One lane serving is a usable deployment;
    reporting the pool lost would refuse work -- and cancel work already running -- while a
    lane beside it was ripping happily.
    """
    supervisors.plan = {12340: {"running": False}, 12341: {"running": True}}
    pool = _pool(2)

    assert pool.running is True

    pool.lane(1).running = False
    assert pool.running is False


async def test_status_unions_regions_and_skips_a_stopped_lane(supervisors):
    """The trap: reporting one lane's answer, or asking a lane that is not running.

    `regions` is what the readiness gate reads to decide an account is logged in, and a
    stopped supervisor's `status()` raises ("the supervisor is not started yet"), so asking
    every lane would turn "one lane is logged in" into `unreachable`.
    """
    supervisors.plan = {
        12340: {"status": {"regions": ["jp"]}},
        12341: {"status": {"regions": ["us", "jp"]}},
        12342: {"running": False, "status": {"regions": ["de"]}},
    }
    pool = _pool(3)

    assert await pool.status() == {"regions": ["jp", "us"]}
    assert pool.lane(2).status_calls == 0, "a stopped lane was asked for its status"


async def test_status_raises_when_no_lane_answers(supervisors):
    """The trap: answering `{"regions": []}`. Empty regions is the *no-account* verdict, so a
    pool that is merely unreachable would send the operator to the login page for a
    deployment whose lanes are all down. Raising is what `observe_readiness` turns into
    `unreachable`, which is the true statement.
    """
    supervisors.plan = {12340: {"running": False}, 12341: {"running": False}}
    with pytest.raises(SupervisorError, match="no wrapper lane answered"):
        await _pool(2).status()

    supervisors.plan = {
        12340: {"status": SupervisorError("12340 refused")},
        12341: {"status": SupervisorError("12341 refused")},
    }
    with pytest.raises(SupervisorError, match="refused"):
        await _pool(2).status()


async def test_wait_until_unavailable_waits_for_every_lane(supervisors):
    """The trap: returning when the *first* lane becomes unavailable
    (`asyncio.wait(..., FIRST_COMPLETED)`), or gathering lazily. The scheduler cancels the
    running rips on this signal, so one lane dying would cancel a rip that another lane is
    serving -- and the retry would then start from nothing.
    """
    pool = _pool(2)
    waiting = asyncio.create_task(pool.wait_until_unavailable())

    await _until(lambda: all(lane.entered_wait.is_set() for lane in pool.lanes))

    pool.lane(0).release.set()
    await asyncio.sleep(0.02)
    assert not waiting.done(), "the pool reported itself lost while lane 1 was still up"

    pool.lane(1).release.set()
    await asyncio.wait_for(waiting, 1.0)


def test_log_lines_name_the_lane_only_when_there_are_several(supervisors):
    """The trap in both directions. With several lanes an unprefixed line is unattributable:
    "the wrapper restarted" does not say whether it was the lane holding the account. With
    one lane a prefix is noise, and it changes a format operators' own `grep`s match -- so
    it stays absent until a second lane exists.
    """
    lines: list[str] = []
    single = WrapperPool(
        [_spec(0)], binary=Path("/usr/local/bin") / BINARY_NAME, host=HOST,
        log_sink=lines.append,
    )
    single.lane(0).log_sink("wrapper ready")
    assert lines == ["wrapper ready"], "a single-lane line grew a prefix"

    lines.clear()
    pair = WrapperPool(
        [_spec(0), _spec(1)], binary=Path("/usr/local/bin") / BINARY_NAME, host=HOST,
        log_sink=lines.append,
    )
    pair.lane(0).log_sink("wrapper ready")
    pair.lane(1).log_sink("wrapper ready")
    assert lines == ["[lane0] wrapper ready", "[lane1] wrapper ready"]