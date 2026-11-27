"""The shared library scan cache: one walk, never on the page's critical path."""

from __future__ import annotations

import asyncio

from hub.library_cache import LibraryScanCache


def _tree(tmp_path):
    root = tmp_path / "lib"
    (root / "Artist" / "Album").mkdir(parents=True)
    (root / "Artist" / "Album" / "t.m4a").write_bytes(b"")
    return root


async def test_the_first_current_does_not_wait_for_the_walk(tmp_path):
    """The page renders from an empty cache and says "scanning"; it does not block 153 s.

    `current()` returns the last scan (initially None) and starts the walk in the background;
    only `refresh()` awaits it.
    """
    cache = LibraryScanCache([_tree(tmp_path)])
    try:
        assert await cache.current() is None
        assert cache.scan is None
        assert cache._task is not None  # noqa: SLF001 - the background walk is the subject
        scan = await cache.refresh()
        assert len(scan.albums) == 1
        assert cache.is_fresh()
        assert await cache.current() is scan
    finally:
        await cache.close()


async def test_refresh_is_single_flight_and_force_rescans(tmp_path):
    root = _tree(tmp_path)
    calls: list[int] = []

    def counting_scan(roots):
        from hub.library_scan import scan_roots

        calls.append(1)
        return scan_roots(roots)

    cache = LibraryScanCache([root], scan=counting_scan)
    try:
        await asyncio.gather(cache.refresh(), cache.refresh(), cache.refresh())
        assert len(calls) == 1, "concurrent refreshes must share one walk"

        await cache.refresh()
        assert len(calls) == 1, "a fresh cache must not walk again"

        await cache.refresh(force=True)
        assert len(calls) == 2, "the manual rescan has to actually rescan"
    finally:
        await cache.close()


async def test_a_failed_background_walk_keeps_the_previous_scan(tmp_path):
    root = _tree(tmp_path)
    calls: list[int] = []
    fail = {"on": False}

    def flaky_scan(roots):
        from hub.library_scan import scan_roots

        calls.append(1)
        if fail["on"]:
            raise OSError("the drive went away mid-walk")
        return scan_roots(roots)

    cache = LibraryScanCache([root], scan=flaky_scan)
    try:
        first = await cache.refresh(force=True)
        assert len(first.albums) == 1
        fail["on"] = True
        cache.refresh_in_background()
        if cache._task is not None:  # noqa: SLF001
            await cache._task  # noqa: SLF001 - the failure path is the subject
        # The failed walk did not replace the good result with an empty library.
        assert cache.scan is first
        assert len(cache.scan.albums) == 1
    finally:
        await cache.close()
