"""Structured adapter around the Python AppleMusicDecrypt client.

This process is intentionally thin: the future Go hub owns queueing,
scheduling, deduplication, authentication and UI. The adapter only holds the
parts that must stay in Python because upstream exposes objects rather than a
machine-readable API: catalogue client access, rip execution, task outcomes,
progress sampling and filename rendering through upstream's own helpers.
"""

from __future__ import annotations

import asyncio
import dataclasses
import ipaddress
import json
import os
import socket
import stat
import uuid
from collections.abc import AsyncIterator, Callable
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any
from urllib.parse import urljoin, urlparse

import uvicorn
from fastapi import FastAPI, HTTPException
from fastapi.responses import JSONResponse, StreamingResponse
from pydantic import BaseModel, ConfigDict

from hub.jobs import Leaf
from hub.ripper_host import RipperHost

APPLE_HOST_SUFFIXES = ("music.apple.com", "itunes.apple.com")
REDIRECT_STATUSES = {301, 302, 303, 307, 308}
MAX_REDIRECTS = 8
FINISHED_RIP_RETENTION = 256


def default_config_path() -> Path:
    return Path(__file__).resolve().parents[2] / "AppleMusicDecrypt" / "config.toml"


class RipRequest(BaseModel):
    model_config = ConfigDict(extra="forbid")

    adam_id: str
    title: str
    album_name: str
    artist_name: str
    codec: str
    language: str
    url: str
    storefront: str
    is_music_video: bool = False
    duration_ms: int | None = None
    force: bool = False

    def leaf(self) -> Leaf:
        return Leaf(
            adam_id=self.adam_id,
            title=self.title,
            album_name=self.album_name,
            artist_name=self.artist_name,
            codec=self.codec,
            language=self.language,
            url=self.url,
            storefront=self.storefront,
            is_music_video=self.is_music_video,
            duration_ms=self.duration_ms,
        )


class RenderRequest(RipRequest):
    track_number: int = 1


def jsonable(value: Any) -> Any:
    if dataclasses.is_dataclass(value) and not isinstance(value, type):
        return jsonable(dataclasses.asdict(value))
    if isinstance(value, BaseModel):
        return jsonable(value.model_dump(mode="json"))
    if isinstance(value, dict):
        return {str(key): jsonable(item) for key, item in value.items()}
    if isinstance(value, (list, tuple, set, frozenset)):
        return [jsonable(item) for item in value]
    if isinstance(value, Path):
        return str(value)
    if isinstance(value, (str, int, float, bool)) or value is None:
        return value
    if hasattr(value, "model_dump"):
        try:
            return jsonable(value.model_dump(mode="json"))
        except TypeError:
            return jsonable(value.model_dump())
    return str(value)


class RipRecord:
    def __init__(self, rip_id: str, request: RipRequest) -> None:
        self.id = rip_id
        self.request = request
        self.history: list[dict[str, Any]] = []
        self.subscribers: set[asyncio.Queue] = set()
        self.task: asyncio.Task | None = None
        self.finished = False

    def publish(self, event: dict[str, Any]) -> None:
        if event.get("type") == "progress" and self.history and self.history[-1].get("type") == "progress":
            self.history[-1] = event
        else:
            self.history.append(event)
        for queue in tuple(self.subscribers):
            queue.put_nowait(event)
        if event.get("type") == "terminal":
            self.finished = True


class AdapterState:
    def __init__(self) -> None:
        self.host: RipperHost | Any | None = None
        self.records: dict[str, RipRecord] = {}
        self.by_adam_id: dict[str, RipRecord] = {}

    def publish_progress(self, progress) -> None:
        adam_id = getattr(progress, "adam_id", None)
        record = self.by_adam_id.get(adam_id) if adam_id else None
        if record is None:
            return
        record.publish(
            {
                "type": "progress",
                "rip_id": record.id,
                "adam_id": adam_id,
                "bytes_done": progress.bytes_done,
                "bytes_total": progress.bytes_total,
                "fraction": progress.fraction,
            }
        )

    async def run_rip(self, record: RipRecord) -> None:
        leaf = record.request.leaf()
        cancelled = False
        outcome = "done"
        try:
            if leaf.is_music_video:
                result = await self.host.run_music_video(leaf, force=record.request.force)
            else:
                result = await self.host.run_song(leaf, force=record.request.force)
            if isinstance(result, str) and result:
                outcome = result
        except asyncio.CancelledError:
            cancelled = True
            terminal = {
                "type": "terminal",
                "rip_id": record.id,
                "adam_id": leaf.adam_id,
                "status": "cancelled",
            }
        except Exception as exc:  # upstream reports through both exceptions and tasks
            terminal = {
                "type": "terminal",
                "rip_id": record.id,
                "adam_id": leaf.adam_id,
                "status": "failed",
                "error": str(exc),
            }
        else:
            terminal = {
                "type": "terminal",
                "rip_id": record.id,
                "adam_id": leaf.adam_id,
                "status": outcome,
            }
        record.publish(terminal)
        self.by_adam_id.pop(leaf.adam_id, None)
        self.records[record.id] = self.records.pop(record.id)
        finished = [rip_id for rip_id, item in self.records.items() if item.finished]
        for rip_id in finished[:-FINISHED_RIP_RETENTION]:
            self.records.pop(rip_id, None)
        if cancelled:
            raise asyncio.CancelledError


def require_host(state: AdapterState):
    host = state.host
    if host is None or not getattr(host, "started", False):
        raise HTTPException(status_code=503, detail="vendor adapter is not started")
    return host


def require_web_api(host) -> Any:
    api = host.web_api
    if api is None:
        raise HTTPException(status_code=503, detail="vendor catalogue client is not started")
    return api


async def call_catalog(host, method: str, *args) -> Any:
    api = require_web_api(host)
    try:
        return jsonable(await getattr(api, method)(*args))
    except HTTPException:
        raise
    except Exception as exc:
        raise HTTPException(status_code=502, detail=f"vendor catalogue call failed: {exc}") from exc


def needed(payload: dict[str, Any], name: str) -> Any:
    value = payload.get(name)
    if value is None or value == "":
        raise HTTPException(status_code=422, detail=f"{name} is required")
    return value


def is_apple_https_url(url: str) -> bool:
    try:
        parsed = urlparse(url)
        host = (parsed.hostname or "").lower()
    except ValueError:
        return False
    return parsed.scheme == "https" and any(
        host == suffix or host.endswith(f".{suffix}") for suffix in APPLE_HOST_SUFFIXES
    )


async def resolve_apple_real_url(api, url: str) -> str:
    """Resolve an Apple share URL without following a redirect off Apple's hosts."""
    if not is_apple_https_url(url):
        raise HTTPException(
            status_code=422,
            detail="url must be an https://music.apple.com or https://itunes.apple.com URL",
        )

    current = url
    for _ in range(MAX_REDIRECTS + 1):
        try:
            response = await api._request("GET", current, follow_redirects=False)
        except AttributeError as exc:
            raise HTTPException(
                status_code=502,
                detail="vendor catalogue client cannot perform redirect-safe requests",
            ) from exc
        except Exception as exc:
            raise HTTPException(status_code=502, detail=f"vendor URL resolution failed: {exc}") from exc
        if response.status_code not in REDIRECT_STATUSES:
            final_url = str(response.url)
            if not is_apple_https_url(final_url):
                raise HTTPException(status_code=502, detail="vendor URL resolution left Apple hosts")
            return final_url
        location = response.headers.get("location")
        if not location:
            raise HTTPException(status_code=502, detail="vendor URL resolution returned a redirect without Location")
        current = urljoin(current, location)
        if not is_apple_https_url(current):
            raise HTTPException(status_code=502, detail="vendor URL resolution redirected off Apple hosts")
    raise HTTPException(status_code=502, detail="vendor URL resolution exceeded the redirect limit")


def encode_event(event: dict[str, Any]) -> bytes:
    return (json.dumps(event, ensure_ascii=False, separators=(",", ":")) + "\n").encode()


async def event_stream(record: RipRecord) -> AsyncIterator[bytes]:
    queue: asyncio.Queue = asyncio.Queue()
    record.subscribers.add(queue)
    try:
        history = list(record.history)
        for event in history:
            yield encode_event(event)
        if any(event.get("type") == "terminal" for event in history):
            return
        while True:
            event = await queue.get()
            yield encode_event(event)
            if event.get("type") == "terminal":
                return
    finally:
        record.subscribers.discard(queue)


def configured_m3u8_concurrency(env=os.environ) -> int | None:
    raw = env.get("AMD_M3U8_CONCURRENCY", "")
    if not raw:
        return None
    try:
        value = int(raw)
    except ValueError:
        raise RuntimeError(f"AMD_M3U8_CONCURRENCY must be an integer, got {raw!r}") from None
    if value == 0:
        try:
            lanes = int(env.get("AMD_WRAPPER_LANES", "1"))
        except ValueError:
            lanes = 1
        return max(2, lanes)
    if not 1 <= value <= 16:
        raise RuntimeError(
            f"AMD_M3U8_CONCURRENCY must be between 1 and 16, or 0 for auto, got {value}"
        )
    return value


def is_loopback_host(host: str) -> bool:
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return host.lower() in {"localhost", "localhost.localdomain"}


def create_app(
    *,
    host: Any | None = None,
    host_factory: Callable[..., Any] | None = None,
    manage_lifecycle: bool = True,
    auth_token: str | None = None,
    shutdown_callback: Callable[[], None] | None = None,
) -> FastAPI:
    state = AdapterState()
    if auth_token is None:
        auth_token = os.environ.get("AMD_ADAPTER_TOKEN", "")

    if host_factory is None:
        host_factory = lambda: RipperHost(  # noqa: E731
            config_path=Path(os.environ.get("AMD_VENDOR_CONFIG", default_config_path())),
            on_progress=state.publish_progress,
            m3u8_concurrency=configured_m3u8_concurrency(),
        )

    @asynccontextmanager
    async def lifespan(app: FastAPI):
        if manage_lifecycle:
            state.host = host if host is not None else host_factory()
            if hasattr(state.host, "_on_progress"):
                state.host._on_progress = state.publish_progress
            await state.host.start()
        else:
            state.host = host
        try:
            yield
        finally:
            try:
                tasks = [record.task for record in state.records.values() if record.task]
                for task in tasks:
                    task.cancel()
                if tasks:
                    await asyncio.gather(*tasks, return_exceptions=True)
                if manage_lifecycle and state.host is not None:
                    await state.host.close()
            finally:
                if shutdown_callback is not None:
                    shutdown_callback()

    app = FastAPI(title="amdl vendor adapter", lifespan=lifespan)
    app.state.adapter = state

    @app.middleware("http")
    async def require_adapter_token(request, call_next):
        if auth_token and request.headers.get("authorization") != f"Bearer {auth_token}":
            return JSONResponse(status_code=401, content={"detail": "missing or invalid adapter token"})
        return await call_next(request)

    @app.get("/health")
    async def health() -> dict[str, Any]:
        current = state.host
        return {
            "ok": current is not None and getattr(current, "started", False),
            "active_rips": len(state.by_adam_id),
            "region_language": getattr(current, "region_language", None) if current else None,
        }

    @app.get("/v1/region-language")
    async def region_language() -> dict[str, Any]:
        return {"language": require_host(state).region_language}

    @app.get("/v1/wrapper-status")
    async def wrapper_status() -> Any:
        try:
            return jsonable(await require_host(state).wrapper_status())
        except Exception as exc:
            raise HTTPException(status_code=502, detail=f"wrapper status failed: {exc}") from exc

    @app.get("/v1/stream-kind/{adam_id}")
    async def stream_kind(adam_id: str) -> dict[str, str]:
        return {"kind": await require_host(state).stream_kind(adam_id)}

    @app.post("/v1/catalog/real-url")
    async def real_url(payload: dict[str, Any]) -> Any:
        api = require_web_api(require_host(state))
        return {"url": await resolve_apple_real_url(api, needed(payload, "url"))}

    @app.post("/v1/catalog/song-info")
    async def song_info(payload: dict[str, Any]) -> Any:
        return await call_catalog(
            require_host(state), "get_song_info",
            needed(payload, "song_id"), needed(payload, "storefront"), needed(payload, "lang"),
        )

    @app.post("/v1/catalog/album-info")
    async def album_info(payload: dict[str, Any]) -> Any:
        return await call_catalog(
            require_host(state), "get_album_info",
            needed(payload, "album_id"), needed(payload, "storefront"), needed(payload, "lang"),
        )

    @app.post("/v1/catalog/album-tracks")
    async def album_tracks(payload: dict[str, Any]) -> Any:
        return await call_catalog(
            require_host(state), "get_album_tracks",
            needed(payload, "album_id"), needed(payload, "storefront"), needed(payload, "lang"),
            int(payload.get("offset", 0)),
        )

    @app.post("/v1/catalog/playlist-info-tracks")
    async def playlist_info_tracks(payload: dict[str, Any]) -> Any:
        return await call_catalog(
            require_host(state), "get_playlist_info_and_tracks",
            needed(payload, "playlist_id"), needed(payload, "storefront"), needed(payload, "lang"),
        )

    @app.post("/v1/catalog/playlist-tracks")
    async def playlist_tracks(payload: dict[str, Any]) -> Any:
        return await call_catalog(
            require_host(state), "get_playlist_tracks",
            needed(payload, "playlist_id"), needed(payload, "storefront"), needed(payload, "lang"),
            int(payload.get("offset", 0)),
        )

    @app.post("/v1/catalog/artist-albums")
    async def artist_albums(payload: dict[str, Any]) -> Any:
        return await call_catalog(
            require_host(state), "get_albums_from_artist",
            needed(payload, "artist_id"), needed(payload, "storefront"), needed(payload, "lang"),
            int(payload.get("offset", 0)),
        )

    @app.post("/v1/render-song-filename")
    async def render_song_filename(payload: RenderRequest) -> dict[str, str]:
        try:
            name = require_host(state).render_song_filename(
                payload.leaf(), track_number=payload.track_number
            )
        except Exception as exc:
            raise HTTPException(status_code=502, detail=f"render filename failed: {exc}") from exc
        return {"filename": name}

    @app.post("/v1/rips", status_code=202)
    async def start_rip(payload: RipRequest) -> dict[str, str]:
        require_host(state)
        if payload.adam_id in state.by_adam_id:
            raise HTTPException(status_code=409, detail=f"rip already active for adam_id={payload.adam_id}")
        rip_id = uuid.uuid4().hex
        record = RipRecord(rip_id, payload)
        state.records[rip_id] = record
        state.by_adam_id[payload.adam_id] = record
        record.task = asyncio.create_task(state.run_rip(record))
        return {"rip_id": rip_id}

    @app.get("/v1/rips/{rip_id}")
    async def get_rip(rip_id: str) -> dict[str, Any]:
        record = state.records.get(rip_id)
        if record is None:
            raise HTTPException(status_code=404, detail="rip not found")
        last = record.history[-1] if record.history else None
        return {
            "rip_id": rip_id,
            "adam_id": record.request.adam_id,
            "finished": record.finished,
            "last_event": last,
        }

    @app.get("/v1/rips/{rip_id}/events")
    async def rip_events(rip_id: str) -> StreamingResponse:
        record = state.records.get(rip_id)
        if record is None:
            raise HTTPException(status_code=404, detail="rip not found")
        return StreamingResponse(event_stream(record), media_type="application/x-ndjson")

    @app.post("/v1/rips/{rip_id}/cancel")
    async def cancel_rip(rip_id: str) -> dict[str, Any]:
        record = state.records.get(rip_id)
        if record is None:
            raise HTTPException(status_code=404, detail="rip not found")
        if record.task is None or record.task.done():
            return {"cancelled": False, "finished": record.finished}
        record.task.cancel()
        return {"cancelled": True, "finished": False}

    return app


def bind_private_unix_socket(path: str) -> socket.socket:
    # `abspath` normalizes relative paths without resolving the final symlink. Resolving it
    # would turn a malicious link at the configured path into an unlink of its victim.
    socket_path = os.path.abspath(os.path.expanduser(path))
    if os.path.lexists(socket_path):
        mode = os.lstat(socket_path).st_mode
        if not stat.S_ISSOCK(mode):
            raise RuntimeError(
                f"AMD_ADAPTER_SOCKET={socket_path} exists and is not a socket; refusing to delete it"
            )
        os.unlink(socket_path)

    listener = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        # Restrict only the bind. Leaving umask 077 in force would make every later download
        # unreadable to host-side players running as another UID.
        previous_umask = os.umask(0o077)
        try:
            listener.bind(socket_path)
        finally:
            os.umask(previous_umask)
    except Exception:
        listener.close()
        raise
    return listener


def remove_unix_socket_if_same(socket_path: str, expected: os.stat_result) -> None:
    try:
        current = os.lstat(socket_path)
    except FileNotFoundError:
        return
    if (
        stat.S_ISSOCK(current.st_mode)
        and current.st_dev == expected.st_dev
        and current.st_ino == expected.st_ino
    ):
        os.unlink(socket_path)


def main() -> None:
    socket_path = os.environ.get("AMD_ADAPTER_SOCKET")
    auth_token = os.environ.get("AMD_ADAPTER_TOKEN", "")
    shutdown_callback = None
    listener = None
    if socket_path:
        # Bind before RipperHost changes the process CWD into the vendor tree.
        socket_path = os.path.abspath(os.path.expanduser(socket_path))
        listener = bind_private_unix_socket(socket_path)
        bound_stat = os.lstat(socket_path)

        def shutdown_callback() -> None:
            listener.close()
            remove_unix_socket_if_same(socket_path, bound_stat)

    app = create_app(auth_token=auth_token, shutdown_callback=shutdown_callback)
    if listener is not None:
        try:
            config = uvicorn.Config(app, log_level=os.environ.get("AMD_ADAPTER_LOG_LEVEL", "info"))
            # Passing ownership of the listener lets uvicorn close it while shutting down.
            # `fd=` would leave this copy open but unresponsive until process exit.
            uvicorn.Server(config).run(sockets=[listener])
        finally:
            # Uvicorn re-raises SIGTERM after shutdown, so this outer cleanup does not run
            # for the common signal path; the lifespan callback above does. Keep this for
            # startup errors and non-signal exits. The cleanup itself is idempotent.
            shutdown_callback()
    else:
        host = os.environ.get("AMD_ADAPTER_HOST", "127.0.0.1")
        if not is_loopback_host(host) and not auth_token:
            raise RuntimeError(
                "AMD_ADAPTER_TOKEN is required when AMD_ADAPTER_HOST is not loopback"
            )
        uvicorn.run(
            app,
            host=host,
            port=int(os.environ.get("AMD_ADAPTER_PORT", "8765")),
            log_level=os.environ.get("AMD_ADAPTER_LOG_LEVEL", "info"),
        )


if __name__ == "__main__":
    main()
