from __future__ import annotations

import pytest

from app import tickets


@pytest.fixture(autouse=True)
def patch_settings(settings, monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setattr(tickets, "get_settings", lambda: settings)


def test_issue_and_verify_ticket_roundtrip():
    token, expires_at = tickets.issue_ticket("sb_1234", "cdp", ttl_sec=120, subject="tester")
    assert token.count(".") == 1
    payload = tickets.verify_ticket(token, "sb_1234", "cdp")
    assert payload["sid"] == "sb_1234"
    assert payload["kind"] == "cdp"
    assert payload["sub"] == "tester"
    assert payload["exp"] == expires_at
    assert isinstance(payload["iat"], int)
    assert len(payload["jti"]) == 16
    assert payload["exp"] >= payload["iat"] + 120


def test_issue_ticket_default_subject_and_minimum_ttl(monkeypatch: pytest.MonkeyPatch):
    monkeypatch.setattr(tickets.time, "time", lambda: 1000.0)
    token, expires_at = tickets.issue_ticket("sb_1", "session", ttl_sec=0)
    assert expires_at == 1001
    payload = tickets.verify_ticket(token, "sb_1", "session")
    assert payload["sub"] == "admin"
    token2, expires_at2 = tickets.issue_ticket("sb_1", "session", ttl_sec=-100)
    assert expires_at2 == 1001
    assert token2 != token


def test_tickets_are_unique():
    first, _ = tickets.issue_ticket("sb_1", "cdp", ttl_sec=60)
    second, _ = tickets.issue_ticket("sb_1", "cdp", ttl_sec=60)
    assert first != second


def test_verify_ticket_time_boundary(monkeypatch: pytest.MonkeyPatch):
    now = [1000.0]
    monkeypatch.setattr(tickets.time, "time", lambda: now[0])
    token, expires_at = tickets.issue_ticket("sb_1", "cdp", ttl_sec=10)
    assert expires_at == 1010
    assert tickets.verify_ticket(token, "sb_1", "cdp")["sid"] == "sb_1"
    now[0] = 1010.0
    assert tickets.verify_ticket(token, "sb_1", "cdp")["sid"] == "sb_1"
    now[0] = 1010.1
    with pytest.raises(tickets.InvalidTicket, match="expired"):
        tickets.verify_ticket(token, "sb_1", "cdp")


@pytest.mark.parametrize("token", [None, "", "abc", ".", "a.b.c"])
def test_verify_rejects_missing_or_malformed_tokens(token):
    with pytest.raises(tickets.InvalidTicket):
        tickets.verify_ticket(token, "sb_1", "cdp")


def test_verify_rejects_tampered_payload():
    token, _ = tickets.issue_ticket("sb_1", "cdp", ttl_sec=60)
    encoded, signature = token.split(".", 1)
    tampered = encoded[:-1] + ("A" if encoded[-1] != "A" else "B") + "." + signature
    with pytest.raises(tickets.InvalidTicket):
        tickets.verify_ticket(tampered, "sb_1", "cdp")


def test_verify_rejects_wrong_signature():
    token, _ = tickets.issue_ticket("sb_1", "cdp", ttl_sec=60)
    encoded, signature = token.split(".", 1)
    wrong = ("0" if signature[0] != "0" else "1") + signature[1:]
    with pytest.raises(tickets.InvalidTicket, match="signature"):
        tickets.verify_ticket(f"{encoded}.{wrong}", "sb_1", "cdp")


def test_verify_rejects_wrong_scope_and_sandbox():
    token, _ = tickets.issue_ticket("sb_1", "cdp", ttl_sec=60)
    with pytest.raises(tickets.InvalidTicket, match="sandbox"):
        tickets.verify_ticket(token, "sb_2", "cdp")
    with pytest.raises(tickets.InvalidTicket, match="scope"):
        tickets.verify_ticket(token, "sb_1", "session")


def test_verify_rejects_malformed_signed_payloads():
    raw = b"not-json"
    token = f"{tickets._b64encode(raw)}.{tickets._signature(raw)}"
    with pytest.raises(tickets.InvalidTicket, match="payload"):
        tickets.verify_ticket(token, "sb_1", "cdp")

    raw = b'{"sid":"sb_1","kind":"cdp","exp":"tomorrow"}'
    token = f"{tickets._b64encode(raw)}.{tickets._signature(raw)}"
    with pytest.raises(tickets.InvalidTicket, match="expired"):
        tickets.verify_ticket(token, "sb_1", "cdp")


def test_verify_rejects_invalid_base64():
    with pytest.raises(tickets.InvalidTicket, match="encoding"):
        tickets.verify_ticket("A.deadbeef", "sb_1", "cdp")
    with pytest.raises(tickets.InvalidTicket):
        tickets.verify_ticket("!!!!.deadbeef", "sb_1", "cdp")


@pytest.mark.parametrize("length", [0, 1, 2, 3, 4, 5, 31, 32, 33])
def test_base64_helpers_roundtrip(length: int):
    data = bytes(range(length))
    encoded = tickets._b64encode(data)
    assert "=" not in encoded
    assert tickets._b64decode(encoded) == data
