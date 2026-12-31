from __future__ import annotations

from dataclasses import replace
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

from app import main, tickets
from app.config import Settings
from app.manager import SandboxManager
from tests.helpers import FakeRuntime


def build_settings(data_dir: Path, **overrides) -> Settings:
    values = {
        "app_name": "docker-browser",
        "admin_token": "test-admin-token",
        "ticket_secret": "test-ticket-secret-0123456789",
        "ticket_secret_is_generated": False,
        "data_dir": data_dir,
        "runtime_image": "ghcr.io/cainiaocome/docker-browser:test",
        "runtime_network": "test-net",
        "public_url": None,
        "forwarded_allow_ips": "*",
        "default_url": "https://example.com",
        "default_width": 1920,
        "default_height": 1080,
        "default_locale": "en-US",
        "default_timezone": None,
        "ticket_ttl_sec": 31536000,
        "session_cookie_ttl_sec": 43200,
        "max_upload_bytes": 1024,
        "start_timeout_sec": 1,
        "reconcile_interval_sec": 15,
        "runtime_gpu": False,
        "dark_mode": True,
        "cdp_port": 9223,
        "session_port": 6080,
        "vnc_port": 5900,
        "display": ":99",
    }
    values.update(overrides)
    return Settings(**values)


@pytest.fixture
def settings(tmp_path: Path) -> Settings:
    return build_settings(tmp_path / "data")


@pytest.fixture
def app_context(settings: Settings, monkeypatch: pytest.MonkeyPatch) -> SimpleNamespace:
    manager = SandboxManager(settings)
    runtime = FakeRuntime(settings)
    manager.runtime = runtime
    monkeypatch.setattr(main, "settings", settings)
    monkeypatch.setattr(main, "manager", manager)
    monkeypatch.setattr(tickets, "get_settings", lambda: settings)
    client = TestClient(main.app)
    return SimpleNamespace(
        client=client,
        manager=manager,
        runtime=runtime,
        settings=settings,
        make_settings=lambda **overrides: replace(settings, **overrides),
    )
