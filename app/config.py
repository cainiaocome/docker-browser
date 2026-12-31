from __future__ import annotations

import os
import secrets
from dataclasses import dataclass
from functools import lru_cache
from pathlib import Path


def _env_int(name: str, default: int) -> int:
    value = os.environ.get(name)
    if not value:
        return default
    try:
        return int(value)
    except ValueError:
        return default


def _env_bool(name: str, default: bool) -> bool:
    value = os.environ.get(name)
    if value is None:
        return default
    normalized = value.strip().lower()
    if normalized in {"1", "true", "yes", "on"}:
        return True
    if normalized in {"0", "false", "no", "off"}:
        return False
    return default


@dataclass(frozen=True)
class Settings:
    app_name: str
    admin_token: str
    ticket_secret: str
    ticket_secret_is_generated: bool
    data_dir: Path
    runtime_image: str | None
    runtime_network: str | None
    public_url: str | None
    forwarded_allow_ips: str
    default_url: str
    default_width: int
    default_height: int
    default_locale: str
    default_timezone: str | None
    ticket_ttl_sec: int
    session_cookie_ttl_sec: int
    max_upload_bytes: int
    start_timeout_sec: int
    reconcile_interval_sec: int
    runtime_gpu: bool
    dark_mode: bool
    cdp_port: int
    session_port: int
    vnc_port: int
    display: str

    @property
    def sandboxes_dir(self) -> Path:
        return self.data_dir / "sandboxes"

    @property
    def state_file(self) -> Path:
        return self.data_dir / "sandboxes.json"

    @property
    def settings_file(self) -> Path:
        return self.data_dir / "settings.json"

    def sandbox_dir(self, sandbox_id: str) -> Path:
        return self.sandboxes_dir / sandbox_id

    def sandbox_workspace_dir(self, sandbox_id: str) -> Path:
        return self.sandbox_dir(sandbox_id) / "workspace"


@lru_cache(maxsize=1)
def get_settings() -> Settings:
    secret = os.environ.get("BROWSER_TICKET_SECRET", "").strip()
    generated = not bool(secret)
    if generated:
        secret = secrets.token_urlsafe(32)

    data_dir = Path(os.environ.get("BROWSER_DATA_DIR", "/data")).expanduser().resolve()

    return Settings(
        app_name=os.environ.get("BROWSER_APP_NAME", "docker-browser"),
        admin_token=os.environ.get("BROWSER_ADMIN_TOKEN", "dev-admin-token"),
        ticket_secret=secret,
        ticket_secret_is_generated=generated,
        data_dir=data_dir,
        runtime_image=(os.environ.get("BROWSER_RUNTIME_IMAGE") or "").strip() or None,
        runtime_network=(os.environ.get("BROWSER_RUNTIME_NETWORK") or "").strip() or None,
        public_url=(os.environ.get("BROWSER_PUBLIC_URL") or "").strip().rstrip("/") or None,
        forwarded_allow_ips=os.environ.get("BROWSER_FORWARDED_ALLOW_IPS", "127.0.0.1"),
        default_url=os.environ.get("BROWSER_DEFAULT_URL", "https://example.com"),
        default_width=_env_int("BROWSER_DEFAULT_WIDTH", 1920),
        default_height=_env_int("BROWSER_DEFAULT_HEIGHT", 1080),
        default_locale=os.environ.get("BROWSER_DEFAULT_LOCALE", "en-US"),
        default_timezone=(os.environ.get("BROWSER_DEFAULT_TIMEZONE") or "").strip() or None,
        ticket_ttl_sec=_env_int("BROWSER_TICKET_TTL_SEC", 31536000),
        session_cookie_ttl_sec=_env_int("BROWSER_SESSION_COOKIE_TTL_SEC", 12 * 3600),
        max_upload_bytes=_env_int("BROWSER_MAX_UPLOAD_BYTES", 100 * 1024 * 1024),
        start_timeout_sec=_env_int("BROWSER_START_TIMEOUT_SEC", 45),
        reconcile_interval_sec=_env_int("BROWSER_RECONCILE_INTERVAL_SEC", 15),
        runtime_gpu=_env_bool("BROWSER_GPU", False),
        dark_mode=_env_bool("BROWSER_DARK_MODE", True),
        cdp_port=9223,
        session_port=6080,
        vnc_port=5900,
        display=":99",
    )
