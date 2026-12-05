"""Contract tests for the Python vendor adapter boundary.

The adapter is the only Python piece intended to survive the Go migration, so
these tests pin its HTTP shape without importing upstream AppleMusicDecrypt.
"""

from __future__ import annotations

import asyncio
import json
import time

from fastapi.testclient import TestClient

from vendor_adapter.app import create_app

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


class FakeAPI:
    async def get_album_info(self, album_id, storefront, lang):
        return {"data": [{"id": album_id, "storefront": storefront, "lang": lang}]}

    async def get_real_url(self, url):
        return f"resolved:{url}"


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
        assert real.json() == {"url": "resolved:https://music.apple.com/x"}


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
