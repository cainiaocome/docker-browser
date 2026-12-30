from __future__ import annotations

import base64
import hashlib
import hmac
import json
import secrets
import time
from typing import Any

from app.config import get_settings


class InvalidTicket(Exception):
    """Raised when a signed ticket or cookie is missing, malformed, or expired."""


def _b64encode(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def _b64decode(data: str) -> bytes:
    padding = "=" * (-len(data) % 4)
    return base64.urlsafe_b64decode(data + padding)


def _signature(payload: bytes) -> str:
    secret = get_settings().ticket_secret.encode()
    return hmac.new(secret, payload, hashlib.sha256).hexdigest()


def issue_ticket(
    sandbox_id: str,
    ticket_kind: str,
    *,
    ttl_sec: int,
    subject: str = "admin",
) -> tuple[str, int]:
    expires_at = int(time.time()) + max(1, int(ttl_sec))
    payload: dict[str, Any] = {
        "sid": sandbox_id,
        "kind": ticket_kind,
        "sub": subject,
        "iat": int(time.time()),
        "exp": expires_at,
        "jti": secrets.token_hex(8),
    }
    raw = json.dumps(payload, separators=(",", ":"), sort_keys=True).encode()
    token = f"{_b64encode(raw)}.{_signature(raw)}"
    return token, expires_at


def verify_ticket(token: str | None, sandbox_id: str, ticket_kind: str) -> dict[str, Any]:
    if not token or "." not in token:
        raise InvalidTicket("missing or malformed ticket")
    encoded, signature = token.split(".", 1)
    try:
        raw = _b64decode(encoded)
    except Exception as exc:  # noqa: BLE001 - malformed input
        raise InvalidTicket("malformed ticket encoding") from exc

    expected = _signature(raw)
    if not hmac.compare_digest(signature, expected):
        raise InvalidTicket("invalid ticket signature")

    try:
        payload = json.loads(raw.decode("utf-8"))
    except Exception as exc:  # noqa: BLE001
        raise InvalidTicket("malformed ticket payload") from exc

    if payload.get("sid") != sandbox_id:
        raise InvalidTicket("ticket does not belong to this sandbox")
    if payload.get("kind") != ticket_kind:
        raise InvalidTicket("ticket has the wrong scope")
    expires_at = payload.get("exp")
    if not isinstance(expires_at, int) or time.time() > expires_at:
        raise InvalidTicket("ticket expired")
    return payload
