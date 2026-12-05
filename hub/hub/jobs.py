"""Data shapes shared by the vendor adapter seam.

The operational job store now lives in Go (`internal/jobs`). Python keeps only
the two immutable shapes `ripper_host` and `vendor_adapter` exchange.
"""

from __future__ import annotations

from dataclasses import dataclass


@dataclass(frozen=True)
class Progress:
    """One reading of a transfer, as the upstream task table reports it."""

    bytes_done: int
    bytes_total: int | None
    fraction: float | None
    adam_id: str | None = None


@dataclass(frozen=True)
class Leaf:
    """One track handed to the upstream ripper."""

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
