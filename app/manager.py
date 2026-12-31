from __future__ import annotations

import logging
import re
import secrets
import shutil
import threading
from pathlib import Path
from typing import Any

import httpx

from app.config import Settings
from app.docker_runtime import DockerRuntime, RuntimeErrorWithLogs
from app.store import SandboxStore, utcnow

logger = logging.getLogger(__name__)

NAME_PATTERN = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$")


class LifecycleError(Exception):
    def __init__(self, message: str, status_code: int = 400) -> None:
        super().__init__(message)
        self.message = message
        self.status_code = status_code


class SandboxManager:
    def __init__(self, settings: Settings) -> None:
        self.settings = settings
        self.store = SandboxStore(settings)
        self.runtime = DockerRuntime(settings)
        # Lifecycle operations and file operations use this lock. It is a
        # threading lock because routes run in FastAPI's worker threadpool.
        self._lock = threading.RLock()

    # -- lifecycle -------------------------------------------------------
    def startup(self) -> None:
        self.store.load()
        self.reconcile()

    def reconcile(self) -> None:
        with self._lock:
            known_ids = {item["id"] for item in self.store.all()}
            managed = self.runtime.list_managed_sandbox_ids()
            for sandbox_id, container in managed:
                if sandbox_id not in known_ids:
                    logger.info("Removing orphaned runtime container for %s", sandbox_id)
                    self.runtime.remove_container(container)

            for sandbox in self.store.all():
                sandbox_id = sandbox["id"]
                container = self.runtime.find_container(sandbox_id)
                if container is None:
                    if sandbox.get("status") in {"running", "starting"}:
                        self.store.update(
                            sandbox_id,
                            status="stopped",
                            container_id=None,
                            host=None,
                            error="runtime container is no longer present; start the sandbox again",
                        )
                    continue

                try:
                    container.reload()
                    status = container.status
                except Exception:  # noqa: BLE001
                    status = "unknown"

                if status == "running":
                    host = self.runtime.container_host(container, self.runtime.resolve_network())
                    self.store.update(
                        sandbox_id,
                        status="running",
                        container_id=container.id,
                        host=host,
                        error=None,
                    )
                elif sandbox.get("status") == "running" or sandbox.get("status") == "starting":
                    self.store.update(
                        sandbox_id,
                        status="error",
                        container_id=container.id,
                        host=None,
                        error=f"runtime container is {status}",
                    )
                elif sandbox.get("status") == "error":
                    self.store.update(
                        sandbox_id,
                        status="error",
                        container_id=container.id,
                        error=sandbox.get("error") or f"runtime container is {status}",
                    )
                else:
                    # A leftover stopped container for a stopped sandbox.
                    self.runtime.remove_container(container)

    def _require(self, ref: str) -> dict[str, Any]:
        sandbox = self.store.get(ref)
        if sandbox is None:
            raise LifecycleError(f"sandbox {ref!r} not found", 404)
        return sandbox

    def _validate_name(self, name: str | None, *, exclude_id: str | None = None) -> str | None:
        if name is None:
            return None
        name = name.strip()
        if not name:
            return None
        if not NAME_PATTERN.match(name):
            raise LifecycleError(
                "name must be 1-63 characters and use letters, numbers, dots, underscores, or hyphens"
            )
        if self.store.name_in_use(name, exclude_id=exclude_id):
            raise LifecycleError(f"sandbox name {name!r} is already in use", 409)
        return name

    def create(self, payload: dict[str, Any]) -> dict[str, Any]:
        with self._lock:
            name = self._validate_name(payload.get("name"))
            sandbox_id = f"sb_{secrets.token_hex(4)}"
            while self.store.get_by_id(sandbox_id) is not None:
                sandbox_id = f"sb_{secrets.token_hex(4)}"
            if name is None:
                name = f"sandbox-{sandbox_id.split('_', 1)[1]}"

            now = utcnow()
            record: dict[str, Any] = {
                "id": sandbox_id,
                "name": name,
                "status": "starting",
                "created_at": now,
                "updated_at": now,
                "last_active_at": now,
                "url": payload.get("url") or self.settings.default_url,
                "width": int(payload.get("width") or self.settings.default_width),
                "height": int(payload.get("height") or self.settings.default_height),
                "locale": payload.get("locale") or self.settings.default_locale,
                "timezone": payload.get("timezone") or self.settings.default_timezone,
                "http_proxy": payload.get("http_proxy") or None,
                "https_proxy": payload.get("https_proxy") or None,
                "no_proxy": payload.get("no_proxy") or None,
                "container_id": None,
                "host": None,
                "cdp_port": self.settings.cdp_port,
                "session_port": self.settings.session_port,
                "error": None,
            }
            self.store.ensure_dirs(sandbox_id)
            self.store.add(record)
            try:
                return self._launch(sandbox_id)
            except LifecycleError:
                raise
            except Exception as exc:  # noqa: BLE001
                message = exc.message if isinstance(exc, RuntimeErrorWithLogs) else str(exc)
                self.store.update(sandbox_id, status="error", error=message, container_id=None, host=None)
                raise LifecycleError(f"failed to start sandbox: {message}", 502) from exc

    def _launch(self, sandbox_id: str) -> dict[str, Any]:
        sandbox = self.store.get_by_id(sandbox_id)
        if sandbox is None:
            raise LifecycleError("sandbox not found", 404)
        paths = self.store.ensure_dirs(sandbox_id)
        container = None
        try:
            container = self.runtime.create_runtime_container(sandbox, workspace_paths=paths)
            host = self.runtime.container_host(container, self.runtime.resolve_network())
            if not host:
                raise RuntimeErrorWithLogs("runtime container has no reachable IP address")
            try:
                self.runtime.wait_for_cdp(host, self.settings.cdp_port, self.settings.start_timeout_sec)
            except RuntimeErrorWithLogs as exc:
                logs = self.runtime.container_logs(container)
                raise RuntimeErrorWithLogs(str(exc), logs=logs) from exc
            now = utcnow()
            return self.store.update(
                sandbox_id,
                status="running",
                container_id=container.id,
                host=host,
                error=None,
                last_active_at=now,
            )
        except Exception:
            logs = self.runtime.container_logs(container)
            if logs:
                logger.warning("Runtime startup logs for %s:\n%s", sandbox_id, logs[-4000:])
            self.runtime.remove_container(container)
            raise

    def start(self, ref: str) -> dict[str, Any]:
        with self._lock:
            sandbox = self._require(ref)
            sandbox_id = sandbox["id"]
            if sandbox.get("status") == "running":
                container = self.runtime.find_container(sandbox_id)
                if container is not None:
                    try:
                        container.reload()
                        if container.status == "running":
                            return sandbox
                    except Exception:  # noqa: BLE001
                        pass
            self.store.update(sandbox_id, status="starting", error=None)
            try:
                return self._launch(sandbox_id)
            except LifecycleError:
                raise
            except Exception as exc:  # noqa: BLE001
                message = exc.message if isinstance(exc, RuntimeErrorWithLogs) else str(exc)
                self.store.update(sandbox_id, status="error", error=message, container_id=None, host=None)
                raise LifecycleError(f"failed to start sandbox: {message}", 502) from exc

    def stop(self, ref: str) -> dict[str, Any]:
        with self._lock:
            sandbox = self._require(ref)
            sandbox_id = sandbox["id"]
            self.runtime.remove_sandbox_container(sandbox_id)
            return self.store.update(
                sandbox_id,
                status="stopped",
                container_id=None,
                host=None,
                error=None,
            )

    def restart(self, ref: str) -> dict[str, Any]:
        with self._lock:
            sandbox = self._require(ref)
            sandbox_id = sandbox["id"]
            self.runtime.remove_sandbox_container(sandbox_id)
            self.store.update(sandbox_id, status="starting", container_id=None, host=None, error=None)
            try:
                return self._launch(sandbox_id)
            except LifecycleError:
                raise
            except Exception as exc:  # noqa: BLE001
                message = exc.message if isinstance(exc, RuntimeErrorWithLogs) else str(exc)
                self.store.update(sandbox_id, status="error", error=message, container_id=None, host=None)
                raise LifecycleError(f"failed to restart sandbox: {message}", 502) from exc

    def delete(self, ref: str) -> str:
        with self._lock:
            sandbox = self._require(ref)
            sandbox_id = sandbox["id"]
            self.runtime.remove_sandbox_container(sandbox_id)
            self.store.delete_files(sandbox_id)
            self.store.delete(sandbox_id)
            return sandbox_id

    def update(self, ref: str, payload: dict[str, Any]) -> dict[str, Any]:
        with self._lock:
            sandbox = self._require(ref)
            sandbox_id = sandbox["id"]
            fields: dict[str, Any] = {}
            if "name" in payload and payload["name"] is not None:
                validated_name = self._validate_name(payload["name"], exclude_id=sandbox_id)
                if validated_name is not None:
                    fields["name"] = validated_name
            if "url" in payload and payload["url"]:
                fields["url"] = payload["url"]
            for key in ("locale", "timezone", "http_proxy", "https_proxy", "no_proxy"):
                if key in payload and payload[key] is not None:
                    fields[key] = payload[key] or None
            if not fields:
                return sandbox
            return self.store.update(sandbox_id, **fields)

    def require_running(self, ref: str) -> dict[str, Any]:
        sandbox = self._require(ref)
        if sandbox.get("status") != "running" or not sandbox.get("container_id") or not sandbox.get("host"):
            raise LifecycleError(
                f"sandbox {sandbox['id']} is {sandbox.get('status', 'unknown')}; start it first",
                409,
            )
        return sandbox

    # -- inspection ------------------------------------------------------
    def logs(self, ref: str, tail: int = 200) -> str:
        sandbox = self._require(ref)
        container = self.runtime.find_container(sandbox["id"])
        return self.runtime.container_logs(container, tail=max(1, min(tail, 2000)))

    def browser_info(self, ref: str) -> dict[str, Any]:
        sandbox = self.require_running(ref)
        host = sandbox["host"]
        port = int(sandbox.get("cdp_port") or self.settings.cdp_port)
        result: dict[str, Any] = {
            "sandbox_id": sandbox["id"],
            "browser_version": None,
            "protocol_version": None,
            "pages": [],
            "active_page": None,
        }
        with httpx.Client(timeout=3.0, trust_env=False) as client:
            try:
                version = client.get(f"http://{host}:{port}/json/version")
                version.raise_for_status()
                data = version.json()
                result["browser_version"] = data.get("Browser")
                result["protocol_version"] = data.get("Protocol-Version")
            except Exception as exc:  # noqa: BLE001
                result["error"] = f"browser version unavailable: {exc}"
            try:
                listing = client.get(f"http://{host}:{port}/json/list")
                listing.raise_for_status()
                pages = []
                for target in listing.json():
                    if not isinstance(target, dict):
                        continue
                    if target.get("type") != "page":
                        continue
                    pages.append(
                        {
                            "id": target.get("id"),
                            "title": target.get("title", ""),
                            "url": target.get("url", ""),
                            "type": target.get("type"),
                        }
                    )
                result["pages"] = pages
                result["active_page"] = pages[0] if pages else None
            except Exception as exc:  # noqa: BLE001
                result.setdefault("error", f"page list unavailable: {exc}")
        return result

    # -- files -----------------------------------------------------------
    def _workspace_for(self, ref: str) -> tuple[dict[str, Any], Path]:
        sandbox = self._require(ref)
        workspace = self.settings.sandbox_workspace_dir(sandbox["id"]).resolve()
        workspace.mkdir(parents=True, exist_ok=True)
        return sandbox, workspace

    def _safe_path(self, workspace: Path, relative_path: str | None) -> Path:
        rel = (relative_path or "").strip().lstrip("/")
        if ".." in rel.split("/"):
            raise LifecycleError("path traversal is not allowed", 400)
        target = (workspace / rel).resolve() if rel else workspace
        try:
            target.relative_to(workspace)
        except ValueError as exc:
            raise LifecycleError("path must stay within the sandbox workspace", 400) from exc
        return target

    def list_files(self, ref: str, relative_path: str | None = None) -> list[dict[str, Any]]:
        _sandbox, workspace = self._workspace_for(ref)
        target = self._safe_path(workspace, relative_path)
        if not target.exists():
            raise LifecycleError("path not found", 404)
        if not target.is_dir():
            raise LifecycleError("path is not a directory", 400)
        entries = []
        for entry in sorted(target.iterdir(), key=lambda p: (not p.is_dir(), p.name.casefold())):
            try:
                stat = entry.stat()
            except OSError:
                continue
            entries.append(
                {
                    "name": entry.name,
                    "path": str(entry.relative_to(workspace)),
                    "is_dir": entry.is_dir(),
                    "size": stat.st_size,
                    "modified_at": stat.st_mtime,
                }
            )
        return entries

    def write_file(self, ref: str, relative_path: str, data: bytes) -> dict[str, Any]:
        _sandbox, workspace = self._workspace_for(ref)
        if not relative_path or relative_path.endswith("/"):
            raise LifecycleError("a file path is required", 400)
        target = self._safe_path(workspace, relative_path)
        if target == workspace or target.is_dir():
            raise LifecycleError("target path is a directory", 400)
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(data)
        return {"path": str(target.relative_to(workspace)), "size": len(data)}

    def file_path(self, ref: str, relative_path: str) -> tuple[Path, dict[str, Any]]:
        sandbox, workspace = self._workspace_for(ref)
        target = self._safe_path(workspace, relative_path)
        if not target.exists():
            raise LifecycleError("file not found", 404)
        if not target.is_file():
            raise LifecycleError("path is not a file", 400)
        return target, sandbox

    def delete_file(self, ref: str, relative_path: str) -> None:
        _sandbox, workspace = self._workspace_for(ref)
        target = self._safe_path(workspace, relative_path)
        if target == workspace:
            raise LifecycleError("cannot delete the workspace root", 400)
        if target.is_dir():
            shutil.rmtree(target)
        elif target.exists():
            target.unlink()
        else:
            raise LifecycleError("file not found", 404)
