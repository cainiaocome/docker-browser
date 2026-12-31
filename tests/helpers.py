from __future__ import annotations

import io
import tarfile
from dataclasses import dataclass, field
from pathlib import Path
from types import SimpleNamespace
from typing import Any

from app.config import Settings
from app.docker_runtime import DEFAULT_IMAGE


class FakeContainer:
    def __init__(
        self,
        container_id: str = "runtime-1",
        *,
        sandbox_id: str | None = None,
        status: str = "running",
        ip: str = "172.18.0.3",
        image: str = DEFAULT_IMAGE,
    ) -> None:
        self.id = container_id
        self.status = status
        self._ip = ip
        self.attrs: dict[str, Any] = {
            "Config": {"Image": image},
            "NetworkSettings": {
                "Networks": {"test-net": {"IPAddress": ip}},
                "IPAddress": "",
            },
            "Mounts": [],
        }
        self.labels = {}
        if sandbox_id:
            self.labels = {
                "docker-browser.managed": "true",
                "docker-browser.sandbox.id": sandbox_id,
            }
        self.reload_count = 0
        self.stop_calls: list[int | None] = []
        self.remove_calls: list[bool] = []
        self.logs_output: bytes | str = b"runtime container logs\n"
        self.logs_error: Exception | None = None
        self.exec_results: list[SimpleNamespace] = []
        self.exec_calls: list[dict[str, Any]] = []
        self.archive: bytes | None = None
        self.archive_error: Exception | None = None
        self.removed = False
        self.started = False

    def start(self) -> None:
        self.started = True
        self.status = "running"

    def reload(self) -> None:
        self.reload_count += 1

    def logs(self, tail: int = 120, timestamps: bool = False) -> bytes | str:
        if self.logs_error:
            raise self.logs_error
        return self.logs_output

    def stop(self, timeout: int | None = None) -> None:
        self.stop_calls.append(timeout)
        self.status = "stopped"

    def remove(self, force: bool = False) -> None:
        self.remove_calls.append(force)
        self.removed = True

    def exec_run(self, cmd: list[str], **kwargs: Any) -> SimpleNamespace:
        self.exec_calls.append({"cmd": cmd, **kwargs})
        if self.exec_results:
            return self.exec_results.pop(0)
        return SimpleNamespace(exit_code=0, output=b"")

    def get_archive(self, path: str) -> tuple[Any, dict[str, Any]]:
        if self.archive_error:
            raise self.archive_error
        if self.archive is not None:
            return iter([self.archive]), {"name": path}
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w") as archive:
            info = tarfile.TarInfo("window.png")
            data = b"\x89PNG\r\n\x1a\nfake"
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))
        return iter([buf.getvalue()]), {"name": path}


class FakeRuntime:
    """In-memory stand-in for DockerRuntime used by manager/API tests."""

    def __init__(self, settings: Settings) -> None:
        self.settings = settings
        self.available_result: tuple[bool, str | None] = (True, None)
        self.image = settings.runtime_image or DEFAULT_IMAGE
        self.network = settings.runtime_network or "test-net"
        self.containers: dict[str, FakeContainer] = {}
        self.orphans: list[tuple[str, FakeContainer]] = []
        self.create_error: Exception | None = None
        self.wait_error: Exception | None = None
        self.window_screenshot_bytes = b"\x89PNG\r\n\x1a\nwindow"
        self.window_screenshot_error: Exception | None = None
        self.logs_value = "runtime logs"
        self.logs_tail: int | None = None
        self.create_calls: list[dict[str, Any]] = []
        self.removed: list[str] = []
        self.wait_calls: list[tuple[str, int, int]] = []
        self._next_id = 1

    def available(self) -> tuple[bool, str | None]:
        return self.available_result

    def resolve_image(self) -> str:
        return self.image

    def resolve_network(self) -> str:
        return self.network

    def find_container(self, sandbox_id: str) -> FakeContainer | None:
        return self.containers.get(sandbox_id)

    def list_managed_sandbox_ids(self) -> list[tuple[str, FakeContainer]]:
        items = [(sid, container) for sid, container in self.containers.items()]
        items.extend(self.orphans)
        return items

    def remove_container(self, container: FakeContainer | None, *, timeout: int = 10) -> None:
        if container is None:
            return
        if container.id not in self.removed:
            self.removed.append(container.id)
        for sid, existing in list(self.containers.items()):
            if existing is container:
                del self.containers[sid]
        self.orphans = [(sid, existing) for sid, existing in self.orphans if existing is not container]
        container.remove(force=True)

    def remove_sandbox_container(self, sandbox_id: str) -> None:
        container = self.containers.pop(sandbox_id, None)
        self.orphans = [(sid, c) for sid, c in self.orphans if sid != sandbox_id]
        if container is not None:
            self.remove_container(container)

    def create_runtime_container(
        self,
        sandbox: dict[str, Any],
        *,
        workspace_paths: dict[str, Any],
    ) -> FakeContainer:
        self.create_calls.append({"sandbox": dict(sandbox), "workspace_paths": dict(workspace_paths)})
        if self.create_error:
            raise self.create_error
        container_id = f"runtime-{self._next_id}"
        self._next_id += 1
        container = FakeContainer(
            container_id,
            sandbox_id=sandbox["id"],
            status="running",
            ip=f"172.18.0.{self._next_id + 1}",
            image=self.image,
        )
        self.containers[sandbox["id"]] = container
        return container

    def container_host(self, container: FakeContainer, preferred_network: str | None = None) -> str:
        container.reload()
        networks = container.attrs.get("NetworkSettings", {}).get("Networks", {})
        if preferred_network and preferred_network in networks:
            ip = networks[preferred_network].get("IPAddress")
            if ip:
                return str(ip)
        for network in networks.values():
            ip = network.get("IPAddress")
            if ip:
                return str(ip)
        return str(container.attrs.get("NetworkSettings", {}).get("IPAddress") or "")

    def wait_for_cdp(self, host: str, port: int, timeout_sec: int) -> dict[str, Any]:
        self.wait_calls.append((host, port, timeout_sec))
        if self.wait_error:
            raise self.wait_error
        return {"Browser": "Chrome/120", "Protocol-Version": "1.3"}

    def container_logs(self, container: FakeContainer | None, tail: int = 120) -> str:
        self.logs_tail = tail
        if container is None:
            return ""
        return self.logs_value

    def get_container(self, container_id: str | None) -> FakeContainer | None:
        if not container_id:
            return None
        for container in self.containers.values():
            if container.id == container_id:
                return container
        return None

    def window_screenshot(self, container_id: str) -> bytes:
        if self.window_screenshot_error:
            raise self.window_screenshot_error
        return self.window_screenshot_bytes

    def wait_seconds(self, delay: float) -> None:
        self.wait_calls.append(("sleep", delay))  # type: ignore[arg-type]


@dataclass
class RecordedWebSocket:
    """Minimal Starlette-compatible WebSocket for direct route tests."""

    query_params: dict[str, str] = field(default_factory=dict)
    cookies: dict[str, str] = field(default_factory=dict)
    url: SimpleNamespace = field(default_factory=lambda: SimpleNamespace(query=""))
    client_state: SimpleNamespace = field(default_factory=lambda: SimpleNamespace(name="CONNECTED"))
    application_state: SimpleNamespace = field(default_factory=lambda: SimpleNamespace(name="CONNECTED"))
    accepted: bool = False
    sent: list[tuple[str, Any]] = field(default_factory=list)
    closed: list[tuple[int, str | None]] = field(default_factory=list)

    async def accept(self) -> None:
        self.accepted = True

    async def send_text(self, message: str) -> None:
        self.sent.append(("text", message))

    async def send_bytes(self, message: bytes) -> None:
        self.sent.append(("bytes", message))

    async def close(self, code: int = 1000, reason: str | None = None) -> None:
        self.closed.append((code, reason))
        self.client_state.name = "DISCONNECTED"
        self.application_state.name = "DISCONNECTED"
