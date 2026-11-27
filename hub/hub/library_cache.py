"""A shared, non-blocking cache for the library scan.

`scan_roots` over the real 341 GB library takes **153 s** (6,513 albums, measured
2026-11-27 in the container). Every queue page and every `/api/status` banner refresh ran it
per request, so opening the page waited minutes and each refresh stacked another walk on the
thread pool. This cache keeps the last result and refreshes it in the background; a page
never waits for the walk, and only the first boot (or a manual rescan) actually pays for it.

**Stale is the right trade here.** The scan is for an album count, per-root contributions and
a degraded-root warning -- operational context, not a download decision. The scheduler's
duplicate check has its own per-pass scan and is untouched by this cache, so a stale count
cannot cause a re-download or a wrong skip; the only visible cost is that a drive unplugged a
moment ago is named a few minutes later. The alternative measured 153 s of page load.
"""

from __future__ import annotations

import asyncio
import contextlib
import logging
import threading
import time
from collections.abc import Callable, Sequence
from pathlib import Path

from hub.library_scan import LibraryScan, scan_roots

logger = logging.getLogger(__name__)

#: How long a scan is considered fresh. The walk itself takes minutes on the real library, so
#: a shorter TTL would mean walking nearly continuously; five minutes keeps the counts useful
#: and the disk quiet.
DEFAULT_TTL_SECONDS = 300.0


class LibraryScanCache:
    """The last `LibraryScan`, refreshed in the background when it ages out.

    `current()` is the page/status path: it returns whatever exists and starts a refresh if
    needed, never awaiting the walk. `refresh()` is the explicit path (the library page's
    first load, the manual rescan button): it awaits a scan, single-flight, and returns it.
    """

    def __init__(
        self,
        roots: Sequence[Path] | Callable[[], Sequence[Path]],
        *,
        ttl: float = DEFAULT_TTL_SECONDS,
        scan=scan_roots,
    ) -> None:
        # A fixed list is the production shape; a callable lets a test (or a future runtime
        # configuration change) hand over a different root set without rebuilding the app.
        self._roots = roots
        self._ttl = ttl
        # Injected so a test can count walks without touching the filesystem.
        self._scan_roots = scan
        self._scan: LibraryScan | None = None
        self._scanned_at = 0.0
        self._scanned_roots: tuple[str, ...] = ()
        self._lock = asyncio.Lock()
        self._task: asyncio.Task | None = None

    @property
    def scan(self) -> LibraryScan | None:
        return self._scan

    @property
    def scanned_at(self) -> float | None:
        return self._scanned_at or None

    def _roots_now(self) -> tuple[str, ...]:
        roots = self._roots() if callable(self._roots) else self._roots
        return tuple(str(root) for root in roots)

    def is_fresh(self) -> bool:
        return (
            self._scan is not None
            and self._scanned_roots == self._roots_now()
            and time.monotonic() - self._scanned_at < self._ttl
        )

    async def current(self) -> LibraryScan | None:
        """The last scan, and a background refresh if it is stale. Never waits for the walk."""
        if not self.is_fresh():
            self.refresh_in_background()
        return self._scan

    def refresh_in_background(self) -> None:
        """Start one refresh; a second call while one is running is a no-op."""
        if self._task is None or self._task.done():
            self._task = asyncio.create_task(self._refresh(), name="library-scan-refresh")

    async def refresh(self, *, force: bool = False) -> LibraryScan:
        """Await a scan, single-flight. `force` is the manual rescan button.

        A failure keeps the previous scan rather than clearing it: a transient I/O error on
        one walk is not evidence that the library is gone, and an empty count rendered as
        "your library is empty" is the worse lie.
        """
        async with self._lock:
            if not force and self.is_fresh() and self._scan is not None:
                return self._scan
            roots = self._roots_now()
            scan = await self._walk(roots)
            self._scan = scan
            self._scanned_at = time.monotonic()
            self._scanned_roots = roots
            return scan

    async def _walk(self, roots: tuple[str, ...]):
        """Run the walk on a **daemon** thread, not the loop's default executor.

        `asyncio.to_thread` uses an executor whose threads are joined at interpreter exit, so
        a 153 s walk in flight would hold a `docker stop` for its remainder. A daemon thread
        is abandoned with the process, which is the right lifetime for a read-only scan whose
        result nobody will consume after shutdown.
        """
        loop = asyncio.get_running_loop()
        future: asyncio.Future = loop.create_future()

        def settle(result, exc) -> None:
            # The future can already be cancelled (the cache was closed while the walk ran)
            # and the loop can be gone with the process; either way there is no consumer.
            try:
                if future.done():
                    return
                if exc is not None:
                    future.set_exception(exc)
                else:
                    future.set_result(result)
            except (RuntimeError, asyncio.InvalidStateError):
                pass

        def work() -> None:
            try:
                result = self._scan_roots(roots)
            except BaseException as exc:  # noqa: BLE001 - forwarded to the awaiting loop
                try:
                    loop.call_soon_threadsafe(settle, None, exc)
                except RuntimeError:
                    pass  # the loop closed with the cache; the result has no consumer
            else:
                try:
                    loop.call_soon_threadsafe(settle, result, None)
                except RuntimeError:
                    pass

        threading.Thread(target=work, name="library-scan", daemon=True).start()
        return await future

    async def _refresh(self) -> None:
        try:
            await self.refresh()
        except Exception:  # noqa: BLE001 - a failed background walk keeps the last scan
            logger.exception("the background library scan failed; keeping the previous result")

    async def close(self) -> None:
        """Stop waiting on a background scan. The thread itself finishes on its own."""
        task, self._task = self._task, None
        if task is not None and not task.done():
            task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                await task
