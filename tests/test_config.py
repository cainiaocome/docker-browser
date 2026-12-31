from __future__ import annotations

import os
import re
from pathlib import Path

import pytest

from app.config import get_settings

ROOT = Path(__file__).resolve().parents[1]


@pytest.fixture(autouse=True)
def clean_browser_env(monkeypatch: pytest.MonkeyPatch):
    for key in list(os.environ):
        if key.startswith("BROWSER_"):
            monkeypatch.delenv(key, raising=False)
    get_settings.cache_clear()
    yield
    get_settings.cache_clear()


def test_defaults_without_environment():
    settings = get_settings()
    assert settings.app_name == "docker-browser"
    assert settings.admin_token == "dev-admin-token"
    assert settings.ticket_secret_is_generated is True
    assert len(settings.ticket_secret) >= 40
    assert settings.data_dir == Path("/data").resolve()
    assert settings.runtime_image is None
    assert settings.runtime_network is None
    assert settings.public_url is None
    assert settings.forwarded_allow_ips == "127.0.0.1"
    assert settings.default_url == "https://example.com"
    assert settings.default_width == 1920
    assert settings.default_height == 1080
    assert settings.default_locale == "en-US"
    assert settings.default_timezone is None
    assert settings.ticket_ttl_sec == 31536000
    assert settings.session_cookie_ttl_sec == 43200
    assert settings.max_upload_bytes == 100 * 1024 * 1024
    assert settings.start_timeout_sec == 45
    assert settings.reconcile_interval_sec == 15
    assert settings.runtime_gpu is False
    assert settings.dark_mode is True
    assert settings.cdp_port == 9223
    assert settings.session_port == 6080
    assert settings.vnc_port == 5900
    assert settings.display == ":99"


def test_explicit_environment_values(monkeypatch: pytest.MonkeyPatch, tmp_path: Path):
    values = {
        "BROWSER_APP_NAME": "my-browser",
        "BROWSER_ADMIN_TOKEN": "secret-token",
        "BROWSER_TICKET_SECRET": "stable-secret",
        "BROWSER_DATA_DIR": str(tmp_path / "custom-data"),
        "BROWSER_RUNTIME_IMAGE": "example/runtime:1",
        "BROWSER_RUNTIME_NETWORK": "custom-net",
        "BROWSER_PUBLIC_URL": "https://browser.example.com/",
        "BROWSER_FORWARDED_ALLOW_IPS": "10.0.0.0/8,127.0.0.1",
        "BROWSER_DEFAULT_URL": "https://start.example.com",
        "BROWSER_DEFAULT_WIDTH": "1280",
        "BROWSER_DEFAULT_HEIGHT": "720",
        "BROWSER_DEFAULT_LOCALE": "zh-CN",
        "BROWSER_DEFAULT_TIMEZONE": " Asia/Shanghai ",
        "BROWSER_TICKET_TTL_SEC": "120",
        "BROWSER_SESSION_COOKIE_TTL_SEC": "600",
        "BROWSER_MAX_UPLOAD_BYTES": "2048",
        "BROWSER_START_TIMEOUT_SEC": "12",
        "BROWSER_RECONCILE_INTERVAL_SEC": "30",
        "BROWSER_GPU": "true",
        "BROWSER_DARK_MODE": "false",
    }
    for key, value in values.items():
        monkeypatch.setenv(key, value)
    settings = get_settings()
    assert settings.app_name == "my-browser"
    assert settings.admin_token == "secret-token"
    assert settings.ticket_secret == "stable-secret"
    assert settings.ticket_secret_is_generated is False
    assert settings.data_dir == (tmp_path / "custom-data").resolve()
    assert settings.runtime_image == "example/runtime:1"
    assert settings.runtime_network == "custom-net"
    assert settings.public_url == "https://browser.example.com"
    assert settings.forwarded_allow_ips == "10.0.0.0/8,127.0.0.1"
    assert settings.default_url == "https://start.example.com"
    assert settings.default_width == 1280
    assert settings.default_height == 720
    assert settings.default_locale == "zh-CN"
    assert settings.default_timezone == "Asia/Shanghai"
    assert settings.ticket_ttl_sec == 120
    assert settings.session_cookie_ttl_sec == 600
    assert settings.max_upload_bytes == 2048
    assert settings.start_timeout_sec == 12
    assert settings.reconcile_interval_sec == 30
    assert settings.runtime_gpu is True
    assert settings.dark_mode is False


@pytest.mark.parametrize("value", ["1", "true", "TRUE", "yes", "on"])
def test_bool_true_values(monkeypatch: pytest.MonkeyPatch, value: str):
    monkeypatch.setenv("BROWSER_GPU", value)
    get_settings.cache_clear()
    assert get_settings().runtime_gpu is True


@pytest.mark.parametrize("value", ["0", "false", "FALSE", "no", "off", "", "nonsense"])
def test_bool_false_values(monkeypatch: pytest.MonkeyPatch, value: str):
    monkeypatch.setenv("BROWSER_GPU", value)
    get_settings.cache_clear()
    assert get_settings().runtime_gpu is False


@pytest.mark.parametrize("value", ["0", "false", "FALSE", "no", "off"])
def test_dark_mode_false_values(monkeypatch: pytest.MonkeyPatch, value: str):
    monkeypatch.setenv("BROWSER_DARK_MODE", value)
    get_settings.cache_clear()
    assert get_settings().dark_mode is False


@pytest.mark.parametrize("value", ["1", "true", "TRUE", "yes", "on", "", "nonsense"])
def test_dark_mode_true_values_and_default_fallback(monkeypatch: pytest.MonkeyPatch, value: str):
    monkeypatch.setenv("BROWSER_DARK_MODE", value)
    get_settings.cache_clear()
    assert get_settings().dark_mode is True


@pytest.mark.parametrize(
    "name, attr, default",
    [
        ("BROWSER_DEFAULT_WIDTH", "default_width", 1920),
        ("BROWSER_DEFAULT_HEIGHT", "default_height", 1080),
        ("BROWSER_TICKET_TTL_SEC", "ticket_ttl_sec", 31536000),
        ("BROWSER_SESSION_COOKIE_TTL_SEC", "session_cookie_ttl_sec", 43200),
        ("BROWSER_MAX_UPLOAD_BYTES", "max_upload_bytes", 100 * 1024 * 1024),
        ("BROWSER_START_TIMEOUT_SEC", "start_timeout_sec", 45),
        ("BROWSER_RECONCILE_INTERVAL_SEC", "reconcile_interval_sec", 15),
    ],
)
def test_invalid_or_empty_int_falls_back(monkeypatch: pytest.MonkeyPatch, name: str, attr: str, default: int):
    monkeypatch.setenv(name, "")
    get_settings.cache_clear()
    assert getattr(get_settings(), attr) == default
    monkeypatch.setenv(name, "not-an-int")
    get_settings.cache_clear()
    assert getattr(get_settings(), attr) == default


def test_blank_optional_values_become_none(monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setenv("BROWSER_PUBLIC_URL", "   ")
    monkeypatch.setenv("BROWSER_RUNTIME_IMAGE", " ")
    monkeypatch.setenv("BROWSER_RUNTIME_NETWORK", " ")
    monkeypatch.setenv("BROWSER_DEFAULT_TIMEZONE", " ")
    settings = get_settings()
    assert settings.public_url is None
    assert settings.runtime_image is None
    assert settings.runtime_network is None
    assert settings.default_timezone is None


def test_generated_ticket_secret_changes_per_process_cache():
    first = get_settings().ticket_secret
    get_settings.cache_clear()
    second = get_settings().ticket_secret
    assert first != second
    assert len(first) >= 40 and len(second) >= 40


def test_paths_helpers(settings):
    assert settings.sandboxes_dir == settings.data_dir / "sandboxes"
    assert settings.state_file == settings.data_dir / "sandboxes.json"
    assert settings.sandbox_dir("sb_1234") == settings.data_dir / "sandboxes" / "sb_1234"
    assert (
        settings.sandbox_workspace_dir("sb_1234")
        == settings.data_dir / "sandboxes" / "sb_1234" / "workspace"
    )


def test_env_example_documents_all_compose_and_controller_options():
    config_text = (ROOT / "app" / "config.py").read_text("utf-8")
    env_example_text = (ROOT / ".env.example").read_text("utf-8")
    compose_text = (ROOT / "compose.yaml").read_text("utf-8")
    config_vars = set(re.findall(r"BROWSER_[A-Z0-9_]+", config_text))
    env_vars = set(re.findall(r"BROWSER_[A-Z0-9_]+", env_example_text))
    compose_vars = set(re.findall(r"BROWSER_[A-Z0-9_]+", compose_text))
    assert config_vars <= env_vars, f"missing from .env.example: {sorted(config_vars - env_vars)}"
    assert compose_vars <= env_vars, f"missing from .env.example: {sorted(compose_vars - env_vars)}"
    # Every option has an assignment line in the copyable example.
    assigned = set()
    for line in env_example_text.splitlines():
        match = re.match(r"^\s*(BROWSER_[A-Z0-9_]+)=", line)
        if match:
            assigned.add(match.group(1))
    assert env_vars <= assigned, f"commented without assignment: {sorted(env_vars - assigned)}"


def test_env_example_values_build_valid_settings(monkeypatch: pytest.MonkeyPatch, tmp_path: Path):
    env_example = (ROOT / ".env.example").read_text("utf-8")
    for line in env_example.splitlines():
        match = re.match(r"^\s*([A-Z0-9_]+)=(.*)$", line)
        if not match:
            continue
        key, value = match.groups()
        if key == "BROWSER_DATA_DIR":
            value = str(tmp_path / "data")
        monkeypatch.setenv(key, value)
    settings = get_settings()
    assert settings.app_name == "docker-browser"
    assert settings.default_width == 1920
    assert settings.runtime_gpu is False
    assert settings.dark_mode is True
    assert settings.data_dir == (tmp_path / "data").resolve()
