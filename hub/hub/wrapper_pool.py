"""Several wrapper lanes behind one endpoint, so one Apple ID can use several of its devices.

**Why lanes exist.** An Apple ID authorises up to ten devices, and each authorised device may
stream and download independently. `wrapper-lite` *is* one device: it holds one account's
tokens, one FairPlay provisioning, and one identity that Apple recognises. So the only way to
use more than one of those slots is to run more than one `wrapper-lite` -- and the only way the
client can use them is if it cannot tell that it is talking to more than one.

**Why the client cannot be told.** `WrapperClient` is a `creart` singleton built once from
`[instance].url`, which the image bakes into `<vendor>/config.toml` at build time, and the rip
path calls `it(WrapperClient)` directly. There is no per-job override and `creart` has no
eviction, so one process talks to exactly one URL. That URL is this module's router.

**Why a lane needs `--device-info`, and what goes wrong without it.** The client identifies
itself to Apple by a nine-field device string whose ninth field is the Android ID. Left alone,
`lite` derives that ID from a hash of the *username* and caches it in `<base-dir>/ANDROID_ID`
-- so two lanes on the same account, with different base directories and different ports, are
still **the same device**, and Apple's parallel allowance is not reached. Distinct base
directories alone are therefore not enough: the ID has to differ, and the only lever for that
is `--device-info`.

The override must be passed to the **login child as well as the serving child**. Without it the
login child writes the account-hash ID over `<base-dir>/ANDROID_ID`, and the serving child --
which reads that file -- then presents the shared identity for the rest of its life. Passing it
to only one of the two is the failure that looks like it works.

**Lane 0 is deliberately left alone.** It runs with no override at all, which means an existing
single-wrapper deployment keeps the exact identity it has already registered with Apple. Giving
lane 0 a synthetic ID would spend a *new* device slot on upgrade and orphan the old one, for no
gain. Lanes 1..n-1 get identities generated once and persisted, because a fresh random ID on
every restart would consume a new slot per restart until the account was full.
"""

from __future__ import annotations

import asyncio
import secrets
from collections.abc import Iterable
from dataclasses import dataclass
from pathlib import Path

from hub.config import Settings
from hub.wrapper_supervisor import (
    Readiness,
    SupervisorError,
    WrapperSupervisor,
    observe_readiness,
)

#: The device string `lite` would report if nothing overrode it (`lite_main.cpp`'s
#: `g_device_info_prefix`). A lane replaces only the ninth field -- the Android ID -- and keeps
#: the rest, because the model and OS version are part of what Apple sees and there is no
#: reason to invent a different phone. If upstream ever changes this default, lanes keep
#: reporting this one until someone updates the constant, which is the visible half of the
#: trade: a stale device string is a compatibility question, an invented one is a support
#: question.
DEVICE_INFO_PREFIX = "Music/5.0.2/Android/10/Pixel 8/7663314/en-US/en-US"

#: Written into a lane's base directory, in the chroot's own namespace, so the identity
#: survives `docker compose down && up` without touching the Apple device list. Sixteen hex
#: characters because that is the shape `lite` itself writes for `ANDROID_ID`.
DEVICE_ID_FILE = "hub-device-id"


def _host_base_dir(binary: Path, base_dir: Path) -> Path:
    """A lane's base directory as the *host* sees it.

    `--base-dir` is resolved by the launcher after `chroot("./rootfs")`, so the flag's value
    is a path inside the rootfs while everything the hub touches is outside it. The mapping is
    the same one `WrapperSupervisor._twofa_file` performs for the 2FA file, and it is derived
    here rather than guessed because getting it wrong writes the identity to a path the
    launcher never reads -- silently, since nothing fails.
    """
    return binary.parent / "rootfs" / base_dir.relative_to("/")


@dataclass(frozen=True, slots=True)
class LaneSpec:
    """One lane's identity: where it keeps state, where it listens, who it claims to be."""

    index: int
    base_dir: Path
    port: int
    device_info: str | None

    @property
    def id(self) -> str:
        return f"lane{self.index}"


def lane_specs(
    settings: Settings, *, identity_root: Path | None = None
) -> list[LaneSpec]:
    """The lanes `settings` asks for, with stable identities for all but the first.

    `identity_root` exists for tests: it defaults to the place the launcher will actually read
    from, and a test that had to write there would be writing into an image layout.
    """
    lanes: list[LaneSpec] = []
    count = max(1, settings.wrapper_lanes)
    # The client's baked `[instance] url` names `wrapper_port`, so with lanes that port belongs
    # to the router and every lane moves one above it. With a single lane there is no router and
    # the lane keeps the port it has always had -- which is what makes `N=1` identical rather
    # than merely equivalent.
    offset = 1 if count > 1 else 0
    for index in range(count):
        if index == 0:
            # Untouched *identity*: the historical base directory, and no `--device-info`.
            lanes.append(
                LaneSpec(
                    index=0,
                    base_dir=settings.wrapper_base_dir,
                    port=settings.wrapper_port + offset,
                    device_info=None,
                )
            )
            continue
        base_dir = settings.wrapper_base_dir.with_name(
            f"{settings.wrapper_base_dir.name}-{index}"
        )
        port = settings.wrapper_port + offset + index
        lanes.append(
            LaneSpec(
                index=index,
                base_dir=base_dir,
                port=port,
                device_info=_device_info_for(
                    index,
                    base_dir,
                    # The hook is a *root*, not a path: each lane gets its own directory under
                    # it. Handing every lane the same directory would give them one identity
                    # and quietly rebuild the single-device bug this module exists to avoid.
                    (identity_root / base_dir.name)
                    if identity_root is not None
                    else _host_base_dir(settings.wrapper_binary, base_dir),
                ),
            )
        )
    return lanes


def _device_info_for(index: int, base_dir: Path, host_base: Path) -> str:
    """The full nine-field device string for a lane, generated once and then reused.

    Generated rather than derived: a hash of the lane index would be reproducible from the
    repository, so two deployments configured the same way would present the same device, and
    a hash of the account would collapse every lane back into one. Randomness is what makes
    two lanes two devices.
    """
    path = host_base / DEVICE_ID_FILE
    try:
        existing = path.read_text(encoding="utf-8").strip()
    except FileNotFoundError:
        existing = ""
    if not existing:
        existing = secrets.token_hex(8)
        # The launcher creates `<base-dir>` itself, after `chroot`; the hub has to create it
        # here because the identity must exist *before* the lane is started. A failure here is
        # the wrapper data volume not being mounted, and it is worth failing on now: the
        # alternative is a lane that starts, works, and is silently the same device as its
        # sibling -- which shows up as "parallelism does nothing", not as an error.
        try:
            host_base.mkdir(parents=True, exist_ok=True)
            path.write_text(existing + "\n", encoding="utf-8")
        except OSError as exc:
            raise RuntimeError(
                f"cannot record lane {index}'s device identity at {path}: {exc}. That path is "
                f"inside the wrapper rootfs ({host_base.parents[2]}), so this usually means the "
                f"wrapper data volume is not mounted. A lane without a recorded identity cannot "
                f"be a separate device from its siblings, so this is refused rather than "
                f"started as a duplicate."
            ) from exc
    return f"{DEVICE_INFO_PREFIX}/{existing}"


def idle_lane_warning(settings: Settings) -> str | None:
    """Say so when the configuration asks for more lanes than the pool can keep busy.

    `AMD_RIP_CONCURRENCY` is the number of workers in the hub's **single** pool, not a
    per-device number: the rip path has no notion of a lane (`WrapperClient` is one
    process-wide singleton behind one URL), so n lanes do not multiply the concurrency. What
    the router does is spread those workers across lanes.

    The consequence is the kind of failure this repository keeps having to make visible: ask for
    four lanes, leave the concurrency at 4 (or lower), and everything works -- downloads just
    never use more than that many lanes at once, so the extra devices sit idle and the account
    slots they consume buy nothing. It is not an error (there are legitimate reasons to have
    spare lanes), so it is a log line rather than a refusal.
    """
    lanes = settings.wrapper_lanes
    concurrency = settings.rip_concurrency
    if lanes <= concurrency:
        return None
    idle = lanes - concurrency
    return (
        f"AMD_WRAPPER_LANES={lanes} but AMD_RIP_CONCURRENCY={concurrency}: at most "
        f"{concurrency} track(s) rip at once, so {idle} lane(s) will sit idle and the Apple "
        f"device slots they hold buy nothing. AMD_RIP_CONCURRENCY is the whole hub's "
        f"concurrency, not one device's -- raise it to at least {lanes} to use every lane."
    )


def router_port(settings: Settings) -> int:
    """The port the client's baked `[instance] url` names, i.e. where lanes are multiplexed."""
    return settings.wrapper_port


class WrapperPool:
    """Every lane, presenting the single-wrapper surface the rest of the hub already speaks.

    The delegation is deliberate: `running`, `status()`, `start()`, `stop()`, `login()` and
    `submit_2fa()` mean exactly what they meant with one wrapper, so `N=1` is not a special
    case anywhere else in the hub -- the ready-made readiness machinery
    (`observe_readiness`), the scheduler's probe, the guard task and the API all keep working
    untouched. What is genuinely new is only ever reached when there is more than one lane:
    `lanes`, `lane(i)`, and the per-lane halves of the API.
    """

    def __init__(
        self,
        specs: Iterable[LaneSpec],
        *,
        binary: Path,
        host: str,
        log_sink,
        router_port: int | None = None,
        **supervisor_kwargs: object,
    ) -> None:
        self._specs = list(specs)
        # With one lane there is nothing to disambiguate, and a prefix would change the format
        # of log lines every existing deployment already greps. The prefix appears when it
        # earns its place: the moment a second lane exists.
        prefix = len(self._specs) > 1
        # Kept for the pool's own lines: a lane that fails to start is reported here, because
        # `startup_error` is a single hub-wide field and cannot speak for one lane out of n.
        self._log_sink = log_sink
        #: Where lanes are multiplexed for the client, when they are. `None` is the single-lane
        #: deployment, where the lane *is* the endpoint.
        self._router_port = router_port
        self._lanes = [
            WrapperSupervisor(
                binary=binary,
                base_dir=spec.base_dir,
                host=host,
                port=spec.port,
                device_info=spec.device_info,
                log_sink=_lane_sink(log_sink, spec, prefix=prefix),
                # A lane is expected to boot with no account: that is what the per-lane login
                # box is for, and it only exists while the lane runs. With a single lane the
                # historical contract is kept instead -- `start()` raises and leaves no child,
                # so the page can offer a retry -- because that is the deployment everyone
                # already has, and "identical for N=1" was the bar this was built to.
                keep_running_without_account=prefix,
                **supervisor_kwargs,
            )
            for spec in self._specs
        ]

    # -- the single-wrapper surface ------------------------------------------
    @property
    def lanes(self) -> list[WrapperSupervisor]:
        return list(self._lanes)

    @property
    def specs(self) -> list[LaneSpec]:
        return list(self._specs)

    def lane(self, index: int) -> WrapperSupervisor:
        return self._lanes[index]

    @property
    def ripping_lane(self) -> WrapperSupervisor:
        """The lane the un-suffixed API talks to.

        Zero, always. With one lane there is nothing else it could be, and with several the
        un-suffixed endpoints stay useful as "the primary" rather than becoming ambiguous.
        """
        return self._lanes[0]

    @property
    def running(self) -> bool:
        """Any lane up. Rip traffic is routed to whichever lane can serve it, so one is enough."""
        return any(lane.running for lane in self._lanes)

    @property
    def servable(self) -> bool:
        """Any lane both up and free of a fatal Apple-side condition."""
        return any(getattr(lane, "servable", lane.running) for lane in self._lanes)

    @property
    def failure(self):
        """The retained fatal reason, but only when *no* lane can serve.

        One lane's device limit is not the deployment's state while a sibling is serving, and
        saying so on the aggregate card would send the operator to fix an account that is not
        the one failing. Per-lane facts stay in `GET /api/wrapper/lanes`.
        """
        if self.servable:
            return None
        for lane in self._lanes:
            failure = getattr(lane, "failure", None)
            if failure is not None:
                return failure
        return None

    @property
    def failure_detail(self) -> str:
        if self.servable:
            return ""
        for lane in self._lanes:
            detail = getattr(lane, "failure_detail", "")
            if detail:
                return detail
        return ""

    @property
    def device_id(self) -> str | None:
        """Always `None` for a pool: a device id belongs to one lane, and there is no single
        one for the deployment. The lane listing carries each lane's own value."""
        return None

    @property
    def adopted(self) -> bool:
        return self.ripping_lane.adopted

    @property
    def pid(self) -> int | None:
        """The pid of the one wrapper, or `None` when there is more than one.

        With lanes there is no single process for a deployment of n, and reporting lane 0's
        pid under a card that describes them together is the kind of half-true number this
        repository keeps having to remove: it is right until lane 0 restarts, and then it names
        a process that does not exist. The per-lane pids are in `GET /api/wrapper/lanes`.
        """
        if len(self._lanes) > 1:
            return None
        return self._lanes[0].pid

    @property
    def bound_port(self) -> int | None:
        """The port a *client* of this deployment talks to.

        With lanes that is the router's, not any lane's: the client's `[instance] url` names
        the router, and lane 0 listens one above it. Returning lane 0's port -- which is what
        this did -- put a number on the page that the client never uses.
        """
        if self._router_port is not None:
            return self._router_port
        return self._lanes[0].bound_port

    async def start(self) -> None:
        """Start every lane at once.

        Concurrently, not in turn: a lane with no account waits out its whole startup budget
        (~60 s) before reporting that, and N of those in sequence would exceed the container's
        `start_period` -- which turns a correct boot into a restart loop.
        """
        results = await asyncio.gather(
            *(lane.start() for lane in self._lanes), return_exceptions=True
        )
        failures = [r for r in results if isinstance(r, BaseException)]
        if not failures:
            return
        # One lane failing is not the deployment failing: the pool is still serving, and the
        # other lanes can still download. Raising here would put "the wrapper did not start" on
        # a page where one lane is answering perfectly, and `startup_error` is a single field --
        # so it would speak for a lane that is fine. Every failure is logged with its lane
        # instead, and the exception is only raised when nothing came up at all.
        for spec, result in zip(self._specs, results, strict=True):
            if isinstance(result, BaseException):
                self._log_sink(f"[{spec.id}] did not start: {result}")
        if any(lane.running for lane in self._lanes):
            return
        # Report the first failure with the lane named, because "the wrapper did not start"
        # with several lanes is not an actionable sentence. The rest are not lost -- each lane
        # keeps its own failure state, and `/api/wrapper/lanes` reports every lane rather than
        # only this one -- but the exception a caller sees can only carry one.
        for spec, result in zip(self._specs, results, strict=True):
            if isinstance(result, BaseException):
                raise SupervisorError(
                    f"{spec.id} ({spec.port}) failed to start: {result}"
                ) from result

    async def stop(self) -> None:
        await asyncio.gather(
            *(lane.stop() for lane in self._lanes), return_exceptions=False
        )

    async def wait_until_unavailable(self) -> Readiness:
        """Wait until **every** lane is unavailable, and say what the last one reported.

        A pool is not lost while one lane can still serve; treating one lane's death as the
        pool's would cancel a rip that is running happily on another.

        **The return value is not decoration.** The scheduler's guard calls this and reads
        `.kind` off the answer to decide whether to cancel an in-flight rip
        (`scheduler._wait_for_wrapper_loss`). Returning `None` there is not a missing nicety: it
        is an `AttributeError` inside the guard, raised for every track being ripped, which is
        how a whole queue failed at once with `'NoneType' object has no attribute 'kind'`.
        """
        while True:
            verdicts = await asyncio.gather(
                *(lane.wait_until_unavailable() for lane in self._lanes)
            )
            # Re-checked, not assumed. `asyncio.Event` has already returned to the lanes that
            # were down when this wait started, so a lane that came back in the meantime is
            # counted by nothing -- and the guard would cancel rips against a stale `down` for
            # a deployment that is serving. Waiting again is safe: the lanes that are still up
            # block this loop, and the ones that are down return immediately but `servable`
            # keeps the loop from spinning for ever.
            if not self.servable:
                break
        # The first verdict that actually claims the lane is gone. Every one of them has, by
        # the time `gather` returns -- the loop above cannot finish otherwise -- so this is
        # only about which sentence the parked job carries.
        for verdict in verdicts:
            if verdict is not None and verdict.kind in {"down", "unreachable", "fatal"}:
                return verdict
        return verdicts[0]

    async def status(self) -> dict:
        """The aggregate `/status` payload: the union of what the answering lanes report.

        A union rather than a single lane's answer, because the readiness gate reads `regions`
        to decide "can this deployment download anything", and with several lanes the answer is
        "yes" if any lane has regions. Storefronts are per account, so lanes are expected to
        report the same set; a union costs nothing then and is still true when they differ.

        **A gated lane is not asked.** A device-limited lane still answers `/status` from its
        cached storefronts, and including it would let the aggregate claim `serving` for a
        deployment whose only lane with an account cannot serve a single track.
        """
        servable = [lane for lane in self._lanes if getattr(lane, "servable", lane.running)]
        payloads = await asyncio.gather(
            *(lane.status() for lane in servable),
            return_exceptions=True,
        )
        regions: list[str] = []
        answered = False
        first_error: BaseException | None = None
        for payload in payloads:
            if isinstance(payload, BaseException):
                first_error = first_error or payload
                continue
            answered = True
            for region in payload.get("regions") or ():
                if region not in regions:
                    regions.append(region)
        if not answered:
            # Nothing answered: this is `unreachable`, and `observe_readiness` is what turns
            # that into a verdict. Raising the first error keeps the detail the caller shows.
            raise first_error or SupervisorError("no wrapper lane answered /status")
        return {"regions": regions}

    async def login(self, username: str, password: str, *, lane: int = 0):
        return await self._lanes[lane].login(username, password)

    async def submit_2fa(self, challenge_id: str, code: str, *, lane: int | None = None):
        return await self._lanes[0 if lane is None else lane].submit_2fa(challenge_id, code)

    async def restart(self, *, lane: int = 0) -> None:
        target = self._lanes[lane]
        await target.stop()
        await target.start()

    async def lane_readiness(self) -> list[Readiness]:
        """Every lane's verdict, for the operator and the UI. Never used as a gate."""
        return list(
            await asyncio.gather(*(observe_readiness(lane) for lane in self._lanes))
        )


def _lane_sink(log_sink, spec: LaneSpec, *, prefix: bool):
    """Prefix a lane's log lines with its id, when there is more than one lane.

    Without it every line from every lane arrives in one pane and a crash is unattributable --
    the difference between "the wrapper restarted" and "lane 2 restarted, and it was the one
    with the account". Without it *with a single lane* the prefix is noise that changes a
    format operators' own `grep`s match, so it stays absent until a second lane exists.
    """
    if not prefix:
        return log_sink
    return lambda line: log_sink(f"[{spec.id}] {line}")