from __future__ import annotations

import io
import logging
import os
import socket
import tarfile
import time
from dataclasses import dataclass
from typing import Any

import docker
import httpx
from docker.errors import DockerException, ImageNotFound, NotFound
from docker.models.containers import Container
from docker.types import Mount

from app.config import Settings

logger = logging.getLogger(__name__)

MANAGED_LABEL = "docker-browser.managed"
SANDBOX_LABEL = "docker-browser.sandbox.id"
DEFAULT_IMAGE = "ghcr.io/cainiaocome/docker-browser:latest"


class RuntimeErrorWithLogs(RuntimeError):
    def __init__(self, message: str, logs: str | None = None) -> None:
        super().__init__(message)
        self.message = message
        self.logs = logs


@dataclass(frozen=True)
class DataMount:
    mount_type: str  # "volume" or "bind"
    source: str


class DockerRuntime:
    def __init__(self, settings: Settings) -> None:
        self.settings = settings
        self._client: docker.DockerClient | None = None
        self._self_container: Container | None | bool = False  # False = not inspected yet

    # -- client / environment detection ---------------------------------
    @property
    def client(self) -> docker.DockerClient:
        if self._client is None:
            self._client = docker.from_env(timeout=30)
        return self._client

    def available(self) -> tuple[bool, str | None]:
        try:
            self.client.ping()
            return True, None
        except Exception as exc:  # noqa: BLE001
            return False, str(exc)

    def _inspect_self(self) -> Container | None:
        if self._self_container is not False:
            return self._self_container  # type: ignore[return-value]
        self._self_container = None
        candidates = [socket.gethostname(), os.environ.get("HOSTNAME", "")]
        seen: set[str] = set()
        for candidate in candidates:
            if not candidate or candidate in seen:
                continue
            seen.add(candidate)
            try:
                self._self_container = self.client.containers.get(candidate)
                break
            except Exception:  # noqa: BLE001 - not running in a container
                continue
        return self._self_container

    def resolve_image(self) -> str:
        if self.settings.runtime_image:
            return self.settings.runtime_image
        container = self._inspect_self()
        if container is not None:
            try:
                container.reload()
                image = container.attrs.get("Config", {}).get("Image")
                if image:
                    return str(image)
            except Exception:  # noqa: BLE001
                pass
        return DEFAULT_IMAGE

    def resolve_network(self) -> str:
        if self.settings.runtime_network:
            return self.settings.runtime_network
        container = self._inspect_self()
        if container is not None:
            try:
                container.reload()
                networks = container.attrs.get("NetworkSettings", {}).get("Networks", {}) or {}
                names = list(networks.keys())
                for name in names:
                    if name not in {"bridge", "host", "none"}:
                        return name
                if names:
                    return names[0]
            except Exception:  # noqa: BLE001
                pass
        return "bridge"

    def resolve_data_mount(self) -> DataMount:
        container = self._inspect_self()
        data_dir = str(self.settings.data_dir)
        if container is not None:
            try:
                container.reload()
                mounts = container.attrs.get("Mounts", []) or []
                for mount in mounts:
                    destination = str(mount.get("Destination", "")).rstrip("/") or "/"
                    wanted = data_dir.rstrip("/") or "/"
                    if destination == wanted:
                        mount_type = mount.get("Type")
                        if mount_type == "volume" and mount.get("Name"):
                            return DataMount("volume", str(mount["Name"]))
                        if mount_type == "bind" and mount.get("Source"):
                            return DataMount("bind", str(mount["Source"]))
                raise RuntimeErrorWithLogs(
                    f"Data directory {data_dir!r} is not mounted as a Docker volume or bind mount. "
                    "Mount a volume (for example docker-browser-data:/data) so runtime containers can share it."
                )
            except RuntimeErrorWithLogs:
                raise
            except Exception:  # noqa: BLE001
                pass
        return DataMount("bind", str(self.settings.data_dir.resolve()))

    # -- images ----------------------------------------------------------
    def ensure_image(self, image_name: str) -> None:
        try:
            self.client.images.get(image_name)
            return
        except ImageNotFound:
            pass
        logger.info("Pulling runtime image %s", image_name)
        try:
            self.client.images.pull(image_name)
        except DockerException as exc:
            raise RuntimeErrorWithLogs(f"Unable to pull runtime image {image_name!r}: {exc}") from exc

    # -- container lookup ------------------------------------------------
    def find_container(self, sandbox_id: str) -> Container | None:
        try:
            containers = self.client.containers.list(
                all=True,
                filters={"label": [f"{MANAGED_LABEL}=true", f"{SANDBOX_LABEL}={sandbox_id}"]},
            )
        except DockerException:
            return None
        return containers[0] if containers else None

    def list_managed_sandbox_ids(self) -> list[tuple[str, Container]]:
        try:
            containers = self.client.containers.list(
                all=True,
                filters={"label": f"{MANAGED_LABEL}=true"},
            )
        except DockerException:
            return []
        result: list[tuple[str, Container]] = []
        for container in containers:
            labels = container.labels or {}
            sandbox_id = labels.get(SANDBOX_LABEL)
            if sandbox_id:
                result.append((sandbox_id, container))
        return result

    def remove_container(self, container: Container | None, *, timeout: int = 10) -> None:
        if container is None:
            return
        try:
            container.reload()
            if container.status == "running":
                container.stop(timeout=timeout)
        except NotFound:
            return
        except Exception:  # noqa: BLE001
            pass
        try:
            container.remove(force=True)
        except NotFound:
            pass
        except Exception as exc:  # noqa: BLE001
            logger.warning("Failed to remove container %s: %s", container.id[:12], exc)

    def remove_sandbox_container(self, sandbox_id: str) -> None:
        for container in self._containers_for(sandbox_id):
            self.remove_container(container)

    def _containers_for(self, sandbox_id: str) -> list[Container]:
        try:
            return list(
                self.client.containers.list(
                    all=True,
                    filters={"label": [f"{MANAGED_LABEL}=true", f"{SANDBOX_LABEL}={sandbox_id}"]},
                )
            )
        except DockerException:
            return []

    def get_container(self, container_id: str | None) -> Container | None:
        if not container_id:
            return None
        try:
            return self.client.containers.get(container_id)
        except NotFound:
            return None
        except DockerException:
            return None

    # -- create / start --------------------------------------------------
    def create_runtime_container(
        self,
        sandbox: dict[str, Any],
        *,
        workspace_paths: dict[str, Any],
    ) -> Container:
        image_name = self.resolve_image()
        self.ensure_image(image_name)
        network = self.resolve_network()
        data_mount = self.resolve_data_mount()
        sandbox_id = sandbox["id"]

        # Clean up any stale container with the same sandbox label.
        self.remove_sandbox_container(sandbox_id)

        environment: dict[str, str] = {
            "BROWSER_ROLE": "runtime",
            "BROWSER_SANDBOX_ID": sandbox_id,
            "BROWSER_SANDBOX_DIR": str(workspace_paths["base"]),
            "BROWSER_DEFAULT_URL": str(sandbox.get("url") or self.settings.default_url),
            "BROWSER_WINDOW_WIDTH": str(sandbox["width"]),
            "BROWSER_WINDOW_HEIGHT": str(sandbox["height"]),
            "BROWSER_LOCALE": str(sandbox.get("locale") or self.settings.default_locale),
            "BROWSER_DISPLAY": self.settings.display,
        }
        environment["BROWSER_DARK_MODE"] = "true" if self.settings.dark_mode else "false"
        if self.settings.runtime_gpu:
            environment["BROWSER_GPU"] = "true"
        if sandbox.get("timezone"):
            environment["TZ"] = str(sandbox["timezone"])
        if sandbox.get("http_proxy"):
            environment["HTTP_PROXY"] = str(sandbox["http_proxy"])
            environment["http_proxy"] = str(sandbox["http_proxy"])
        if sandbox.get("https_proxy"):
            environment["HTTPS_PROXY"] = str(sandbox["https_proxy"])
            environment["https_proxy"] = str(sandbox["https_proxy"])
        no_proxy = sandbox.get("no_proxy")
        if no_proxy is None and (sandbox.get("http_proxy") or sandbox.get("https_proxy")):
            no_proxy = "localhost,127.0.0.1"
        if no_proxy:
            environment["NO_PROXY"] = str(no_proxy)
            environment["no_proxy"] = str(no_proxy)

        mount = Mount(
            target=str(self.settings.data_dir),
            source=data_mount.source,
            type=data_mount.mount_type,
            read_only=False,
        )

        try:
            container = self.client.containers.create(
                image=image_name,
                command=["runtime"],
                name=f"docker-browser-sb-{sandbox_id}",
                environment=environment,
                labels={
                    MANAGED_LABEL: "true",
                    SANDBOX_LABEL: sandbox_id,
                },
                network=network,
                mounts=[mount],
                shm_size=1024 * 1024 * 1024,
                detach=True,
            )
            container.start()
            return container
        except DockerException as exc:
            self.remove_sandbox_container(sandbox_id)
            raise RuntimeErrorWithLogs(f"Unable to create runtime container: {exc}") from exc

    def container_host(self, container: Container, preferred_network: str | None = None) -> str:
        container.reload()
        networks = container.attrs.get("NetworkSettings", {}).get("Networks", {}) or {}
        if preferred_network and preferred_network in networks:
            ip = networks[preferred_network].get("IPAddress")
            if ip:
                return str(ip)
        for network in networks.values():
            ip = network.get("IPAddress")
            if ip:
                return str(ip)
        ip = container.attrs.get("NetworkSettings", {}).get("IPAddress")
        return str(ip) if ip else ""

    def wait_for_cdp(self, host: str, port: int, timeout_sec: int) -> dict[str, Any]:
        deadline = time.monotonic() + timeout_sec
        url = f"http://{host}:{port}/json/version"
        last_error = ""
        with httpx.Client(timeout=2.0, trust_env=False) as client:
            while time.monotonic() < deadline:
                try:
                    response = client.get(url)
                    if response.status_code == 200:
                        payload = response.json()
                        if isinstance(payload, dict):
                            return payload
                except Exception as exc:  # noqa: BLE001
                    last_error = str(exc)
                time.sleep(0.4)
        raise RuntimeErrorWithLogs(f"Browser CDP endpoint did not become ready: {last_error or url}")

    def container_logs(self, container: Container | None, tail: int = 120) -> str:
        if container is None:
            return ""
        try:
            raw = container.logs(tail=tail, timestamps=False)
            if isinstance(raw, bytes):
                return raw.decode("utf-8", errors="replace")
            return str(raw)
        except Exception:  # noqa: BLE001
            return ""

    # -- docker exec helpers ---------------------------------------------
    def window_screenshot(self, container_id: str) -> bytes:
        container = self.get_container(container_id)
        if container is None:
            raise RuntimeErrorWithLogs("runtime container not found")
        remote_path = "/tmp/docker-browser-window.png"
        result = container.exec_run(
            ["scrot", "-o", remote_path],
            demux=False,
            environment={"DISPLAY": self.settings.display},
        )
        exit_code = getattr(result, "exit_code", 1)
        if exit_code != 0:
            output = getattr(result, "output", b"") or b""
            raise RuntimeErrorWithLogs(f"window screenshot failed: {output.decode('utf-8', errors='replace')}")
        try:
            stream, _stat = container.get_archive(remote_path)
            buf = io.BytesIO()
            for chunk in stream:
                buf.write(chunk)
            buf.seek(0)
            with tarfile.open(fileobj=buf, mode="r:*") as archive:
                member = archive.next()
                if member is None:
                    raise RuntimeErrorWithLogs("window screenshot archive is empty")
                extracted = archive.extractfile(member)
                if extracted is None:
                    raise RuntimeErrorWithLogs("window screenshot file missing from archive")
                data = extracted.read()
        except RuntimeErrorWithLogs:
            raise
        except Exception as exc:  # noqa: BLE001
            raise RuntimeErrorWithLogs(f"unable to read window screenshot: {exc}") from exc
        finally:
            try:
                container.exec_run(["rm", "-f", remote_path])
            except Exception:  # noqa: BLE001
                pass
        return data
