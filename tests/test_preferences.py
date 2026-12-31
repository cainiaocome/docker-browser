from __future__ import annotations

import json

import pytest
from fastapi.testclient import TestClient

from app import main, preferences, tickets
from app.config import get_settings
from tests.test_main import AUTH, create_sandbox


def test_settings_endpoints_and_persistence(app_context):
    client = app_context.client
    response = client.get("/api/settings", headers=AUTH)
    assert response.status_code == 200
    current = response.json()["settings"]
    assert current["default_width"] == 1920
    assert current["dark_mode"] is True
    assert "admin_token" not in current
    assert "ticket_secret" not in current
    assert current["admin_token_default"] is False
    assert current["ticket_secret_is_generated"] is False

    info = client.get("/api/info", headers=AUTH).json()
    assert info["settings"]["default_width"] == 1920
    assert info["settings"]["dark_mode"] is True

    update = {
        "default_url": "https://dark.example",
        "default_width": 1600,
        "default_height": 900,
        "default_locale": "fr-FR",
        "default_timezone": " Europe/Paris ",
        "dark_mode": False,
        "runtime_gpu": True,
        "ticket_ttl_sec": 7200,
        "session_cookie_ttl_sec": 600,
        "max_upload_bytes": 2048,
        "start_timeout_sec": 12,
        "reconcile_interval_sec": 30,
    }
    patched = client.patch("/api/settings", headers=AUTH, json=update)
    assert patched.status_code == 200, patched.text
    saved = patched.json()["settings"]
    assert saved["default_url"] == "https://dark.example"
    assert saved["default_timezone"] == "Europe/Paris"
    assert saved["dark_mode"] is False
    assert saved["runtime_gpu"] is True
    assert saved["max_upload_bytes"] == 2048

    # Effective settings are updated everywhere the application reads them.
    assert main.settings.default_url == "https://dark.example"
    assert app_context.manager.settings.default_width == 1600
    assert app_context.manager.runtime.settings.dark_mode is False
    assert app_context.manager.store.settings.max_upload_bytes == 2048

    file_path = app_context.settings.data_dir / "settings.json"
    assert file_path.is_file()
    stored = json.loads(file_path.read_text("utf-8"))
    assert stored["version"] == 1
    assert stored["settings"]["default_url"] == "https://dark.example"
    assert stored["settings"]["default_timezone"] == "Europe/Paris"

    # New sandboxes use the overridden defaults.
    created = create_sandbox(ctx=app_context, name="configured")
    assert created["url"] == "https://dark.example"
    assert (created["width"], created["height"]) == (1600, 900)
    assert created["locale"] == "fr-FR"
    assert created["timezone"] == "Europe/Paris"

    # New CDP tickets use the overridden default lifetime.
    ticket_response = client.post(
        f"/api/sandboxes/{created['id']}/cdp/ticket", headers=AUTH, json={}
    )
    assert ticket_response.status_code == 200
    payload = tickets.verify_ticket(ticket_response.json()["ticket"], created["id"], "cdp")
    assert 7190 <= payload["exp"] - payload["iat"] <= 7200

    # New uploads use the overridden limit.
    small = client.put(
        f"/api/sandboxes/{created['id']}/files/uploads/ok.txt",
        headers=AUTH,
        content=b"x" * 100,
    )
    assert small.status_code == 200
    too_large = client.put(
        f"/api/sandboxes/{created['id']}/files/uploads/big.txt",
        headers=AUTH,
        content=b"x" * 3000,
    )
    assert too_large.status_code == 413

    # Info reports the new defaults as well.
    info = client.get("/api/info", headers=AUTH).json()
    assert info["defaults"]["width"] == 1600
    assert info["settings"]["dark_mode"] is False

    # Reset removes overrides and restores environment defaults.
    reset = client.post("/api/settings/reset", headers=AUTH)
    assert reset.status_code == 200
    restored = reset.json()["settings"]
    env = get_settings()
    assert restored["default_url"] == env.default_url
    assert restored["default_width"] == env.default_width
    assert restored["dark_mode"] is True
    assert main.settings.data_dir == app_context.settings.data_dir
    assert not file_path.exists()


def test_settings_partial_update_and_validation(app_context):
    client = app_context.client
    response = client.patch(
        "/api/settings",
        headers=AUTH,
        json={"dark_mode": False, "default_timezone": "   "},
    )
    assert response.status_code == 200
    settings = response.json()["settings"]
    assert settings["dark_mode"] is False
    assert settings["default_timezone"] is None
    assert settings["default_url"] == app_context.settings.default_url
    assert settings["default_width"] == app_context.settings.default_width

    for bad in (
        {"default_width": 319},
        {"default_height": 2400},
        {"default_locale": "x"},
        {"default_url": "   "},
        {"max_upload_bytes": 0},
        {"unknown_field": True},
        {"default_url": None},
        {"ticket_ttl_sec": 29},
    ):
        invalid = client.patch("/api/settings", headers=AUTH, json=bad)
        assert invalid.status_code == 422, (bad, invalid.text)


def test_persisted_overrides_load_on_startup(app_context):
    path = app_context.settings.data_dir / "settings.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        json.dumps(
            {
                "version": 1,
                "settings": {
                    "default_url": "https://persisted.example",
                    "default_width": 1440,
                    "default_height": 900,
                    "dark_mode": False,
                    "runtime_gpu": True,
                },
            }
        ),
        "utf-8",
    )
    overrides = preferences.load_overrides(app_context.settings)
    effective = preferences.apply_overrides(app_context.settings, overrides)
    assert effective.default_url == "https://persisted.example"
    assert (effective.default_width, effective.default_height) == (1440, 900)
    assert effective.dark_mode is False
    assert effective.runtime_gpu is True


def test_lifespan_applies_persisted_overrides(app_context):
    path = app_context.settings.data_dir / "settings.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        json.dumps(
            {
                "version": 1,
                "settings": {
                    "default_url": "https://startup.example",
                    "default_width": 1440,
                    "default_height": 900,
                    "dark_mode": False,
                },
            }
        ),
        "utf-8",
    )
    with TestClient(main.app) as client:
        info = client.get("/api/info", headers=AUTH).json()
        assert info["settings"]["default_url"] == "https://startup.example"
        assert info["defaults"]["width"] == 1440
        assert info["settings"]["dark_mode"] is False
    assert main.settings.default_url == "https://startup.example"


def test_corrupt_settings_file_is_ignored(app_context):
    path = app_context.settings.data_dir / "settings.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("{not-json", "utf-8")
    assert preferences.load_overrides(app_context.settings) == {}

    path.write_text(json.dumps({"version": 1, "settings": {"default_width": 1}}), "utf-8")
    assert preferences.load_overrides(app_context.settings) == {}
