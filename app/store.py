from __future__ import annotations

import json
import os
import secrets
import shutil
import tempfile
import threading
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from app.config import Settings


def utcnow() -> str:
    return datetime.now(timezone.utc).isoformat().replace("+00:00", "Z")


class SandboxStore:
    def __init__(self, settings: Settings) -> None:
        self.settings = settings
        self._lock = threading.RLock()
        self._sandboxes: dict[str, dict[str, Any]] = {}

    # -- persistence -----------------------------------------------------
    def load(self) -> None:
        with self._lock:
            self.settings.data_dir.mkdir(parents=True, exist_ok=True)
            path = self.settings.state_file
            if not path.is_file():
                self._sandboxes = {}
                return
            try:
                data = json.loads(path.read_text("utf-8"))
            except Exception:  # noqa: BLE001 - corrupt state should not brick startup
                backup = path.with_suffix(f".corrupt-{secrets.token_hex(3)}.json")
                try:
                    path.replace(backup)
                except OSError:
                    pass
                self._sandboxes = {}
                return
            items = data.get("sandboxes", {}) if isinstance(data, dict) else {}
            if not isinstance(items, dict):
                items = {}
            self._sandboxes = {
                str(key): value
                for key, value in items.items()
                if isinstance(value, dict) and value.get("id")
            }

    def save(self) -> None:
        with self._lock:
            self.settings.data_dir.mkdir(parents=True, exist_ok=True)
            payload = json.dumps({"version": 1, "sandboxes": self._sandboxes}, indent=2, sort_keys=True)
            fd, tmp_name = tempfile.mkstemp(prefix=".sandboxes-", suffix=".json", dir=self.settings.data_dir)
            try:
                with os.fdopen(fd, "w", encoding="utf-8") as handle:
                    handle.write(payload)
                    handle.write("\n")
                os.replace(tmp_name, self.settings.state_file)
            finally:
                if os.path.exists(tmp_name):
                    os.unlink(tmp_name)

    # -- reads -----------------------------------------------------------
    def all(self) -> list[dict[str, Any]]:
        with self._lock:
            return [dict(item) for item in sorted(self._sandboxes.values(), key=lambda s: s.get("created_at", ""))]

    def get(self, ref: str) -> dict[str, Any] | None:
        with self._lock:
            if ref in self._sandboxes:
                return dict(self._sandboxes[ref])
            lowered = ref.casefold()
            for item in self._sandboxes.values():
                if str(item.get("name", "")).casefold() == lowered:
                    return dict(item)
            return None

    def get_by_id(self, sandbox_id: str) -> dict[str, Any] | None:
        with self._lock:
            item = self._sandboxes.get(sandbox_id)
            return dict(item) if item else None

    def name_in_use(self, name: str, *, exclude_id: str | None = None) -> bool:
        lowered = name.casefold()
        with self._lock:
            for sandbox_id, item in self._sandboxes.items():
                if sandbox_id == exclude_id:
                    continue
                if str(item.get("name", "")).casefold() == lowered:
                    return True
        return False

    # -- writes ----------------------------------------------------------
    def add(self, record: dict[str, Any]) -> dict[str, Any]:
        with self._lock:
            self._sandboxes[record["id"]] = dict(record)
            self.save()
            return dict(record)

    def update(self, sandbox_id: str, **fields: Any) -> dict[str, Any]:
        with self._lock:
            record = self._sandboxes.get(sandbox_id)
            if record is None:
                raise KeyError(sandbox_id)
            record.update(fields)
            record["updated_at"] = utcnow()
            self.save()
            return dict(record)

    def delete(self, sandbox_id: str) -> None:
        with self._lock:
            self._sandboxes.pop(sandbox_id, None)
            self.save()

    # -- filesystem ------------------------------------------------------
    def ensure_dirs(self, sandbox_id: str) -> dict[str, Path]:
        base = self.settings.sandbox_dir(sandbox_id)
        workspace = base / "workspace"
        paths = {
            "base": base,
            "workspace": workspace,
            "downloads": workspace / "downloads",
            "uploads": workspace / "uploads",
            "profile": base / "browser-profile",
        }
        for path in paths.values():
            path.mkdir(parents=True, exist_ok=True)
        return paths

    def delete_files(self, sandbox_id: str) -> None:
        base = self.settings.sandbox_dir(sandbox_id)
        if base.exists():
            shutil.rmtree(base, ignore_errors=True)
