"""One library walk per `run_pool` pass, and none at all for a pass with nothing to run.

`_PassScan` in `hub/scheduler.py` turns a measurement into a rule: `scan_roots` costs 59 ms on
a 20,000-track library, a 20-track album used to pay it 20 times to answer 20 questions about
one unchanged tree (1.18 s against 57 ms), and the walk is I/O-bound against a real drive so
the ratio grows with the number of album directories. So these tests pin the two halves of the
fix that are not the arithmetic:

- **the sharing happens at all** -- one walk for a pass of several jobs. This is the
  regression test: the assertion is the call count, so a reintroduced per-job walk fails here
  instead of hiding in a timing nobody measures.
- **the scan stays lazy** -- zero walks for a pass with nothing claimable. `run_pool` is also
  the idle loop's "is there anything to do?" question, called on every `IDLE_POLL_SECONDS`
  including while every job is `waiting` on a wrapper that is not ready, so an eager scan at
  the top of `run_pool` would put a full library walk into every idle tick.

The two edges of the design get a test as well, because both are things a reader will
question. The `None` path: a direct `_execute(state, job)` call -- what a test, or an
operator's one-shot, actually does -- still takes its own walk and still sees the file, so the
shared scan is an optimisation *of a pass* and not a change to the dedup rule. And the one
semantic cost: two jobs in a pass are checked against the tree as it looked when the first of
them needed it, so a file written mid-pass is invisible to a later job of that same pass --
while the next pass sees it, which is what the second half of that test establishes.

Nothing here fakes the walk. The trees are built on disk from the `library` fixture and
`scan_roots` really walks them, so "one walk" counts the real function; the patch is on the
module attribute that `hub.scheduler` imports *inside* the two functions that use it, so the
shared scan and the per-call fallback are both covered by one `setattr`. The ripper is a
`FakeRipper`, so no transport, no wrapper and no download is involved.
"""

from __future__ import annotations

from pathlib import Path

from web_support import ALBUM_URL, FakeRipper, FakeWebAPI

from hub import library_scan
from hub.jobs import Leaf
from hub.scheduler import _execute, run_pool
from hub.state import HubState


# --------------------------------------------------------------------------- #
# Helpers
# --------------------------------------------------------------------------- #
def _leaf(
    adam_id: str,
    *,
    title: str | None = None,
    album: str = "Pass Album",
    artist: str = "Pass Artist",
) -> Leaf:
    """A leaf for a track that is not on disk unless a test puts it there.

    `album` and `title` are what the duplicate check is *asked about*: the album name is
    compared against the album directory's name and the rendered file name is compared against
    the track keys, so a test that wants a hit has to control both. The default album is one
    the `library` fixture does not contain, so a bare `_leaf(...)` is always "not downloaded
    yet" and every walk a test counts is a walk it asked for.
    """
    return Leaf(
        adam_id=adam_id,
        title=title if title is not None else f"track {adam_id}",
        album_name=album,
        artist_name=artist,
        codec="alac",
        language="ja",
        url=ALBUM_URL,
        storefront="jp",
    )


def _enqueue(state: HubState, leaves: list[Leaf]) -> list[int]:
    """Create one queued row per leaf and register the leaf for it.

    The registry is filled directly rather than through `POST /api/jobs` on purpose. A row
    created here has no expansion behind it, so `_leaf_for` would re-expand the parent URL --
    a fake `WebAPI` call and an `asyncio.to_thread` hop that have nothing to do with the walk
    under test. `state.leaves` is the registry the enqueue handler fills anyway, so this is
    the same seam with the catalogue taken out.

    `create_batch` folds a leaf whose `(adam_id, codec)` is already queued into the existing
    row, which would silently give a test fewer jobs than it asked for, so the lengths are
    asserted instead of assumed.
    """
    result = state.jobs.create_batch(ALBUM_URL, "album", leaves, force=False)
    assert len(result.created) == len(leaves), (
        f"asked for {len(leaves)} rows and got {len(result.created)} created / "
        f"{len(result.deduplicated)} deduplicated: two leaves in one test shared a "
        f"(adam_id, codec) key and folded into one row"
    )
    for job_id, leaf in zip(result.created, leaves, strict=True):
        state.leaves.put(job_id, leaf)
    return result.created


def _counting_scan(monkeypatch) -> list[tuple[str, ...]]:
    """Count every `scan_roots` walk, still perform it, and record the roots asked for.

    Patched on `hub.library_scan.scan_roots` because that is the name the two callers import
    *inside* their own bodies -- `_PassScan.get` and `_find_duplicate`'s `None` fallback -- so
    a single `setattr` covers the shared pass scan and the per-call path. Patching one of
    `hub.scheduler`'s names instead would miss the other, and the count would then be a
    statement about which import path the test happened to reach.

    Each entry is the roots the walk was given rather than a bare tally, so a test that expects
    exactly one walk can also say it was the configured library root and not, say, an empty
    tuple from a settings object the test forgot to wire.
    """
    walks: list[tuple[str, ...]] = []
    real = library_scan.scan_roots

    def counting(roots):
        requested = roots if isinstance(roots, (list, tuple)) else (roots,)
        walks.append(tuple(str(root) for root in requested))
        return real(roots)

    monkeypatch.setattr(library_scan, "scan_roots", counting)
    return walks


class _WritingRipper(FakeRipper):
    """A ripper that leaves behind the file it "downloaded", and downloads nothing.

    The duplicate check is a statement about a tree, so the only honest way to test what one
    job's write does to a later job's check is to let a job write. A real rip is minutes of
    transport in another process; this writes the zero-byte file the scheduler *would* have
    found, at the path `render_song_filename` names, and counts how many it wrote -- the count
    is what says whether a job was skipped or ripped.
    """

    def __init__(self, web_api, *, target: Path) -> None:
        super().__init__(web_api)
        self.target = target
        self.writes = 0

    async def run_song(self, leaf, *, force: bool) -> None:
        self.in_flight += 1
        self.peak_in_flight = max(self.peak_in_flight, self.in_flight)
        self.songs.append((leaf, force))
        try:
            self.target.parent.mkdir(parents=True, exist_ok=True)
            self.target.write_bytes(b"")
            self.writes += 1
        finally:
            self.in_flight -= 1


def _record_library_frames(state: HubState, monkeypatch) -> list[dict]:
    """Record every `library` frame the broker is asked to publish, and publish it anyway.

    The warning is a message to a browser, so the assertion surface is the message. A spy in
    front of `publish` keeps the real fan-out (a test that broke delivery would be a different
    bug) and lets the test count what a subscriber would have seen, in order, without opening a
    WebSocket whose own replay semantics would then be part of the test.
    """
    frames: list[dict] = []
    real_publish = state.broker.publish

    def publish(channel: str, data: dict) -> None:
        if data.get("kind") == "library":
            frames.append(data)
        real_publish(channel, data)

    monkeypatch.setattr(state.broker, "publish", publish)
    return frames


# --------------------------------------------------------------------------- #
# The sharing: one walk per pass
# --------------------------------------------------------------------------- #
async def test_one_pass_walks_the_library_once(running, library, monkeypatch):
    """A pass of four jobs walks the library once, not once per job.

    This is the regression test for the 20x fix, and the count is the whole assertion: four
    jobs, each needing a duplicate check, and `scan_roots` called exactly once for the pass.
    Revert `_worker`/`_execute`/`_filesystem_duplicate` to the per-job walk -- or drop the
    `_PassScan` that `run_pool` builds -- and the same pass calls it four times, which is
    precisely the 1.18 s-per-album behaviour `_PassScan`'s docstring measures. A timing test
    would have to be far slower to see that reliably; the call count is direct.

    The four claims are made before the first walk finishes (the walk is awaited on a worker
    thread), so all four workers really do arrive at `get` while the scan is still `None`. That
    makes this count pin the lock as well as the sharing: with the `_scan is None` fast path
    but no lock, two workers both enter `asyncio.to_thread` and the count is 2 or more even
    though no job walked on its own behalf.

    `rip_concurrency` is set to the number of jobs rather than left to the default, so the test
    cannot quietly become a one-worker pass in which the sharing would be indistinguishable
    from a serial queue.
    """
    state = running.state
    state.settings = state.settings.model_copy(update={"rip_concurrency": 4})
    # Driving the pool directly bypasses the scheduler's readiness gate, so the wrapper is put
    # into the state a rip needs; a stopped one would park every job instead of running it --
    # and the count of *done* rows is what says each job really reached its dedup check.
    await state.supervisor.start()
    walks = _counting_scan(monkeypatch)

    jobs = _enqueue(state, [_leaf(n) for n in ("1", "2", "3", "4")])

    assert await run_pool(state) == len(jobs), (
        f"the pass ran {len(jobs)} claimable jobs and reported otherwise; the walk count "
        f"below only means something if every one of them reached its duplicate check"
    )

    assert len(walks) == 1, (
        f"{len(walks)} library walks for ONE pass of {len(jobs)} jobs. Each walk is a full "
        f"`os.walk` of every root -- 59 ms on the real library, and I/O-bound against the "
        f"drive so worse than that in place -- which is the per-job cost `_PassScan` exists "
        f"to remove: one 20-track album paid it 20 times to ask 20 questions about one "
        f"unchanged tree"
    )
    assert walks[0] == (str(library),), (
        f"the one walk was asked for {walks[0]}, not the configured library root: a scan of "
        f"the wrong roots is one walk that answers nothing"
    )
    statuses = {job.id: job.status for job in state.jobs.list()}
    assert set(statuses.values()) == {"done"}, (
        f"every job of the pass has to have run for the count to describe the pass: {statuses}"
    )


async def test_a_pass_does_not_scan_when_nothing_needs_it(running, monkeypatch):
    """A pass with nothing claimable walks the library zero times.

    `run_pool` is not only the work loop; it is also what the scheduler calls every
    `IDLE_POLL_SECONDS` to answer "is there anything to do?". A hub with an empty queue, or one
    whose every job is parked `waiting` on a wrapper that is not ready, calls it forever. An
    eager scan at the top of `run_pool` would therefore walk every library root once per idle
    tick -- on the real library, 0.09 s of `os.walk` a second, for ever, to answer a question
    nobody asked -- which is exactly why the scan is built on the first job that needs it
    rather than when the pass starts.

    Both shapes are checked, because they are different code paths to the same zero: there is
    no row at all, and there is a row that `claim_next` will not hand out. The second is the
    one the class docstring calls out by name, and the one a pool is most often woken for while
    the wrapper is down.
    """
    state = running.state
    walks = _counting_scan(monkeypatch)

    assert await run_pool(state) == 0, "an empty queue has no job to run"
    assert walks == [], (
        f"an empty pass walked the library {len(walks)} time(s). `run_pool` runs on every "
        f"idle tick, so this is a full `os.walk` of the library per IDLE_POLL_SECONDS for a "
        f"hub with nothing to do"
    )

    parked = _enqueue(state, [_leaf("1"), _leaf("2")])
    for job_id in parked:
        state.jobs.mark(job_id, "waiting")
    assert await run_pool(state) == 0, "a `waiting` job is not claimable, so nothing ran"
    assert walks == [], (
        f"a pass whose only rows were `waiting` walked the library {len(walks)} time(s); this "
        f"is the state an idle hub sits in while the wrapper is not ready, and the scan has "
        f"to stay lazy or that wait becomes a library walk per second"
    )


# --------------------------------------------------------------------------- #
# The `None` path: a direct call is still strict
# --------------------------------------------------------------------------- #
async def test_a_direct_execute_call_still_walks(running, library, monkeypatch):
    """`_execute(state, job)` with no pass scan takes its own walk, and the walk is used.

    `pass_scan=None` is not an internal shorthand for "skip the check" -- it is the path a test
    or an operator's one-shot takes when it drives `_execute` directly, and it has to keep the
    behaviour the scheduler had before the pass scan existed: one walk, and a job whose file is
    already on disk is skipped rather than ripped. Both halves are asserted, because either one
    alone can be satisfied by a call that does not check anything: a walk count of 1 with a
    `done` row would mean the scan was taken and thrown away, and a `skipped` row with no walk
    would mean the answer came from somewhere else.

    The failure this guards against is the tempting simplification -- treating `None` as "no
    scan, so no duplicate possible" -- which would make every direct caller (and every
    `run_one`, if it ever forgot to thread a pass scan) re-download the whole library while
    every test that drives the API stayed green.
    """
    state = running.state
    await state.supervisor.start()
    # The rendered name `FakeRipper.render_song_filename` produces for `_leaf("1")` is
    # `1-01 track 1.m4a`; the file below is that name in an album directory the leaf names, so
    # the walk can only answer "already there".
    album_dir = library / "a" / "Pass Album"
    album_dir.mkdir(parents=True)
    (album_dir / "1-01 track 1.m4a").write_bytes(b"")
    walks = _counting_scan(monkeypatch)

    [job_id] = _enqueue(state, [_leaf("1")])
    job = state.jobs.claim_next()
    assert job is not None and job.id == job_id, (
        f"the job was not claimable, so this test would be asserting about no call at all: "
        f"{job}"
    )

    await _execute(state, job)

    assert len(walks) == 1, (
        f"a direct `_execute` call walked the library {len(walks)} time(s); the `None` path is "
        f"one walk per call and is what keeps a hand-driven job as strict as it was before the "
        f"pass scan existed"
    )
    assert state.jobs.get(job_id).status == "skipped", (
        f"job {job_id} is {state.jobs.get(job_id).status!r}, not 'skipped': the walk happened "
        f"but its answer was not used, so a file that is already on disk was downloaded again"
    )


# --------------------------------------------------------------------------- #
# The semantic cost of sharing, stated rather than discovered
# --------------------------------------------------------------------------- #
async def test_the_shared_scan_sees_the_tree_as_of_the_first_job(running, library, monkeypatch):
    """A file written by one job of a pass is not seen by a later job of the same pass.

    This is the one behaviour the sharing *changes*, and it is pinned here rather than left to
    be discovered. Two jobs with the same album and the same rendered track name are queued
    together: the first is checked against the tree, rips, and writes the file; the second is
    checked against the same scan -- the tree as it looked before the first job wrote anything
    -- so it does not find the file and rips too. One worker (`rip_concurrency=1`) makes that
    order unambiguous: the first job has finished writing before the second is even claimed, so
    a per-job walk would have seen the file and skipped the second.

    **The comparison is the point, and it is why the test can fail.** Revert to a walk per job
    and this pass writes one file instead of two, because the second job's walk sees the first
    job's work. Under the shared scan the write of job A is invisible to job B by construction.

    **The second pass is what keeps the claim honest.** If the file were invisible because the
    dedup check was broken, the third job's pass would rip as well. It is skipped instead, which
    says the shared scan is a picture of the tree from the start of *that* pass and not a lost
    update: the next scope is a new pass, a new scan, and the file is found.

    The cost is accepted for the reasons `_PassScan`'s docstring gives -- a pass is one album or
    a hand-pressed start, upstream writes each track into its own directory, and
    `find_duplicate` requires an album-scope match before a title counts, so the only case that
    can change an answer is a sibling track of the same album landing inside the window, and
    `force` is the flag that exists for wanting a fresh look. Pinning the cost here means a
    future change to the sharing has to decide about it deliberately.
    """
    state = running.state
    state.settings = state.settings.model_copy(update={"rip_concurrency": 1})
    await state.supervisor.start()
    # The path is what `render_song_filename` names for the leaf below, and the directory is the
    # album directory the leaf's `album_name` matches.
    target = library / "a" / "Mid Pass" / "1-01 track 1.m4a"
    ripper = _WritingRipper(FakeWebAPI(), target=target)
    state.ripper = ripper
    walks = _counting_scan(monkeypatch)

    _enqueue(state, [_leaf("1", title="track 1", album="Mid Pass"), _leaf("2", title="track 1",
                                                                       album="Mid Pass")])

    assert await run_pool(state) == 2, "both jobs were claimable, so both have to have run"
    assert len(walks) == 1, (
        f"{len(walks)} walks for one pass; the property under test is that the second job is "
        f"checked against the FIRST job's scan, which is only true if there was one scan"
    )
    assert ripper.writes == 2, (
        f"only {ripper.writes} of the two jobs ripped. The second job's check saw the file the "
        f"first job wrote, so it was skipped -- which means the two jobs did NOT share a scan "
        f"and the pass walked the tree a second time"
    )
    assert target.exists(), "the first job's write is what makes the second job's miss meaningful"

    [third] = _enqueue(state, [_leaf("3", title="track 1", album="Mid Pass")])
    assert await run_pool(state) == 1
    assert state.jobs.get(third).status == "skipped", (
        f"job {third} is {state.jobs.get(third).status!r} in the next pass, where a fresh scan "
        f"has to find the file both earlier jobs wrote: a mid-pass write is invisible to the "
        f"pass it happened in, not for ever"
    )
    assert ripper.writes == 2, (
        f"a new pass ripped the file the previous pass wrote, which is the dedup check losing "
        f"an update rather than sharing a scan: {ripper.writes} writes"
    )


# --------------------------------------------------------------------------- #
# The degraded-root warning: once per changed set, not once per job
# --------------------------------------------------------------------------- #
async def test_the_degraded_warning_is_emitted_once_per_pass(running, settings, tmp_path,
                                                             monkeypatch):
    """A pass over several jobs publishes the library warning at most once.

    An unreadable root must be loud -- `loose` dedup against the surviving roots still works,
    so the failure mode without a warning is a quiet re-download of everything that lived on a
    missing drive. But "loud" is a state, not a tick: the frame tells every open tab which roots
    are unavailable, and a pass of three jobs repeating the same frame three times would make
    that banner flicker for no new information. `_warn_degraded` is idempotent per *changed set*
    for exactly that reason, and this pins both halves of the rule.

    **At most once per pass.** Three jobs, one degraded root, one frame: `_warn_degraded` runs
    on the shared scan once, and the second pass over two more jobs publishes nothing, because
    the set did not change. Remove the `current == state.degraded_roots` guard and the count
    becomes three (every job would announce the same set), which is the noise this rules out.

    The set recorded on `state` is asserted as well, because it is the memory the second pass
    depends on: with a degraded root the warning is not a one-shot at start-up, so a hub that
    came up before the drive was unplugged still gets it on the next pass.
    """
    state = running.state
    await state.supervisor.start()
    missing = tmp_path / "not-mounted"
    settings.library_roots = [*settings.library_roots, missing]
    frames = _record_library_frames(state, monkeypatch)

    _enqueue(state, [_leaf("1"), _leaf("2"), _leaf("3")])

    assert await run_pool(state) == 3
    assert len(frames) == 1, (
        f"{len(frames)} library warning(s) for one pass of three jobs. The frame describes a "
        f"state -- which roots cannot be read -- and repeating it per job tells a user nothing "
        f"new while making the banner flash at the speed of the queue: {frames}"
    )
    assert frames[0]["degraded_roots"] == [str(missing)], (
        f"the warning named {frames[0]['degraded_roots']}, not the root that could not be "
        f"read: an operator who is told to check the wrong drive is exactly as badly served as "
        f"one who is told nothing"
    )
    assert state.degraded_roots == (str(missing),), (
        f"the change was not recorded on the state ({state.degraded_roots!r}), so the next pass "
        f"cannot tell that it has already been announced"
    )

    _enqueue(state, [_leaf("4"), _leaf("5")])
    assert await run_pool(state) == 2
    assert len(frames) == 1, (
        f"the second pass published the warning again although the unreadable-root set had not "
        f"changed: {len(frames)} frames. A warning that repeats on an unchanged state is the "
        f"same frame re-sent, and it is what makes an operator stop reading the banner"
    )