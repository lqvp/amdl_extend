#!/usr/bin/env python3
"""Build-time deployment gate for the runtime image.

The operational hub is Go, but the image layout is still Python-visible because
the supervised vendor adapter boots AppleMusicDecrypt in-process. This script
checks the finished image before the build can succeed: wrapper payload layout,
the vendor checkout/config location, private wrapper binding, and download-path
shape. Runtime operator mistakes are checked again by the Go hub at startup.
"""

from __future__ import annotations

import os
import sys
import tomllib
from pathlib import Path

from hub import ripper_host

VENDOR_ROOT = Path("/app/AppleMusicDecrypt")
WRAPPER_DIR = Path("/opt/wrapper")


def fail(message: str) -> None:
    print(f"BUILD GATE FAILED: {message}", file=sys.stderr)
    raise SystemExit(1)


def env(name: str, default: str) -> str:
    return os.environ.get(name) or default


def env_paths(name: str) -> list[Path]:
    return [Path(part) for part in os.environ.get(name, "").split(",") if part]


def main() -> int:
    wrapper_binary = Path(env("AMD_WRAPPER_BINARY", "/usr/local/bin/wrapper-lite-qemu"))
    wrapper_host = env("AMD_WRAPPER_HOST", "127.0.0.1")
    wrapper_port = env("AMD_WRAPPER_PORT", "12340")
    wrapper_base_dir = Path(env("AMD_WRAPPER_BASE_DIR", "/data/wrapper"))
    db_path = Path(env("AMD_DB_PATH", "/data/hub.db"))
    library_roots = env_paths("AMD_LIBRARY_ROOTS")

    # -- the wrapper launcher and its rootfs --------------------------------
    if wrapper_binary.parent != WRAPPER_DIR:
        fail(
            f"AMD_WRAPPER_BINARY is {wrapper_binary}, which is not in {WRAPPER_DIR}. "
            "The rootfs has to be a sibling of the launcher."
        )
    if not wrapper_binary.is_file():
        fail(f"{wrapper_binary} is not in the image")
    if not (wrapper_binary.parent / "rootfs").is_dir():
        fail(f"{wrapper_binary.parent / 'rootfs'} is not in the image")
    if "-qemu" in wrapper_binary.name:
        fail(
            f"AMD_WRAPPER_BINARY is {wrapper_binary.name}, the QEMU launcher. Host-side "
            "2FA cannot work with it because it has no host rootfs."
        )
    payload = wrapper_binary.parent / "rootfs" / "system" / "bin" / "lite"
    if not payload.is_file():
        fail(f"{payload} is missing; the launcher would fail at execve()")

    # -- the vendor derivation ---------------------------------------------
    seam_file = Path(ripper_host.__file__).resolve()
    derived_base = seam_file.parents[2]
    if derived_base != VENDOR_ROOT.parent:
        fail(
            f"the seam is at {seam_file}, so parents[2] is {derived_base} and the client "
            f"would have to be at {derived_base}/AppleMusicDecrypt, but the image put it "
            f"at {VENDOR_ROOT}"
        )
    if ripper_host._require_vendor_root() != VENDOR_ROOT:
        fail(
            f"the seam resolves the vendor root to {ripper_host._require_vendor_root()}, "
            f"not {VENDOR_ROOT}"
        )

    config = Path(env("AMD_VENDOR_CONFIG", str(VENDOR_ROOT / "config.toml")))
    if config != VENDOR_ROOT / "config.toml":
        fail(f"AMD_VENDOR_CONFIG is {config}, not {VENDOR_ROOT / 'config.toml'}")
    if not config.is_file():
        fail(
            f"{config} is not in the image. AppleMusicDecrypt reads the relative path "
            "config.toml after the seam chdirs to the vendor root."
        )

    # -- the paths the image passes ----------------------------------------
    for name, value in (
        ("AMD_WRAPPER_BASE_DIR", wrapper_base_dir),
        ("AMD_DB_PATH", db_path),
    ):
        if not value.is_absolute():
            fail(f"{name} is {value}, which is not absolute")
    if not library_roots:
        fail("AMD_LIBRARY_ROOTS is empty")
    for root in library_roots:
        if not root.is_absolute():
            fail(f"library root {root} is not absolute")

    # -- the vendor config ---------------------------------------------------
    with config.open("rb") as handle:
        upstream_config = tomllib.load(handle)
    expected = f"{wrapper_host}:{wrapper_port}"
    actual = upstream_config["instance"]["url"]
    if actual != expected:
        fail(
            f"{config}'s [instance].url is {actual!r} but the hub supervises the wrapper "
            f"on {expected!r}"
        )
    if upstream_config["localInstance"]["enable"]:
        fail("[localInstance].enable is true; the client must not launch its own backend")
    for key in ("dirPathFormat", "playlistDirPathFormat"):
        value = upstream_config["download"][key]
        if not value.startswith("/"):
            fail(f"[download].{key} is {value!r}, which is relative")
    if not upstream_config["download"]["dirPathFormat"].startswith(library_roots[0].as_posix()):
        fail(
            f"[download].dirPathFormat writes outside the first library root "
            f"{library_roots[0]}"
        )

    if wrapper_host not in ("127.0.0.1", "::1", "localhost"):
        fail(
            f"AMD_WRAPPER_HOST is {wrapper_host}. The wrapper API is unauthenticated and "
            "must stay on container loopback."
        )

    # -- the experimental TypeScript adapter payload -------------------------
    # Python remains the default adapter, but the image ships the opt-in amcore-ts
    # payload as a complete unit. Checking it here keeps a partial COPY or a missing
    # upstream build artifact from becoming a runtime-only failure.
    node_binary = Path(env("AMD_ADAPTER_NODE", "/usr/local/bin/node"))
    if not node_binary.is_file() or not os.access(node_binary, os.X_OK):
        fail(f"{node_binary} is missing or not executable")
    for required in (
        Path(env("AMD_ADAPTER_TS_ENTRY", "/app/adapter-ts/dist/server.js")),
        Path("/app/adapter-ts/dist/wrapper.js"),
        Path("/app/adapter-ts/vendor/amcore-hiro-ts/dist/index.js"),
        Path("/app/adapter-ts/vendor/amcore-hiro-ts/LICENSE"),
    ):
        if not required.is_file():
            fail(f"{required} is missing from the amcore-ts adapter payload")

    print(
        f"BUILD GATE OK  vendor_root={VENDOR_ROOT} config={config} "
        f"binary={wrapper_binary} library_roots={library_roots}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
