"""Mutation-check the invariants added in fix round 1.

The round-1 lesson was that two of the deployment's assertions could not fail: `user:` in
compose and a `sed` with no `grep` after it. So every new invariant gets a mutation here, and
a mutation that survives is a gap in the test rather than a fact about the deployment.

Four traps are built into this harness because each one bit an earlier run of it:

* **A rotted pattern is not a survivor.** When the code moves out from under a mutation the
  replacement matches nothing, and the old harness appended that to `survivors` -- a red that
  can never go green, which teaches a reader to ignore red. It now has its own category
  (`stale`) and its own message: a stale pattern is a broken check, a survivor is a gap in the
  test. `--check-patterns` answers the same question without running pytest, so rot is a
  five-second check instead of a twenty-minute one.
* **The mutation is in the working tree, in place.** Nothing else may be editing the tree
  while a campaign runs, so the campaign refuses to start on a dirty one: a failure over
  somebody else's edits cannot be attributed, and this tool's own leftovers would look like
  the operator's work.
* **Restoration must survive the kill.** A timed-out run once left `M
  hub/hub/web/templates/library.html` for the next person to `git checkout --`. The bytes are
  read once, before mutating, and written back from `finally`, from SIGINT/SIGTERM handlers
  and from `atexit`.
* **Not the caller's CWD.** The sibling probes (`build_gate.py`, `acceptance_check.py`) are
  run from `hub/`; resolving these paths against the CWD died on `FileNotFoundError` there.
  Everything hangs off `Path(__file__).resolve().parents[2]`, and the suite is launched from
  `<root>/hub`, so both CWDs behave identically.

What keeps the campaign slow, and why it stays one mutation per run, is documented at
`_run_suite`; the mutation list itself is deliberately a plain dict of text replacements.
"""
from __future__ import annotations

import argparse
import atexit
import os
import signal
import subprocess
import sys
from pathlib import Path

# `<root>/hub/deploy/mutation_check.py` -> the directory that holds `Dockerfile` and `hub/`.
# Deliberately not the CWD: the deploy notes list this beside probes that are run from `hub/`,
# and a path that only resolves from one of them is a check that fails for the wrong reason.
ROOT = Path(__file__).resolve().parents[2]
HUB = ROOT / "hub"

D = ROOT / "Dockerfile"
C = ROOT / "compose.yaml"
DI = ROOT / ".dockerignore"
ENV = ROOT / ".env.example"
DEDUP = ROOT / "hub/hub/dedup.py"
APP = ROOT / "hub/hub/app.py"
SCHEDULER = ROOT / "hub/hub/scheduler.py"
SCAN = ROOT / "hub/hub/library_scan.py"
LIBAPI = ROOT / "hub/hub/api/library.py"
API_INIT = ROOT / "hub/hub/api/__init__.py"
TMPL = ROOT / "hub/hub/web/templates/library.html"
SUPERVISOR_TEST = ROOT / "hub/tests/test_supervisor.py"

# One full suite per mutation, and a mutation that breaks an early test ends it there (`-x`).
# 900 s is the widest the slowest observed full run needs with the vendor tree in place.
SUITE_TIMEOUT_SECONDS = 900

MUTATIONS = {
    # -- the assigned fix -----------------------------------------------------
    # `_skip_reason` moved to `hub/scheduler.py` with the scheduler split; aimed at `app.py`
    # this mutation no longer applied and was reported as a survivor.
    "resolved[] back to matched[] in skip_reason": (
        SCHEDULER, lambda t: t.replace("'|'.join(hit.resolved)", "'|'.join(hit.matched)")),
    "resolved stops being populated": (
        DEDUP, lambda t: t.replace(
            '        resolved=tuple(sorted(str(scan.roots[c.root_index] / c.relpath) for c in hits)),',
            '        resolved=tuple(),')),
    "resolved drops the root (relpath only)": (
        DEDUP, lambda t: t.replace(
            '        resolved=tuple(sorted(str(scan.roots[c.root_index] / c.relpath) for c in hits)),',
            '        resolved=tuple(sorted(c.relpath for c in hits)),')),
    "resolved left unsorted": (
        DEDUP, lambda t: t.replace(
            '        resolved=tuple(sorted(str(scan.roots[c.root_index] / c.relpath) for c in hits)),',
            '        resolved=tuple(str(scan.roots[c.root_index] / c.relpath) for c in hits),')),
    # -- important 1: the dead patterns -------------------------------------
    "**/*.db back to *.db (root-anchored again)": (
        DI, lambda t: t.replace("**/*.db\n", "*.db\n").replace("**/*.db-wal\n", "*.db-wal\n")
                     .replace("**/*.db-shm\n", "*.db-shm\n")),
    "the **/data/ pattern reverted": (
        DI, lambda t: t.replace("**/data/\n", "data/\n")),
    # -- important 3: PYTHONPATH ---------------------------------------------
    "PYTHONPATH back to /app instead of /app/hub": (
        D, lambda t: t.replace("ENV PYTHONPATH=/app/hub", "ENV PYTHONPATH=/app")),
    "the package moved but PYTHONPATH did not": (
        D, lambda t: t.replace("COPY hub/hub /app/hub/hub", "COPY hub/hub /app/hub/hub/vendored")),
    # -- important 5: the from-source build cost -----------------------------
    # Retired with the warning it guarded. The Dockerfile now builds both trees in its own
    # stages, so a fresh clone *can* build the image and the warning was removed on purpose
    # (see the note above its two `COPY --from` lines); a mutation of text that no longer
    # exists can only ever be reported as a survivor.
    # -- important 6: the per-root count --------------------------------------
    # Labelled for the *file it touches*. An earlier version of this list called the first of
    # these "dropped from the status response" while mutating `api/library.py`, which is the
    # /api/library/scan response -- so a reader could conclude /api/status was never covered.
    # It is covered: `api/__init__.py::_library_summary` is a separate function, and now has
    # its own mutation.
    "per_root dropped from the /api/library/scan response": (
        LIBAPI, lambda t: t.replace('            "per_root": listing["per_root"], ', "")),
    "per_root dropped from /api/status (_library_summary)": (
        API_INIT, lambda t: t.replace('        "per_root": list(scan.per_root()),\n', "")),
    "per_root lost from the library listing (the page reads it)": (
        LIBAPI, lambda t: t.replace('        "per_root": list(scan.per_root()),\n', "")),
    "per_root loses the unreadable root's slot": (
        SCAN, lambda t: t.replace(
            "        counts = [0] * len(self.roots)",
            "        counts = [0] * len(self.reachable)\n        counts = [0] * (len(self.roots) - 1)")),
    "the empty-root warning removed from the page": (
        TMPL, lambda t: t.replace(
            '{%- elif listing.per_root[loop.index0] == 0 -%}\n'
            '                <span class="error-text" role="alert">empty, is this mounted?</span>\n',
            "")),
    "the per-root table removed from the page": (
        TMPL, lambda t: t.replace("album directories", "x")),
    # -- minor 9: the reordering hazard documented where it is read ----------
    # -- round 2 -------------------------------------------------------------
    "resolved given a default so a caller can omit it": (
        DEDUP, lambda t: t.replace(
            "    resolved: tuple[str, ...]\n", "    resolved: tuple[str, ...] = ()\n")),
    "the startup containment check removed": (
        APP, lambda t: t.replace(
            "                validate_download_root(state.ripper_config_path, state.settings.library_roots)\n",
            "")),
    "a host-specific library default reinstated in compose.yaml": (
        C, lambda t: t.replace(
            "source: ${AMD_LIBRARY_HOST:?set AMD_LIBRARY_HOST in .env to the host directory that holds your music library}",
            "source: ${AMD_LIBRARY_HOST:-/home/m/Music/HDD_Music}")),
    "the drive-is-required wording back in .env.example": (
        ENV, lambda t: t.replace(
            "it does not have to be a separate drive",
            "it must be a separate drive")),
    "the album table's path column back to a bare relpath": (
        TMPL, lambda t: t.replace("<code>{{ album.path }}</code>", "<code>{{ album.relpath }}</code>")),
    "the crash-restart test's poll back to 'pid changed'": (
        SUPERVISOR_TEST, lambda t: t.replace(
            'if any("is serving again on" in line for line in lines):',
            "if sup.running and sup.pid not in (None, first):")),

    # Deliberately NOT here: "the boot range in the README collapsed to one run's number".
    # A measurement is not an invariant -- it is a fact about four runs on one host, it cannot
    # be asserted without re-measuring, and a test that pinned a number in a README would only
    # make the number harder to correct. The four measurements are in the report and the range
    # is what the README quotes. Writing a test for it would be the "test that asserts
    # nothing" pattern this file exists to catch.
}

# path -> the exact bytes it had before this run touched it. A bytes copy rather than a
# re-read, because by restoration time the file on disk is the mutated one; and not `git
# checkout`, because restoration has to work with no repository, no index and no shell.
_PENDING: dict[Path, bytes] = {}


def _read(path: Path) -> str:
    """The file's text without newline translation, so a CRLF tree round-trips byte-exactly."""
    return path.read_bytes().decode("utf-8")


def _progress(line: str = "") -> None:
    """Print one progress line, flushed.

    Not a cosmetic `flush`: a campaign runs for twenty minutes and is expected to be
    interrupted now and then, and a SIGTERM'd run whose log is still sitting in the stdio
    buffer reports nothing -- which is exactly the run whose log is needed. The line printed
    *before* a mutation is applied is what says which file the tree was left holding.
    """
    print(line, flush=True)


def _restore_all() -> None:
    """Write every pending file back from the bytes read before it was mutated.

    An entry is dropped only after its write succeeded, so a second call from `atexit` can
    still retry a file the signal handler failed on. Raising is deliberate: a restore that
    could not complete must be louder than the run it interrupted.
    """
    for path in list(_PENDING):
        path.write_bytes(_PENDING[path])
        del _PENDING[path]


def _install_signal_handlers() -> None:
    """Restore the tree, then die by the signal that arrived.

    The re-raise is the point: re-arming the default handler and re-sending the signal keeps
    the exit status at 128+signum, so a wrapper cannot mistake a killed campaign for a failed
    one. `KeyboardInterrupt` is not used for SIGTERM because that would report the run as an
    ordinary failure.
    """

    def abort(signum: int, _frame: object) -> None:
        try:
            _restore_all()
        except OSError as exc:
            # reported, not swallowed: if the tree is still mutated the operator has to know
            # before the process disappears. `finally` below still exits by the signal.
            print(f"restore failed after signal {signum}: {exc}", file=sys.stderr)
        finally:
            signal.signal(signum, signal.SIG_DFL)
            os.kill(os.getpid(), signum)

    for signum in (signal.SIGINT, signal.SIGTERM):
        signal.signal(signum, abort)


def _unclean_paths() -> list[str]:
    """Porcelain status lines, or a refusal when the state cannot be determined at all.

    Untracked files count. The tool mutates tracked files, so an untracked file is not
    something it could damage -- but a tree with one is a tree somebody is working in, and the
    campaign's whole safety argument is that nothing else is running against it.
    """
    result = subprocess.run(
        ["git", "-C", str(ROOT), "status", "--porcelain"],
        capture_output=True,
        text=True,
    )
    if result.returncode != 0:
        raise RuntimeError(
            f"could not read `git status` in {ROOT}: {result.stderr.strip() or result.returncode}"
        )
    return [line for line in result.stdout.splitlines() if line.strip()]


def _run_suite() -> tuple[str, str]:
    """One pytest run over the mutated tree, as (category, detail).

    The categories are not `returncode != 0`, because that is the same mistake that makes a
    rotted pattern look caught: a suite that fails to *start* (a broken lock, a missing
    interpreter, a usage error) also returns non-zero. pytest reports 0 all-clear, 1 test
    failures and 2 a collection error -- a mutation that breaks an import is a mutation the
    suite noticed, so 1 and 2 are both `CAUGHT`; 3, 4 and 5 mean no verdict exists, and those
    are `ERROR`, never a mutation credited with a catch.

    Batching mutations per file was considered and rejected here. A run that applies k
    mutations at once can only prove "not all k survived", and attributing one failure to one
    mutation needs k bisect steps when they fail -- so the cheap case is the one where nothing
    failed, which is exactly the case that does not need a verdict. Per-mutation isolation is
    what makes each line attributable, and attribution is the whole product of this harness.
    """
    try:
        result = subprocess.run(
            ["uv", "run", "--locked", "pytest", "-q", "--no-header", "-x", "-p", "no:cacheprovider"],
            cwd=str(HUB),
            capture_output=True,
            text=True,
            timeout=SUITE_TIMEOUT_SECONDS,
        )
    except subprocess.TimeoutExpired:
        return "ERROR", f"the suite did not finish in {SUITE_TIMEOUT_SECONDS} s"
    if result.returncode == 0:
        return "SURVIVED", ""
    if result.returncode not in (1, 2):
        return "ERROR", f"pytest exited {result.returncode} without a verdict on the tests"
    name = ""
    for line in result.stdout.splitlines():
        if line.startswith(("FAILED", "ERROR")):
            name = line.split("::")[-1][:56]
            break
    return "CAUGHT", name


def check_patterns() -> int:
    """Report whether each mutation's pattern still matches the current tree.

    Read-only, so it is allowed on a dirty tree -- that is the point of it: the rot check has
    to be usable while the code is being changed, which is when patterns rot.
    """
    stale: list[str] = []
    for label, (path, mutate) in MUTATIONS.items():
        rel = path.relative_to(ROOT)
        try:
            text = _read(path)
            matches = mutate(text) != text
            detail = str(rel)
        except OSError as exc:
            matches = False
            detail = f"{rel} ({exc.strerror})"
        if matches:
            _progress(f"  ok     {label:<52} {detail}")
        else:
            _progress(f"  STALE  {label:<52} {detail}")
            stale.append(label)
    print()
    if stale:
        print(
            f"{len(stale)} of {len(MUTATIONS)} patterns no longer match anything. This is a"
            " broken check, not a caught mutation -- retarget the mutation or retire it:"
        )
        for label in stale:
            print(f"  - {label}")
        return 1
    print(f"all {len(MUTATIONS)} patterns still apply")
    return 0


def run_mutation_check() -> int:
    """Apply each mutation, run the suite, restore, and report three distinct outcomes.

    The restore happens before the outcome is printed, on purpose: that print is the only
    thing between a finished run and the next mutation, and a tree still holding this one
    would make every later run fail for the wrong reason.
    """
    unclean = _unclean_paths()
    if unclean:
        print(
            f"refusing to run: {ROOT} has uncommitted changes, and this tool rewrites tracked"
            " files in place."
        )
        print(
            "Commit or stash them first -- a failure over somebody else's edit cannot be"
            " attributed, and an interrupted run would leave this tool's mutation behind in"
            " their diff. The paths currently dirty are:"
        )
        for line in unclean:
            print(f"  {line}")
        return 1

    _progress(f"mutation check in {ROOT}")
    atexit.register(_restore_all)
    _install_signal_handlers()

    stale: list[str] = []
    survivors: list[str] = []
    errors: list[str] = []
    for label, (path, mutate) in MUTATIONS.items():
        original = path.read_bytes()
        text = original.decode("utf-8")
        mutated = mutate(text)
        if mutated == text:
            _progress(f"  STALE (pattern no longer applies)  {label}  [{path.relative_to(ROOT)}]")
            stale.append(label)
            continue
        # Registered before the write, so a signal between the two restores the file it was
        # about to change rather than leaving nothing recorded.
        _PENDING[path] = original
        _progress(f"  RUNNING {label:<52} [{path.relative_to(ROOT)}]")
        try:
            path.write_bytes(mutated.encode("utf-8"))
            category, detail = _run_suite()
        finally:
            _restore_all()
        _progress(f"  {category:<9} {label:<52} {detail}")
        if category == "SURVIVED":
            survivors.append(label)
        elif category == "ERROR":
            errors.append(f"{label}: {detail}")

    print()
    if stale:
        print(
            f"{len(stale)} mutation(s) are STALE: the pattern no longer matches the code, so"
            " nothing was tested. That is a broken check, not a caught mutation:"
        )
        for label in stale:
            print(f"  - {label}")
    if survivors:
        print(
            f"{len(survivors)} mutation(s) SURVIVED: the mutation applied and the suite still"
            " passed, which is a gap in the test:"
        )
        for label in survivors:
            print(f"  - {label}")
    if errors:
        print(
            f"{len(errors)} mutation(s) could not be evaluated: the harness itself failed, so"
            " there is no verdict either way:"
        )
        for line in errors:
            print(f"  - {line}")
    if stale or survivors or errors:
        return 1
    print(f"all {len(MUTATIONS)} mutations caught")
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Mutate the deployment invariants and check the suite notices.",
    )
    parser.add_argument(
        "--check-patterns",
        action="store_true",
        help="only report whether each mutation's pattern still applies; runs no tests",
    )
    args = parser.parse_args(argv)
    if args.check_patterns:
        return check_patterns()
    return run_mutation_check()


if __name__ == "__main__":
    raise SystemExit(main())