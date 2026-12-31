from __future__ import annotations

import json
import os
import tempfile
from dataclasses import replace
from typing import Any

from pydantic import ValidationError

from app.config import Settings
from app.schemas import SettingsUpdateRequest

EDITABLE_FIELDS = tuple(SettingsUpdateRequest.model_fields)


def validate_overrides(raw: dict[str, Any]) -> dict[str, Any]:
    """Validate persisted or submitted override values.

    The API model validates individual fields; this is shared with loading
    settings.json so a corrupt or outdated file cannot break startup.
    """

    parsed = SettingsUpdateRequest.model_validate(raw)
    return parsed.model_dump(exclude_unset=True)


def load_overrides(settings: Settings) -> dict[str, Any]:
    path = settings.settings_file
    if not path.is_file():
        return {}
    try:
        data = json.loads(path.read_text("utf-8"))
        raw = data.get("settings", {}) if isinstance(data, dict) else {}
        if not isinstance(raw, dict):
            return {}
        overrides = validate_overrides(raw)
        return {key: value for key, value in overrides.items() if key in EDITABLE_FIELDS}
    except (OSError, ValueError, TypeError, ValidationError):
        return {}


def apply_overrides(settings: Settings, overrides: dict[str, Any]) -> Settings:
    clean = {key: value for key, value in overrides.items() if key in EDITABLE_FIELDS}
    if not clean:
        return settings
    return replace(settings, **clean)


def save_overrides(settings: Settings, overrides: dict[str, Any]) -> None:
    path = settings.settings_file
    path.parent.mkdir(parents=True, exist_ok=True)
    payload = json.dumps(
        {"version": 1, "settings": overrides},
        indent=2,
        sort_keys=True,
    )
    fd, tmp_name = tempfile.mkstemp(prefix=".settings-", suffix=".json", dir=path.parent)
    try:
        os.chmod(tmp_name, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(payload)
            handle.write("\n")
        os.replace(tmp_name, path)
    finally:
        if os.path.exists(tmp_name):
            os.unlink(tmp_name)


def clear_overrides(settings: Settings) -> None:
    try:
        settings.settings_file.unlink()
    except FileNotFoundError:
        pass
