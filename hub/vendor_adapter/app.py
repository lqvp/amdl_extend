"""Structured adapter around the Python AppleMusicDecrypt client.

This process is intentionally thin: the future Go hub owns queueing,
scheduling, deduplication, authentication and UI. The adapter only holds the
parts that must stay in Python because upstream exposes objects rather than a
machine-readable API: catalogue client access, rip execution, task outcomes,
progress sampling and filename rendering through upstream's own helpers.
"""

from __future__ import annotations

import asyncio
import contextlib
import dataclasses
import json
import os
import uuid
from collections.abc import AsyncIterator, Callable
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any

import uvicorn
from fastapi import FastAPI, HTTPException
from fastapi.responses import StreamingResponse
from pydantic import BaseModel, ConfigDict

from hub.jobs import Leaf
from hub.ripper_host import RipperHost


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


def encode_event(event: dict[str, Any]) -> bytes:
    return (json.dumps(event, ensure_ascii=False, separators=(",", ":")) + "\n").encode()


async def event_stream(record: RipRecord) -> AsyncIterator[bytes]:
    queue: asyncio.Queue = asyncio.Queue()
    record.subscribers.add(queue)
    try:
        for event in list(record.history):
            yield encode_event(event)
        if record.finished:
            return
        while True:
            event = await queue.get()
            yield encode_event(event)
            if event.get("type") == "terminal":
                return
    finally:
        record.subscribers.discard(queue)


def create_app(
    *,
    host: Any | None = None,
    host_factory: Callable[..., Any] | None = None,
    manage_lifecycle: bool = True,
) -> FastAPI:
    state = AdapterState()

    if host_factory is None:
        host_factory = lambda: RipperHost(  # noqa: E731
            config_path=Path(os.environ.get("AMD_VENDOR_CONFIG", default_config_path())),
            on_progress=state.publish_progress,
            m3u8_concurrency=(
                int(os.environ["AMD_M3U8_CONCURRENCY"])
                if os.environ.get("AMD_M3U8_CONCURRENCY")
                else None
            ),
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
            tasks = [record.task for record in state.records.values() if record.task]
            for task in tasks:
                task.cancel()
            if tasks:
                await asyncio.gather(*tasks, return_exceptions=True)
            if manage_lifecycle and state.host is not None:
                await state.host.close()

    app = FastAPI(title="amdl vendor adapter", lifespan=lifespan)
    app.state.adapter = state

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
        return {"url": await call_catalog(require_host(state), "get_real_url", needed(payload, "url"))}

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


def main() -> None:
    socket_path = os.environ.get("AMD_ADAPTER_SOCKET")
    app = create_app()
    if socket_path:
        with contextlib.suppress(FileNotFoundError):
            os.unlink(socket_path)
        uvicorn.run(app, uds=socket_path, log_level=os.environ.get("AMD_ADAPTER_LOG_LEVEL", "info"))
    else:
        uvicorn.run(
            app,
            host=os.environ.get("AMD_ADAPTER_HOST", "127.0.0.1"),
            port=int(os.environ.get("AMD_ADAPTER_PORT", "8765")),
            log_level=os.environ.get("AMD_ADAPTER_LOG_LEVEL", "info"),
        )


if __name__ == "__main__":
    main()
