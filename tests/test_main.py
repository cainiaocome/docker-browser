from __future__ import annotations

import asyncio
import base64
import logging
from http.cookies import SimpleCookie
from pathlib import Path
from types import SimpleNamespace

import httpx
import pytest
from fastapi.testclient import TestClient

from app import main, tickets
from app.docker_runtime import RuntimeErrorWithLogs
from app.schemas import Action
from tests.helpers import RecordedWebSocket

AUTH = {"Authorization": "Bearer test-admin-token"}


def create_sandbox(ctx, **payload):
    response = ctx.client.post("/api/sandboxes", json=payload, headers=AUTH)
    assert response.status_code == 201, response.text
    return response.json()


def test_health_static_docs_and_admin_path_traversal(app_context):
    client = app_context.client
    health = client.get("/healthz")
    assert health.status_code == 200
    assert health.json()["status"] == "ok"
    assert health.json()["service"] == "docker-browser"

    root = client.get("/", follow_redirects=False)
    assert root.status_code == 302
    assert root.headers["location"] == "/admin"

    assert client.get("/favicon.ico").status_code == 204

    admin = client.get("/admin")
    assert admin.status_code == 200
    assert "docker-browser" in admin.text
    assert "live" in admin.text.lower()
    assert client.get("/admin/index.html").status_code == 200
    assert client.get("/admin/missing.js").status_code == 404

    openapi = client.get("/openapi.json")
    assert openapi.status_code == 200
    paths = openapi.json()["paths"]
    assert "/api/sandboxes" in paths
    assert "/api/sandboxes/{ref}/session/ticket" in paths
    assert client.get("/docs").status_code == 200

    for traversal in (
        "/admin/%2e%2e/%2e%2e/app/main.py",
        "/admin/..%2f..%2fapp%2fmain.py",
        "/admin/%2e%2e%2fapp%2fmain.py",
    ):
        response = client.get(traversal)
        assert response.status_code in {400, 404}


def test_api_requires_bearer_token(app_context):
    client = app_context.client
    assert client.get("/api/info").status_code == 401
    assert client.get("/api/info", headers={"Authorization": "Bearer wrong"}).status_code == 401
    assert client.get("/api/info", headers={"Authorization": "Basic abc"}).status_code == 401
    assert client.get("/api/info", headers=AUTH).status_code == 200
    # The scheme is matched case-insensitively.
    assert client.get("/api/info", headers={"Authorization": "bearer test-admin-token"}).status_code == 200


def test_api_info_reports_settings_and_runtime(app_context):
    client = app_context.client
    response = client.get("/api/info", headers=AUTH)
    assert response.status_code == 200
    data = response.json()
    assert data["name"] == app_context.settings.app_name
    assert data["version"] == "0.1.0"
    assert data["docker_available"] is True
    assert data["docker_error"] is None
    assert data["runtime_image"] == app_context.settings.runtime_image
    assert data["runtime_network"] == app_context.settings.runtime_network
    assert data["data_dir"] == str(app_context.settings.data_dir)
    assert data["defaults"] == {
        "url": app_context.settings.default_url,
        "width": app_context.settings.default_width,
        "height": app_context.settings.default_height,
        "locale": app_context.settings.default_locale,
        "timezone": app_context.settings.default_timezone,
    }

    app_context.runtime.available_result = (False, "daemon unreachable")
    failed = client.get("/api/info", headers=AUTH).json()
    assert failed["docker_available"] is False
    assert failed["docker_error"] == "daemon unreachable"


def test_sandbox_create_list_get_update_delete(app_context):
    client = app_context.client
    created = create_sandbox(
        ctx=app_context,
        name="Demo",
        url="https://example.org",
        width=1280,
        height=720,
        locale="zh-CN",
        timezone="Asia/Shanghai",
        http_proxy="http://proxy:8080",
    )
    sandbox_id = created["id"]
    assert created["status"] == "running"
    assert created["name"] == "Demo"
    assert created["url"] == "https://example.org"
    assert created["width"] == 1280
    assert created["height"] == 720
    assert created["locale"] == "zh-CN"
    assert created["timezone"] == "Asia/Shanghai"
    assert created["http_proxy"] == "http://proxy:8080"
    assert len(app_context.runtime.create_calls) == 1

    listed = client.get("/api/sandboxes", headers=AUTH)
    assert listed.status_code == 200
    assert [item["id"] for item in listed.json()["sandboxes"]] == [sandbox_id]

    by_name = client.get("/api/sandboxes/demo", headers=AUTH)
    assert by_name.status_code == 200
    assert by_name.json()["id"] == sandbox_id
    assert client.get(f"/api/sandboxes/{sandbox_id}", headers=AUTH).status_code == 200
    assert client.get("/api/sandboxes/missing", headers=AUTH).status_code == 404

    updated = client.patch(
        f"/api/sandboxes/{sandbox_id}",
        headers=AUTH,
        json={
            "name": "Renamed",
            "url": "https://two.example",
            "locale": "en-GB",
            "timezone": "",
            "http_proxy": "http://proxy2:8080",
            "https_proxy": "",
            "no_proxy": "",
        },
    )
    assert updated.status_code == 200
    body = updated.json()
    assert body["name"] == "Renamed"
    assert body["url"] == "https://two.example"
    assert body["locale"] == "en-GB"
    assert body["timezone"] is None
    assert body["http_proxy"] == "http://proxy2:8080"
    assert body["https_proxy"] is None
    assert body["no_proxy"] is None

    blank_name = client.patch(
        f"/api/sandboxes/{sandbox_id}", headers=AUTH, json={"name": "  "}
    )
    assert blank_name.status_code == 200
    assert blank_name.json()["name"] == "Renamed"

    create_sandbox(ctx=app_context, name="Other")
    conflict = client.patch(
        f"/api/sandboxes/{sandbox_id}", headers=AUTH, json={"name": "OTHER"}
    )
    assert conflict.status_code == 409
    invalid = client.patch(
        f"/api/sandboxes/{sandbox_id}", headers=AUTH, json={"name": "bad name"}
    )
    assert invalid.status_code == 400
    assert client.patch("/api/sandboxes/missing", headers=AUTH, json={"name": "x"}).status_code == 404

    deleted = client.delete(f"/api/sandboxes/{sandbox_id}", headers=AUTH)
    assert deleted.status_code == 204
    assert deleted.content == b""
    assert client.get(f"/api/sandboxes/{sandbox_id}", headers=AUTH).status_code == 404
    assert client.delete(f"/api/sandboxes/{sandbox_id}", headers=AUTH).status_code == 404


def test_sandbox_validation_and_defaults(app_context):
    client = app_context.client
    default = create_sandbox(ctx=app_context)
    assert default["name"] == f"sandbox-{default['id'].split('_', 1)[1]}"
    assert default["url"] == app_context.settings.default_url
    assert default["width"] == app_context.settings.default_width
    assert default["height"] == app_context.settings.default_height
    assert default["locale"] == app_context.settings.default_locale

    blank = create_sandbox(ctx=app_context, name="")
    assert blank["name"].startswith("sandbox-")

    duplicate = client.post("/api/sandboxes", headers=AUTH, json={"name": default["name"]})
    assert duplicate.status_code == 409
    assert client.post("/api/sandboxes", headers=AUTH, json={"name": "bad name"}).status_code == 400
    assert client.post("/api/sandboxes", headers=AUTH, json={"width": 100}).status_code == 422
    assert client.post("/api/sandboxes", headers=AUTH, json={"height": 100}).status_code == 422
    assert client.post("/api/sandboxes", headers=AUTH, json={"name": "x" * 64}).status_code == 422


def test_sandbox_start_stop_restart_and_error_handling(app_context):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="lifecycle")
    sandbox_id = created["id"]
    workspace = app_context.settings.sandbox_workspace_dir(sandbox_id)
    (workspace / "uploads" / "keep.txt").write_text("keep")

    stopped = client.post(f"/api/sandboxes/{sandbox_id}/stop", headers=AUTH)
    assert stopped.status_code == 200
    assert stopped.json()["status"] == "stopped"
    assert stopped.json()["host"] is None
    assert stopped.json()["container_id"] is None
    assert (workspace / "uploads" / "keep.txt").read_text() == "keep"
    assert client.post(f"/api/sandboxes/{sandbox_id}/stop", headers=AUTH).status_code == 200

    started = client.post(f"/api/sandboxes/{sandbox_id}/start", headers=AUTH)
    assert started.status_code == 200
    assert started.json()["status"] == "running"
    assert started.json()["container_id"] != created["container_id"]
    assert (workspace / "uploads" / "keep.txt").read_text() == "keep"
    assert client.post(f"/api/sandboxes/{sandbox_id}/start", headers=AUTH).json()["container_id"] == started.json()["container_id"]

    restarted = client.post(f"/api/sandboxes/{sandbox_id}/restart", headers=AUTH)
    assert restarted.status_code == 200
    assert restarted.json()["status"] == "running"
    assert restarted.json()["container_id"] != started.json()["container_id"]

    app_context.runtime.wait_error = RuntimeErrorWithLogs("CDP timeout")
    failed = client.post("/api/sandboxes", headers=AUTH, json={"name": "broken"})
    assert failed.status_code == 502
    assert failed.json()["detail"] == "failed to start sandbox: CDP timeout"
    record = client.get("/api/sandboxes/broken", headers=AUTH).json()
    assert record["status"] == "error"
    assert "CDP timeout" in record["error"]
    assert client.post("/api/sandboxes/broken/start", headers=AUTH).status_code == 502
    assert client.post("/api/sandboxes/broken/restart", headers=AUTH).status_code == 502

    assert client.post("/api/sandboxes/missing/stop", headers=AUTH).status_code == 404
    assert client.post("/api/sandboxes/missing/start", headers=AUTH).status_code == 404
    assert client.post("/api/sandboxes/missing/restart", headers=AUTH).status_code == 404


def test_logs_endpoint(app_context):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="logs")
    response = client.get(f"/api/sandboxes/{created['id']}/logs?tail=7", headers=AUTH)
    assert response.status_code == 200
    assert response.json() == {"logs": app_context.runtime.logs_value}
    assert app_context.runtime.logs_tail == 7
    assert client.get(f"/api/sandboxes/{created['id']}/logs?tail=0", headers=AUTH).status_code == 422
    assert client.get(f"/api/sandboxes/{created['id']}/logs?tail=2001", headers=AUTH).status_code == 422
    assert client.get("/api/sandboxes/missing/logs", headers=AUTH).status_code == 404


def test_browser_info_endpoint(app_context, monkeypatch: pytest.MonkeyPatch):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="info")
    assert client.get("/api/sandboxes/missing/browser/info", headers=AUTH).status_code == 404
    monkeypatch.setattr(
        app_context.manager,
        "browser_info",
        lambda ref: {"sandbox_id": created["id"], "ref": ref, "pages": []},
    )
    response = client.get(f"/api/sandboxes/{created['id']}/browser/info", headers=AUTH)
    assert response.status_code == 200
    assert response.json()["sandbox_id"] == created["id"]


def test_browser_control_endpoints_and_error_mapping(app_context, monkeypatch: pytest.MonkeyPatch):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="browser")
    sandbox_id = created["id"]
    calls = []

    async def fake_navigate(sandbox, port, url):
        calls.append(("navigate", sandbox["id"], port, url))
        return {"frameId": "frame-1"}

    async def fake_actions(sandbox, port, actions, *, continue_on_error=False):
        calls.append(("actions", sandbox["id"], port, actions, continue_on_error))
        return {"ok": True, "executed": len(actions), "errors": []}

    async def fake_command(sandbox, port, method, params):
        calls.append(("command", sandbox["id"], port, method, params))
        return {"value": method}

    monkeypatch.setattr(main.cdp, "navigate", fake_navigate)
    monkeypatch.setattr(main.cdp, "execute_actions", fake_actions)
    monkeypatch.setattr(main.cdp, "raw_command", fake_command)

    response = client.post(
        f"/api/sandboxes/{sandbox_id}/browser/navigate",
        headers=AUTH,
        json={"url": "https://example.org"},
    )
    assert response.status_code == 200
    assert response.json() == {"ok": True, "result": {"frameId": "frame-1"}}

    actions_payload = {
        "actions": [{"type": "reload"}, {"type": "wait", "ms": 10}],
        "continue_on_error": True,
    }
    response = client.post(
        f"/api/sandboxes/{sandbox_id}/browser/actions", headers=AUTH, json=actions_payload
    )
    assert response.status_code == 200
    assert response.json()["executed"] == 2
    action_call = calls[-1]
    assert action_call[0] == "actions"
    assert action_call[4] is True
    assert all(isinstance(action, Action) for action in action_call[3])

    response = client.post(
        f"/api/sandboxes/{sandbox_id}/browser/command",
        headers=AUTH,
        json={"method": "Runtime.evaluate", "params": {"expression": "1"}},
    )
    assert response.status_code == 200
    assert response.json() == {"result": {"value": "Runtime.evaluate"}}
    assert calls[-1] == ("command", sandbox_id, app_context.settings.cdp_port, "Runtime.evaluate", {"expression": "1"})

    async def failing_navigate(*args):
        raise httpx.ConnectError("browser down")

    async def failing_actions(*args, **kwargs):
        raise RuntimeErrorWithLogs("actions failed")

    async def failing_command(*args):
        raise RuntimeError("command failed")

    monkeypatch.setattr(main.cdp, "navigate", failing_navigate)
    monkeypatch.setattr(main.cdp, "execute_actions", failing_actions)
    monkeypatch.setattr(main.cdp, "raw_command", failing_command)

    nav_error = client.post(
        f"/api/sandboxes/{sandbox_id}/browser/navigate",
        headers=AUTH,
        json={"url": "https://example.org"},
    )
    assert nav_error.status_code == 502
    assert "navigate failed: browser down" in nav_error.json()["detail"]

    action_error = client.post(
        f"/api/sandboxes/{sandbox_id}/browser/actions",
        headers=AUTH,
        json={"actions": [{"type": "reload"}]},
    )
    assert action_error.status_code == 502
    assert "browser actions failed: actions failed" in action_error.json()["detail"]

    command_error = client.post(
        f"/api/sandboxes/{sandbox_id}/browser/command",
        headers=AUTH,
        json={"method": "Page.enable"},
    )
    assert command_error.status_code == 502
    assert "browser command failed: command failed" in command_error.json()["detail"]

    client.post(f"/api/sandboxes/{sandbox_id}/stop", headers=AUTH)
    stopped = client.post(
        f"/api/sandboxes/{sandbox_id}/browser/navigate",
        headers=AUTH,
        json={"url": "https://example.org"},
    )
    assert stopped.status_code == 409


def test_browser_screenshot_endpoints(app_context, monkeypatch: pytest.MonkeyPatch):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="screenshots")
    sandbox_id = created["id"]
    calls = []

    async def fake_page_screenshot(sandbox, port, image_format, quality):
        calls.append((sandbox["id"], port, image_format, quality))
        return b"page-png"

    monkeypatch.setattr(main.cdp, "page_screenshot", fake_page_screenshot)

    page = client.get(
        f"/api/sandboxes/{sandbox_id}/browser/screenshot?type=page&format=png",
        headers=AUTH,
    )
    assert page.status_code == 200
    assert page.content == b"page-png"
    assert page.headers["content-type"] == "image/png"
    assert page.headers["cache-control"] == "no-store"
    assert calls[-1] == (sandbox_id, app_context.settings.cdp_port, "png", 80)

    jpeg = client.get(
        f"/api/sandboxes/{sandbox_id}/browser/screenshot?type=page&format=jpeg&quality=35",
        headers=AUTH,
    )
    assert jpeg.status_code == 200
    assert jpeg.headers["content-type"] == "image/jpeg"
    assert calls[-1][2:] == ("jpeg", 35)

    window = client.get(
        f"/api/sandboxes/{sandbox_id}/browser/screenshot?type=window&format=png",
        headers=AUTH,
    )
    assert window.status_code == 200
    assert window.content == app_context.runtime.window_screenshot_bytes
    assert window.headers["content-type"] == "image/png"

    bad_window = client.get(
        f"/api/sandboxes/{sandbox_id}/browser/screenshot?type=window&format=jpeg",
        headers=AUTH,
    )
    assert bad_window.status_code == 422

    app_context.runtime.window_screenshot_error = RuntimeErrorWithLogs("scrot failed")
    failed_window = client.get(
        f"/api/sandboxes/{sandbox_id}/browser/screenshot?type=window",
        headers=AUTH,
    )
    assert failed_window.status_code == 502
    assert "screenshot failed: scrot failed" in failed_window.json()["detail"]

    async def failing_page(*args):
        raise RuntimeError("cdp screenshot failed")

    monkeypatch.setattr(main.cdp, "page_screenshot", failing_page)
    failed_page = client.get(
        f"/api/sandboxes/{sandbox_id}/browser/screenshot?type=page",
        headers=AUTH,
    )
    assert failed_page.status_code == 502
    assert "screenshot failed: cdp screenshot failed" in failed_page.json()["detail"]

    assert client.get("/api/sandboxes/missing/browser/screenshot", headers=AUTH).status_code == 404
    client.post(f"/api/sandboxes/{sandbox_id}/stop", headers=AUTH)
    assert client.get(f"/api/sandboxes/{sandbox_id}/browser/screenshot", headers=AUTH).status_code == 409


def test_files_endpoints_and_upload_limit(app_context):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="files")
    sandbox_id = created["id"]
    workspace = app_context.settings.sandbox_workspace_dir(sandbox_id)

    upload = client.put(
        f"/api/sandboxes/{sandbox_id}/files/uploads/hello.txt",
        headers=AUTH,
        content=b"hello world",
    )
    assert upload.status_code == 200
    assert upload.json() == {"path": "uploads/hello.txt", "size": 11}
    assert (workspace / "uploads" / "hello.txt").read_bytes() == b"hello world"

    root_listing = client.get(f"/api/sandboxes/{sandbox_id}/files", headers=AUTH)
    assert root_listing.status_code == 200
    assert root_listing.json()["path"] == ""
    assert [entry["name"] for entry in root_listing.json()["entries"]] == ["downloads", "uploads"]

    listing = client.get(
        f"/api/sandboxes/{sandbox_id}/files?path=uploads", headers=AUTH
    )
    assert listing.status_code == 200
    assert listing.json()["path"] == "uploads"
    assert listing.json()["entries"][0]["name"] == "hello.txt"

    download = client.get(
        f"/api/sandboxes/{sandbox_id}/files/uploads/hello.txt", headers=AUTH
    )
    assert download.status_code == 200
    assert download.content == b"hello world"
    assert "hello.txt" in download.headers.get("content-disposition", "")

    too_large = client.put(
        f"/api/sandboxes/{sandbox_id}/files/uploads/big.bin",
        headers=AUTH,
        content=b"x" * (app_context.settings.max_upload_bytes + 1),
    )
    assert too_large.status_code == 413
    assert "upload limit" in too_large.json()["detail"]

    assert client.get(f"/api/sandboxes/{sandbox_id}/files?path=missing", headers=AUTH).status_code == 404
    assert client.get(
        f"/api/sandboxes/{sandbox_id}/files?path=uploads/hello.txt", headers=AUTH
    ).status_code == 400
    assert client.get(
        f"/api/sandboxes/{sandbox_id}/files/uploads/missing.txt", headers=AUTH
    ).status_code == 404
    assert client.get(
        f"/api/sandboxes/{sandbox_id}/files/uploads", headers=AUTH
    ).status_code == 400

    escape = app_context.settings.data_dir / "sandboxes" / "escape.txt"
    traversal = client.put(
        f"/api/sandboxes/{sandbox_id}/files/%2e%2e%2f%2e%2e%2fescape.txt",
        headers=AUTH,
        content=b"escape",
    )
    assert traversal.status_code in {400, 404}
    assert not escape.exists()

    delete_file = client.delete(
        f"/api/sandboxes/{sandbox_id}/files/uploads/hello.txt", headers=AUTH
    )
    assert delete_file.status_code == 204
    assert delete_file.content == b""
    assert client.delete(
        f"/api/sandboxes/{sandbox_id}/files/uploads/hello.txt", headers=AUTH
    ).status_code == 404


def test_cdp_and_session_ticket_endpoints(app_context):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="tickets")
    sandbox_id = created["id"]

    cdp_response = client.post(
        f"/api/sandboxes/{sandbox_id}/cdp/ticket", headers=AUTH, json={}
    )
    assert cdp_response.status_code == 200
    cdp_data = cdp_response.json()
    assert cdp_data["sandbox_id"] == sandbox_id
    assert cdp_data["cdp_url"].startswith(
        f"ws://testserver/api/sandboxes/{sandbox_id}/cdp/browser?ticket="
    )
    payload = tickets.verify_ticket(cdp_data["ticket"], sandbox_id, "cdp")
    assert payload["kind"] == "cdp"
    assert payload["exp"] == cdp_data["expires_at"]
    assert 31535990 <= payload["exp"] - payload["iat"] <= 31536000

    custom = client.post(
        f"/api/sandboxes/{sandbox_id}/cdp/ticket", headers=AUTH, json={"ttl_sec": 60}
    )
    assert custom.status_code == 200
    custom_payload = tickets.verify_ticket(custom.json()["ticket"], sandbox_id, "cdp")
    assert 55 <= custom_payload["exp"] - custom_payload["iat"] <= 60
    for bad_ttl in (29, 31536001):
        assert client.post(
            f"/api/sandboxes/{sandbox_id}/cdp/ticket", headers=AUTH, json={"ttl_sec": bad_ttl}
        ).status_code == 422

    session_response = client.post(
        f"/api/sandboxes/{sandbox_id}/session/ticket", headers=AUTH, json={}
    )
    assert session_response.status_code == 200
    session_data = session_response.json()
    assert session_data["sandbox_id"] == sandbox_id
    assert session_data["session_url"].startswith(
        f"http://testserver/session/{sandbox_id}?ticket="
    )
    session_payload = tickets.verify_ticket(session_data["ticket"], sandbox_id, "session")
    assert session_payload["kind"] == "session"
    assert 115 <= session_payload["exp"] - session_payload["iat"] <= 120

    assert client.post(
        f"/api/sandboxes/{sandbox_id}/session/ticket", headers=AUTH, json={"ttl_sec": 30}
    ).status_code == 200
    for bad_ttl in (29, 3601):
        assert client.post(
            f"/api/sandboxes/{sandbox_id}/session/ticket", headers=AUTH, json={"ttl_sec": bad_ttl}
        ).status_code == 422

    client.post(f"/api/sandboxes/{sandbox_id}/stop", headers=AUTH)
    assert client.post(
        f"/api/sandboxes/{sandbox_id}/cdp/ticket", headers=AUTH, json={}
    ).status_code == 409
    assert client.post(
        f"/api/sandboxes/{sandbox_id}/session/ticket", headers=AUTH, json={}
    ).status_code == 409
    assert client.post("/api/sandboxes/missing/cdp/ticket", headers=AUTH, json={}).status_code == 404


def test_session_entry_redirects_with_correct_novnc_websocket_path(app_context):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="novnc")
    sandbox_id = created["id"]
    ticket_response = client.post(
        f"/api/sandboxes/{sandbox_id}/session/ticket", headers=AUTH, json={}
    )
    ticket = ticket_response.json()["ticket"]

    response = client.get(
        f"/session/{sandbox_id}?ticket={ticket}", follow_redirects=False
    )
    assert response.status_code == 302
    location = response.headers["location"]
    assert location == (
        f"/session/{sandbox_id}/vnc.html"
        "?autoconnect=true&resize=scale&reconnect=true&reconnect_delay=1500"
        f"&path=session/{sandbox_id}/websockify&bell=off"
    )
    # Regression guard: noVNC 1.3 prepends a slash to path, so a bare
    # "websockify" would connect to /websockify and fail with 404.
    assert "path=websockify" not in location
    assert f"path=session/{sandbox_id}/websockify" in location

    cookie_header = response.headers["set-cookie"]
    cookies = SimpleCookie()
    cookies.load(cookie_header)
    morsel = cookies[main.SESSION_COOKIE]
    assert morsel["path"] == f"/session/{sandbox_id}"
    assert morsel["samesite"].lower() == "lax"
    assert "httponly" in cookie_header.lower()
    assert "secure" not in cookie_header.lower()
    cookie_payload = tickets.verify_ticket(morsel.value, sandbox_id, "session_cookie")
    assert cookie_payload["kind"] == "session_cookie"

    assert client.get(f"/session/{sandbox_id}/", follow_redirects=False).status_code == 401
    assert client.get(f"/session/{sandbox_id}?ticket=bad", follow_redirects=False).status_code == 401
    assert client.get("/session/missing", follow_redirects=False).status_code == 404


def test_session_entry_uses_public_url_and_secure_cookie(app_context, monkeypatch: pytest.MonkeyPatch):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="https")
    sandbox_id = created["id"]
    monkeypatch.setattr(
        main,
        "settings",
        app_context.make_settings(public_url="https://browser.example.com/"),
    )

    cdp_ticket = client.post(
        f"/api/sandboxes/{sandbox_id}/cdp/ticket", headers=AUTH, json={}
    ).json()
    assert cdp_ticket["cdp_url"].startswith(
        f"wss://browser.example.com/api/sandboxes/{sandbox_id}/cdp/browser?ticket="
    )
    session_ticket = client.post(
        f"/api/sandboxes/{sandbox_id}/session/ticket", headers=AUTH, json={}
    ).json()
    assert session_ticket["session_url"].startswith(
        f"https://browser.example.com/session/{sandbox_id}?ticket="
    )
    response = client.get(
        f"/session/{sandbox_id}?ticket={session_ticket['ticket']}", follow_redirects=False
    )
    assert response.status_code == 302
    set_cookie = response.headers["set-cookie"].lower()
    assert "secure" in set_cookie
    assert f"path=/session/{sandbox_id}" in set_cookie
    assert f"path=session/{sandbox_id}/websockify&bell=off" in response.headers["location"]


def test_session_asset_proxy(app_context, monkeypatch: pytest.MonkeyPatch):
    client = app_context.client
    created = create_sandbox(ctx=app_context, name="assets")
    sandbox_id = created["id"]
    cookie_token, _ = tickets.issue_ticket(sandbox_id, "session_cookie", ttl_sec=60)
    headers = {"Cookie": f"{main.SESSION_COOKIE}={cookie_token}"}
    requests = []

    class FakeResponse:
        def __init__(self, status_code=200, content=b"<html>vnc</html>", headers=None):
            self.status_code = status_code
            self.content = content
            self.headers = headers or {"content-type": "text/html; charset=utf-8"}

    class FakeAsyncClient:
        def __init__(self, *args, **kwargs):
            self.kwargs = kwargs

        async def __aenter__(self):
            return self

        async def __aexit__(self, *args):
            return False

        async def get(self, url):
            requests.append({"url": url, "kwargs": self.kwargs})
            if getattr(self, "error", None):
                raise self.error
            return response_holder["response"]

    response_holder = {"response": FakeResponse()}
    monkeypatch.setattr(main.httpx, "AsyncClient", FakeAsyncClient)

    vnc = client.get(
        f"/session/{sandbox_id}/vnc.html?autoconnect=true&path=session/{sandbox_id}/websockify",
        headers=headers,
    )
    assert vnc.status_code == 200
    assert vnc.content == b"<html>vnc</html>"
    assert vnc.headers["content-type"] == "text/html; charset=utf-8"
    assert vnc.headers["cache-control"] == "no-store"
    assert requests[-1]["url"] == (
        f"http://{created['host']}:{created['session_port']}/vnc.html"
        f"?autoconnect=true&path=session/{sandbox_id}/websockify"
    )
    assert requests[-1]["kwargs"]["trust_env"] is False

    # Upstream status is passed through safely.
    response_holder["response"] = FakeResponse(status_code=404, content=b"missing", headers={})
    not_found = client.get(f"/session/{sandbox_id}/app/ui.js", headers=headers)
    assert not_found.status_code == 404
    assert not_found.headers["cache-control"] == "no-store"

    class FailingClient(FakeAsyncClient):
        async def get(self, url):
            raise httpx.ConnectError("session upstream down")

    monkeypatch.setattr(main.httpx, "AsyncClient", FailingClient)
    failed = client.get(f"/session/{sandbox_id}/vnc.html", headers=headers)
    assert failed.status_code == 502
    assert failed.json()["detail"] == "session proxy unavailable"

    assert client.get(f"/session/{sandbox_id}/vnc.html").status_code == 401
    assert client.get(
        f"/session/{sandbox_id}/vnc.html",
        headers={"Cookie": f"{main.SESSION_COOKIE}=bad"},
    ).status_code == 401

    app_context.manager.stop(sandbox_id)
    stopped = client.get(f"/session/{sandbox_id}/vnc.html", headers=headers)
    assert stopped.status_code == 409


def test_cdp_websocket_proxy_auth_and_upstream(app_context, monkeypatch: pytest.MonkeyPatch):
    created = create_sandbox(ctx=app_context, name="cdp-ws")
    sandbox_id = created["id"]
    ticket = tickets.issue_ticket(sandbox_id, "cdp", ttl_sec=60)[0]
    monkeypatch.setattr(
        main.cdp,
        "browser_ws_url",
        lambda sandbox, port: _async_return("ws://browser:9222/devtools/browser/abc"),
    )
    proxy_calls = []

    async def fake_proxy(websocket, upstream_url, *, max_size=32 * 1024 * 1024):
        proxy_calls.append((websocket, upstream_url, max_size))

    monkeypatch.setattr(main, "proxy_websocket", fake_proxy)

    async def scenario():
        websocket = RecordedWebSocket(query_params={"ticket": ticket})
        await main.cdp_ws_proxy(websocket, sandbox_id)
        assert proxy_calls == [(websocket, "ws://browser:9222/devtools/browser/abc", 32 * 1024 * 1024)]

        missing_sandbox = RecordedWebSocket(query_params={"ticket": ticket})
        await main.cdp_ws_proxy(missing_sandbox, "sb_missing")
        assert missing_sandbox.closed == [(4404, "sandbox not found")]

        bad_ticket = RecordedWebSocket(query_params={"ticket": "bad"})
        await main.cdp_ws_proxy(bad_ticket, sandbox_id)
        assert bad_ticket.closed and bad_ticket.closed[-1][0] == 4401

        no_ticket = RecordedWebSocket(query_params={})
        await main.cdp_ws_proxy(no_ticket, sandbox_id)
        assert no_ticket.closed and no_ticket.closed[-1][0] == 4401

        app_context.manager.stop(sandbox_id)
        stopped = RecordedWebSocket(query_params={"ticket": ticket})
        await main.cdp_ws_proxy(stopped, sandbox_id)
        assert stopped.closed == [(4409, "sandbox is not running")]

    asyncio.run(scenario())

    app_context.manager.start(sandbox_id)
    proxy_calls.clear()

    async def bad_browser_url(sandbox, port):
        raise RuntimeError("browser unavailable")

    monkeypatch.setattr(main.cdp, "browser_ws_url", bad_browser_url)

    async def failure_scenario():
        websocket = RecordedWebSocket(query_params={"ticket": ticket})
        await main.cdp_ws_proxy(websocket, sandbox_id)
        assert websocket.closed == [(1011, "browser unavailable")]

    asyncio.run(failure_scenario())


async def _async_return(value):
    return value


def test_session_websocket_proxy_auth_and_upstream(app_context, monkeypatch: pytest.MonkeyPatch):
    created = create_sandbox(ctx=app_context, name="novnc-ws")
    sandbox_id = created["id"]
    cookie_token = tickets.issue_ticket(sandbox_id, "session_cookie", ttl_sec=60)[0]
    proxy_calls = []

    async def fake_proxy(websocket, upstream_url, *, max_size=32 * 1024 * 1024):
        proxy_calls.append((websocket, upstream_url, max_size))

    monkeypatch.setattr(main, "proxy_websocket", fake_proxy)

    async def scenario():
        websocket = RecordedWebSocket(
            cookies={main.SESSION_COOKIE: cookie_token},
            url=SimpleNamespace(query="token=abc&foo=bar"),
        )
        await main.session_websockify_proxy(websocket, sandbox_id)
        assert proxy_calls == [
            (
                websocket,
                f"ws://{created['host']}:{created['session_port']}/websockify?token=abc&foo=bar",
                32 * 1024 * 1024,
            )
        ]

        no_cookie = RecordedWebSocket(cookies={})
        await main.session_websockify_proxy(no_cookie, sandbox_id)
        assert no_cookie.closed and no_cookie.closed[-1][0] == 4401

        bad_cookie = RecordedWebSocket(cookies={main.SESSION_COOKIE: "bad"})
        await main.session_websockify_proxy(bad_cookie, sandbox_id)
        assert bad_cookie.closed and bad_cookie.closed[-1][0] == 4401

        app_context.manager.stop(sandbox_id)
        stopped = RecordedWebSocket(cookies={main.SESSION_COOKIE: cookie_token})
        await main.session_websockify_proxy(stopped, sandbox_id)
        assert stopped.closed and stopped.closed[-1][0] == 4401
        assert "not running" in stopped.closed[-1][1]

    asyncio.run(scenario())


def test_lifespan_starts_manager_and_warns_on_insecure_defaults(
    app_context, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
):
    startup_calls = []

    class FakeManager:
        def startup(self):
            startup_calls.append(True)

        def reconcile(self):
            return None

    monkeypatch.setattr(main, "manager", FakeManager())
    monkeypatch.setattr(
        main,
        "settings",
        app_context.make_settings(
            admin_token="dev-admin-token",
            ticket_secret_is_generated=True,
            reconcile_interval_sec=60,
        ),
    )
    caplog.set_level(logging.WARNING)
    with TestClient(main.app) as client:
        assert client.get("/healthz").status_code == 200
    assert startup_calls == [True]
    messages = [record.getMessage() for record in caplog.records]
    assert any("insecure default" in message for message in messages)
    assert any("BROWSER_TICKET_SECRET is not set" in message for message in messages)
