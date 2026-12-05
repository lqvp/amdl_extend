"""Contract tests for the Python vendor adapter boundary.

The adapter is the only Python piece intended to survive the Go migration, so
these tests pin its HTTP shape without importing upstream AppleMusicDecrypt.
"""

from __future__ import annotations

import asyncio
import json
import os
import socket
import stat
import time

import pytest
import uvicorn
from fastapi.testclient import TestClient

from vendor_adapter.app import (
    RipRecord,
    bind_private_unix_socket,
    configured_m3u8_concurrency,
    create_app,
    event_stream,
    remove_unix_socket_if_same,
)

LEAF_PAYLOAD = {
    "adam_id": "1440857781",
    "title": "Test Track",
    "album_name": "Test Album",
    "artist_name": "Test Artist",
    "codec": "alac",
    "language": "en-US",
    "url": "https://music.apple.com/us/song/test/1440857781",
    "storefront": "us",
}


class FakeResponse:
    def __init__(self, url, *, status_code=200, headers=None):
        self.url = url
        self.status_code = status_code
        self.headers = headers or {}


class FakeAPI:
    def __init__(self):
        self.requests = []
        self.redirects = {}

    async def _request(self, method, url, **kwargs):
        self.requests.append((method, url, kwargs))
        target = self.redirects.get(url)
        if target is None:
            return FakeResponse(url)
        return FakeResponse(url, status_code=302, headers={"location": target})

    async def get_album_info(self, album_id, storefront, lang):
        return {"data": [{"id": album_id, "storefront": storefront, "lang": lang}]}


class FakeHost:
    def __init__(self, *, fail: bool = False) -> None:
        self.started = False
        self.closed = False
        self.fail = fail
        self.web_api = FakeAPI()
        self.region_language = "en-US"
        self.song_calls = []
        self.mv_calls = []

    async def start(self):
        self.started = True

    async def close(self):
        self.closed = True
        self.started = False

    async def run_song(self, leaf, *, force):
        self.song_calls.append((leaf.adam_id, force))
        await asyncio.sleep(0)
        if self.fail:
            raise RuntimeError("rip exploded")

    async def run_music_video(self, leaf, *, force):
        self.mv_calls.append((leaf.adam_id, force))

    def render_song_filename(self, leaf, *, track_number=1):
        return f"1-{track_number:02d} {leaf.title}.m4a"

    async def stream_kind(self, adam_id):
        return "hls"

    async def wrapper_status(self):
        return {"regions": ["us"]}


def client_for(host) -> TestClient:
    return TestClient(create_app(host=host))


def wait_for_terminal(app, rip_id: str, timeout: float = 2.0):
    record = app.state.adapter.records[rip_id]
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if record.finished:
            return
        time.sleep(0.01)
    raise AssertionError("rip did not finish")


def test_health_and_lifecycle_use_the_injected_host():
    host = FakeHost()
    app = create_app(host=host)
    with TestClient(app) as client:
        response = client.get("/health")
        assert response.status_code == 200
        assert response.json()["ok"] is True
        assert response.json()["region_language"] == "en-US"
    assert host.closed is True


def test_shutdown_callback_runs_inside_the_application_lifespan():
    calls = []
    with TestClient(create_app(host=FakeHost(), shutdown_callback=lambda: calls.append("shutdown"))):
        pass
    assert calls == ["shutdown"]


def test_catalog_album_info_and_real_url_are_thin_proxies():
    host = FakeHost()
    with client_for(host) as client:
        album = client.post(
            "/v1/catalog/album-info",
            json={"album_id": "123", "storefront": "us", "lang": "en-US"},
        )
        assert album.status_code == 200
        assert album.json() == {"data": [{"id": "123", "storefront": "us", "lang": "en-US"}]}

        real = client.post("/v1/catalog/real-url", json={"url": "https://music.apple.com/x"})
        assert real.status_code == 200
        assert real.json() == {"url": "https://music.apple.com/x"}


def test_catalog_requires_fields():
    host = FakeHost()
    with client_for(host) as client:
        response = client.post("/v1/catalog/album-info", json={"album_id": "123"})
        assert response.status_code == 422
        assert "storefront" in response.json()["detail"]


def test_start_rip_runs_song_and_terminal_event_is_replayable():
    host = FakeHost()
    app = create_app(host=host)
    with TestClient(app) as client:
        response = client.post("/v1/rips", json=LEAF_PAYLOAD)
        assert response.status_code == 202
        rip_id = response.json()["rip_id"]
        wait_for_terminal(app, rip_id)

        events = client.get(f"/v1/rips/{rip_id}/events")
        assert events.status_code == 200
        lines = [json.loads(line) for line in events.text.splitlines()]
        assert lines == [
            {
                "type": "terminal",
                "rip_id": rip_id,
                "adam_id": LEAF_PAYLOAD["adam_id"],
                "status": "done",
            }
        ]
    assert host.song_calls == [(LEAF_PAYLOAD["adam_id"], False)]


def test_already_exists_outcome_is_preserved():
    class ExistingHost(FakeHost):
        async def run_song(self, leaf, *, force):
            return "already_exists"

    host = ExistingHost()
    app = create_app(host=host)
    with TestClient(app) as client:
        response = client.post("/v1/rips", json=LEAF_PAYLOAD)
        rip_id = response.json()["rip_id"]
        wait_for_terminal(app, rip_id)
        assert client.get(f"/v1/rips/{rip_id}").json()["last_event"]["status"] == "already_exists"


def test_failed_rip_reports_failure_without_leaking_success():
    host = FakeHost(fail=True)
    app = create_app(host=host)
    with TestClient(app) as client:
        response = client.post("/v1/rips", json=LEAF_PAYLOAD)
        rip_id = response.json()["rip_id"]
        wait_for_terminal(app, rip_id)
        status = client.get(f"/v1/rips/{rip_id}").json()
        assert status["finished"] is True
        assert status["last_event"]["status"] == "failed"
        assert "rip exploded" in status["last_event"]["error"]


def test_duplicate_adam_id_is_conflict():
    class HangingHost(FakeHost):
        async def run_song(self, leaf, *, force):
            await asyncio.sleep(30)

    host = HangingHost()
    with client_for(host) as client:
        first = client.post("/v1/rips", json=LEAF_PAYLOAD)
        second = client.post("/v1/rips", json=LEAF_PAYLOAD)
        assert first.status_code == 202
        assert second.status_code == 409


def test_cancel_rip_reports_cancelled_terminal_event():
    class HangingHost(FakeHost):
        async def run_song(self, leaf, *, force):
            await asyncio.sleep(30)

    host = HangingHost()
    app = create_app(host=host)
    with TestClient(app) as client:
        response = client.post("/v1/rips", json=LEAF_PAYLOAD)
        rip_id = response.json()["rip_id"]
        cancel = client.post(f"/v1/rips/{rip_id}/cancel")
        assert cancel.json()["cancelled"] is True
        wait_for_terminal(app, rip_id)
        events = client.get(f"/v1/rips/{rip_id}/events").text
        assert '"status":"cancelled"' in events
        assert client.post("/v1/rips", json=LEAF_PAYLOAD).status_code == 202


def test_auxiliary_vendor_operations_are_exposed():
    host = FakeHost()
    with client_for(host) as client:
        rendered = client.post("/v1/render-song-filename", json={**LEAF_PAYLOAD, "track_number": 7})
        assert rendered.status_code == 200
        assert rendered.json() == {"filename": "1-07 Test Track.m4a"}

        assert client.get("/v1/stream-kind/1440857781").json() == {"kind": "hls"}
        assert client.get("/v1/wrapper-status").json() == {"regions": ["us"]}
        assert client.get("/v1/region-language").json() == {"language": "en-US"}


def test_unknown_rip_is_404():
    host = FakeHost()
    with client_for(host) as client:
        assert client.get("/v1/rips/missing").status_code == 404
        assert client.get("/v1/rips/missing/events").status_code == 404
        assert client.post("/v1/rips/missing/cancel").status_code == 404


def test_real_url_rejects_non_apple_targets_without_fetching():
    host = FakeHost()
    with client_for(host) as client:
        response = client.post("/v1/catalog/real-url", json={"url": "https://169.254.169.254/latest"})
        assert response.status_code == 422
        assert host.web_api.requests == []


def test_real_url_does_not_follow_redirects_off_apple_hosts():
    host = FakeHost()
    source = "https://itunes.apple.com/album/id123"
    host.web_api.redirects[source] = "https://169.254.169.254/latest"
    with client_for(host) as client:
        response = client.post("/v1/catalog/real-url", json={"url": source})
        assert response.status_code == 502
        assert len(host.web_api.requests) == 1
        assert host.web_api.requests[0][2]["follow_redirects"] is False


def test_real_url_malformed_brackets_are_input_errors():
    host = FakeHost()
    with client_for(host) as client:
        response = client.post("/v1/catalog/real-url", json={"url": "https://[music.apple.com/x"})
        assert response.status_code == 422
        assert host.web_api.requests == []


def test_adapter_token_protects_every_endpoint():
    host = FakeHost()
    with TestClient(create_app(host=host, auth_token="secret")) as client:
        assert client.get("/health").status_code == 401
        assert client.get("/health", headers={"authorization": "Bearer wrong"}).status_code == 401
        assert client.get("/health", headers={"authorization": "Bearer secret"}).status_code == 200


def test_m3u8_zero_uses_the_existing_auto_rule():
    assert configured_m3u8_concurrency({"AMD_M3U8_CONCURRENCY": "0"}) == 2
    assert configured_m3u8_concurrency({"AMD_M3U8_CONCURRENCY": "0", "AMD_WRAPPER_LANES": "4"}) == 4
    assert configured_m3u8_concurrency({"AMD_M3U8_CONCURRENCY": "6"}) == 6


def test_progress_history_keeps_only_the_latest_progress_event():
    record = RipRecord("rip", None)
    for done in (10, 20, 30):
        record.publish({"type": "progress", "rip_id": "rip", "adam_id": "a", "bytes_done": done})
    assert len(record.history) == 1
    assert record.history[0]["bytes_done"] == 30


def test_unix_socket_bind_is_private_without_leaking_umask(tmp_path):
    original_umask = os.umask(0o022)
    os.umask(original_umask)
    path = tmp_path / "adapter.sock"

    listener = bind_private_unix_socket(str(path))
    try:
        assert stat.S_IMODE(os.lstat(path).st_mode) == 0o700
        after_umask = os.umask(0o022)
        os.umask(after_umask)
        assert after_umask == original_umask
    finally:
        listener.close()


def test_unix_socket_bind_refuses_a_symlink_to_another_socket(tmp_path):
    victim_path = tmp_path / "victim.sock"
    victim = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    victim.bind(str(victim_path))
    link_path = tmp_path / "adapter.sock"
    link_path.symlink_to(victim_path)

    try:
        with pytest.raises(RuntimeError, match="not a socket"):
            bind_private_unix_socket(str(link_path))
        assert victim_path.exists()
        assert link_path.is_symlink()
    finally:
        victim.close()


async def test_uvicorn_server_takes_ownership_of_a_prebound_unix_socket(tmp_path):
    async def asgi_app(scope, receive, send):
        await send({"type": "http.response.start", "status": 200, "headers": []})
        await send({"type": "http.response.body", "body": b"ok"})

    listener = bind_private_unix_socket(str(tmp_path / "adapter.sock"))
    server = uvicorn.Server(uvicorn.Config(asgi_app, log_level="error"))
    task = asyncio.create_task(server.serve(sockets=[listener]))
    try:
        for _ in range(100):
            if server.started:
                break
            await asyncio.sleep(0.01)
        assert server.started is True
    finally:
        server.should_exit = True
        await asyncio.wait_for(task, 2)
    assert listener.fileno() == -1


def test_unix_socket_cleanup_removes_the_bound_socket_file(tmp_path):
    path = tmp_path / "adapter.sock"
    listener = bind_private_unix_socket(str(path))
    bound_stat = os.lstat(path)
    listener.close()

    remove_unix_socket_if_same(str(path), bound_stat)
    assert not path.exists()


async def test_event_stream_reads_terminal_queued_while_history_replays():
    record = RipRecord("rip", None)
    progress = {"type": "progress", "rip_id": "rip", "adam_id": "a", "bytes_done": 10}
    terminal = {"type": "terminal", "rip_id": "rip", "adam_id": "a", "status": "done"}
    record.publish(progress)

    stream = event_stream(record)
    assert json.loads(await anext(stream))["type"] == "progress"
    record.publish(terminal)
    assert json.loads(await anext(stream))["type"] == "terminal"
    try:
        await anext(stream)
    except StopAsyncIteration:
        pass
    else:
        raise AssertionError("event stream did not end after the terminal event")
