from __future__ import annotations

import asyncio
import os
import shutil
import socket
import struct
import subprocess
import time
import zlib
from contextlib import contextmanager

import httpx
import pytest

pytestmark = pytest.mark.skipif(
    os.environ.get("RUN_INTEGRATION_TESTS") != "1",
    reason="set RUN_INTEGRATION_TESTS=1 to run Docker end-to-end tests",
)

IMAGE = os.environ.get("BROWSER_TEST_IMAGE", "ghcr.io/cainiaocome/docker-browser:latest")


def run_docker(*args: str, check: bool = True) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["docker", *args],
        capture_output=True,
        text=True,
        check=check,
        timeout=120,
    )


def free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def png_pixels(content: bytes, points: list[tuple[int, int]]) -> tuple[int, int, dict[tuple[int, int], tuple[int, int, int]]]:
    assert content[:8] == b"\x89PNG\r\n\x1a\n"
    pos = 8
    idat = bytearray()
    width = height = color_type = 0
    while pos < len(content):
        length, chunk_type = struct.unpack(">I4s", content[pos : pos + 8])
        pos += 8
        chunk = content[pos : pos + length]
        pos += length + 4
        if chunk_type == b"IHDR":
            width, height, _depth, color_type, _comp, _filt, _interlace = struct.unpack(">IIBBBBB", chunk)
        elif chunk_type == b"IDAT":
            idat.extend(chunk)
        elif chunk_type == b"IEND":
            break
    bpp = {2: 3, 6: 4}[color_type]
    raw = zlib.decompress(bytes(idat))
    stride = width * bpp
    wanted = set(points)
    result: dict[tuple[int, int], tuple[int, int, int]] = {}
    prev = bytearray(stride)
    offset = 0
    for y in range(height):
        filter_type = raw[offset]
        offset += 1
        row = bytearray(raw[offset : offset + stride])
        offset += stride
        for x in range(stride):
            left = row[x - bpp] if x >= bpp else 0
            up = prev[x]
            up_left = prev[x - bpp] if x >= bpp else 0
            if filter_type == 1:
                row[x] = (row[x] + left) & 0xFF
            elif filter_type == 2:
                row[x] = (row[x] + up) & 0xFF
            elif filter_type == 3:
                row[x] = (row[x] + ((left + up) // 2)) & 0xFF
            elif filter_type == 4:
                p = left + up - up_left
                pa, pb, pc = abs(p - left), abs(p - up), abs(p - up_left)
                predictor = left if pa <= pb and pa <= pc else (up if pb <= pc else up_left)
                row[x] = (row[x] + predictor) & 0xFF
        for px, py in wanted:
            if py == y:
                rgb = tuple(row[px * bpp : px * bpp + 3])
                result[(px, py)] = rgb  # type: ignore[assignment]
        prev = row
    return width, height, result


@contextmanager
def running_stack():
    if shutil.which("docker") is None:
        pytest.skip("docker is not installed")
    inspect = run_docker("image", "inspect", IMAGE, check=False)
    if inspect.returncode != 0:
        pytest.skip(f"test image {IMAGE!r} is not available; build it or set BROWSER_TEST_IMAGE")

    port = free_port()
    unique = f"{os.getpid()}-{port}"
    container_name = f"db-e2e-{unique}"
    network_name = f"db-e2e-net-{unique}"
    volume_name = f"db-e2e-data-{unique}"
    sandbox_id = None
    client = httpx.Client(base_url=f"http://127.0.0.1:{port}", timeout=120.0, trust_env=False)
    try:
        run_docker("network", "create", network_name)
        run_docker("volume", "create", volume_name)
        run_docker(
            "run",
            "-d",
            "--name",
            container_name,
            "--network",
            network_name,
            "-p",
            f"127.0.0.1:{port}:8000",
            "-e",
            "BROWSER_ADMIN_TOKEN=test-admin-token",
            "-e",
            "BROWSER_TICKET_SECRET=test-ticket-secret-0123456789",
            "-e",
            "BROWSER_RUNTIME_IMAGE=" + IMAGE,
            "-v",
            f"{volume_name}:/data",
            "-v",
            "/var/run/docker.sock:/var/run/docker.sock",
            IMAGE,
        )
        deadline = time.monotonic() + 30
        while time.monotonic() < deadline:
            try:
                response = client.get("/healthz")
                if response.status_code == 200:
                    break
            except httpx.HTTPError:
                pass
            time.sleep(0.5)
        else:
            logs = run_docker("logs", container_name, check=False).stdout
            pytest.fail(f"controller did not become healthy:\n{logs[-4000:]}")

        auth = {"Authorization": "Bearer test-admin-token"}
        response = client.post(
            "/api/sandboxes",
            headers=auth,
            json={"name": "e2e", "url": "about:blank"},
            timeout=90.0,
        )
        assert response.status_code == 201, response.text
        sandbox = response.json()
        sandbox_id = sandbox["id"]
        yield client, sandbox, auth, port
    finally:
        if sandbox_id:
            try:
                client.delete(
                    f"/api/sandboxes/{sandbox_id}",
                    headers={"Authorization": "Bearer test-admin-token"},
                    timeout=30.0,
                )
            except Exception:
                pass
        client.close()
        run_docker("rm", "-f", container_name, check=False)
        # A failed sandbox DELETE can leave the runtime container holding the volume.
        run_docker("ps", "-aq", "--filter", f"name=docker-browser-sb-{sandbox_id or '__none__'}", check=False)
        run_docker("network", "rm", network_name, check=False)
        for _ in range(10):
            result = run_docker("volume", "rm", volume_name, check=False)
            if result.returncode == 0:
                break
            time.sleep(0.2)


def test_end_to_end_lifecycle_novnc_and_cdp_websocket():
    with running_stack() as (client, sandbox, auth, port):
        sandbox_id = sandbox["id"]
        assert sandbox["status"] == "running"

        # Window screenshot through the Docker exec helper.
        screenshot = client.get(
            f"/api/sandboxes/{sandbox_id}/browser/screenshot?type=window&format=png",
            headers=auth,
        )
        assert screenshot.status_code == 200
        assert screenshot.content.startswith(b"\x89PNG\r\n\x1a\n")
        assert struct.unpack(">II", screenshot.content[16:24]) == (1920, 1080)

        # Dark mode is the default; prefers-color-scheme must report dark.
        dark = client.post(
            f"/api/sandboxes/{sandbox_id}/browser/command",
            headers=auth,
            json={
                "method": "Runtime.evaluate",
                "params": {
                    "expression": "window.matchMedia('(prefers-color-scheme: dark)').matches",
                    "returnByValue": True,
                },
            },
        )
        assert dark.status_code == 200, dark.text
        assert dark.json()["result"]["result"]["value"] is True

        # Files API round-trip.
        upload = client.put(
            f"/api/sandboxes/{sandbox_id}/files/uploads/e2e.txt",
            headers=auth,
            content=b"integration",
        )
        assert upload.status_code == 200
        download = client.get(f"/api/sandboxes/{sandbox_id}/files/uploads/e2e.txt", headers=auth)
        assert download.status_code == 200
        assert download.content == b"integration"

        # noVNC entry redirect must target the proxied WebSocket path.
        ticket_response = client.post(
            f"/api/sandboxes/{sandbox_id}/session/ticket",
            headers=auth,
            json={"ttl_sec": 120},
        )
        assert ticket_response.status_code == 200
        session_url = ticket_response.json()["session_url"]
        entry = client.get(session_url, follow_redirects=False)
        assert entry.status_code == 302
        location = entry.headers["location"]
        expected_path = f"path=session/{sandbox_id}/websockify"
        assert expected_path in location
        assert "path=websockify" not in location
        assert "bell=off" in location
        html = client.get(location)
        assert html.status_code == 200
        assert "noVNC" in html.text
        cookie_header = entry.headers["set-cookie"].split(";", 1)[0]

        # The WebSocket through the controller proxy must reach x11vnc/websockify.
        async def check_novnc_ws():
            from websockets.asyncio.client import connect

            url = f"ws://127.0.0.1:{port}/session/{sandbox_id}/websockify"
            async with connect(
                url,
                additional_headers={"Cookie": cookie_header},
                open_timeout=10,
                max_size=32 * 1024 * 1024,
            ) as websocket:
                banner = await asyncio.wait_for(websocket.recv(), timeout=10)
                assert banner.startswith(b"RFB ")

        asyncio.run(check_novnc_ws())

        # CDP ticket proxy must relay JSON CDP commands to Chromium.
        cdp_ticket = client.post(
            f"/api/sandboxes/{sandbox_id}/cdp/ticket",
            headers=auth,
            json={"ttl_sec": 120},
        )
        assert cdp_ticket.status_code == 200
        cdp_url = cdp_ticket.json()["cdp_url"]
        assert f"/api/sandboxes/{sandbox_id}/cdp/browser?ticket=" in cdp_url

        async def check_cdp_ws():
            import json
            from websockets.asyncio.client import connect

            async with connect(cdp_url, open_timeout=10, max_size=32 * 1024 * 1024) as websocket:
                async def call(call_id, method, params=None):
                    await websocket.send(
                        json.dumps({"id": call_id, "method": method, "params": params or {}})
                    )
                    deadline = asyncio.get_running_loop().time() + 10
                    while True:
                        remaining = deadline - asyncio.get_running_loop().time()
                        assert remaining > 0, f"timed out waiting for {method}"
                        message = json.loads(await asyncio.wait_for(websocket.recv(), timeout=remaining))
                        if message.get("id") == call_id:
                            return message

                version = await call(1, "Browser.getVersion")
                assert "product" in version.get("result", {})
                targets = await call(2, "Target.getTargets")
                page = next(t for t in targets["result"]["targetInfos"] if t["type"] == "page")
                window = await call(3, "Browser.getWindowForTarget", {"targetId": page["targetId"]})
                await call(
                    4,
                    "Browser.setWindowBounds",
                    {"windowId": window["result"]["windowId"], "bounds": {"windowState": "minimized"}},
                )

        asyncio.run(check_cdp_ws())

        # Minimizing Chromium must leave the desktop background and tint2 taskbar,
        # not the old all-black root window.
        time.sleep(0.5)
        minimized = client.get(
            f"/api/sandboxes/{sandbox_id}/browser/screenshot?type=window&format=png",
            headers=auth,
        )
        assert minimized.status_code == 200
        width, height, pixels = png_pixels(minimized.content, [(960, 500), (1200, 1060)])
        assert (width, height) == (1920, 1080)
        assert pixels[(960, 500)] == (11, 18, 32)
        assert pixels[(1200, 1060)] == (15, 23, 36)
