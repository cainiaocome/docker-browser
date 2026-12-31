from __future__ import annotations

import asyncio
import base64
import json
from contextlib import suppress

import pytest
from websockets.exceptions import ConnectionClosed

from app import cdp
from app.schemas import Action

SANDBOX = {"id": "sb_1", "host": "172.18.0.5", "cdp_port": 9223}


def test_normalize_cdp_url():
    assert (
        cdp.normalize_cdp_url("http://127.0.0.1:9222/devtools/page/ABC?x=1#frag", "sandbox", 9223)
        == "ws://sandbox:9223/devtools/page/ABC?x=1#frag"
    )
    assert (
        cdp.normalize_cdp_url("ws://127.0.0.1:9222/devtools/browser/ID", "sandbox", 9223)
        == "ws://sandbox:9223/devtools/browser/ID"
    )
    assert (
        cdp.normalize_cdp_url("https://old.example/ws", "sandbox", 9223)
        == "wss://sandbox:9223/ws"
    )
    assert cdp.normalize_cdp_url("", "sandbox", 9223) == "ws://sandbox:9223"
    assert cdp.cdp_base_url(SANDBOX, 9223) == "http://172.18.0.5:9223"


def test_browser_ws_url(monkeypatch: pytest.MonkeyPatch):
    async def fake_json_get(url: str, timeout: float = 4.0):
        assert url == "http://172.18.0.5:9223/json/version"
        return {"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/ABC"}

    monkeypatch.setattr(cdp, "_json_get", fake_json_get)
    result = asyncio.run(cdp.browser_ws_url(SANDBOX, 9223))
    assert result == "ws://172.18.0.5:9223/devtools/browser/ABC"

    async def missing(url: str, timeout: float = 4.0):
        return {}

    monkeypatch.setattr(cdp, "_json_get", missing)
    with pytest.raises(RuntimeError, match="did not report"):
        asyncio.run(cdp.browser_ws_url(SANDBOX, 9223))

    async def wrong(url: str, timeout: float = 4.0):
        return []

    monkeypatch.setattr(cdp, "_json_get", wrong)
    with pytest.raises(RuntimeError, match="did not report"):
        asyncio.run(cdp.browser_ws_url(SANDBOX, 9223))


def test_page_targets_filters_type(monkeypatch: pytest.MonkeyPatch):
    async def fake_json_get(url: str, timeout: float = 4.0):
        assert url.endswith("/json/list")
        return [
            {"id": "p1", "type": "page"},
            {"id": "w1", "type": "worker"},
            "bad",
            None,
        ]

    monkeypatch.setattr(cdp, "_json_get", fake_json_get)
    targets = asyncio.run(cdp._page_targets(SANDBOX, 9223))
    assert [target["id"] for target in targets] == ["p1"]

    async def non_list(url: str, timeout: float = 4.0):
        return {"type": "page"}

    monkeypatch.setattr(cdp, "_json_get", non_list)
    assert asyncio.run(cdp._page_targets(SANDBOX, 9223)) == []


def test_page_ws_url_uses_existing_target(monkeypatch: pytest.MonkeyPatch):
    target = {"id": "p1", "type": "page", "webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/page/p1"}

    async def fake_targets(sandbox, cdp_port):
        return [target]

    monkeypatch.setattr(cdp, "_page_targets", fake_targets)
    result = asyncio.run(cdp.page_ws_url(SANDBOX, 9223))
    assert result == "ws://172.18.0.5:9223/devtools/page/p1"


def test_page_ws_url_creates_target_when_none_open(monkeypatch: pytest.MonkeyPatch):
    target = {"id": "p2", "type": "page", "webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/page/p2"}
    calls = []

    async def fake_targets(sandbox, cdp_port):
        return [] if not calls else [target]

    async def fake_browser_ws_url(sandbox, cdp_port):
        assert cdp_port == 9223
        return "ws://172.18.0.5:9223/devtools/browser/browser1"

    class FakeConnection:
        def __init__(self, ws_url):
            self.ws_url = ws_url

        async def __aenter__(self):
            calls.append(("enter", self.ws_url))
            return self

        async def __aexit__(self, *args):
            return False

        async def call(self, method, params=None, *, timeout_sec=None):
            calls.append((method, params))
            return {"targetId": "p2"}

    monkeypatch.setattr(cdp, "_page_targets", fake_targets)
    monkeypatch.setattr(cdp, "browser_ws_url", fake_browser_ws_url)
    monkeypatch.setattr(cdp, "CdpConnection", FakeConnection)
    result = asyncio.run(cdp.page_ws_url(SANDBOX, 9223))
    assert result == "ws://172.18.0.5:9223/devtools/page/p2"
    assert ("Target.createTarget", {"url": "about:blank"}) in calls


def test_page_ws_url_errors(monkeypatch: pytest.MonkeyPatch):
    async def no_targets(sandbox, cdp_port):
        return []

    monkeypatch.setattr(cdp, "_page_targets", no_targets)

    async def bad_browser(sandbox, cdp_port):
        raise RuntimeError("browser down")

    monkeypatch.setattr(cdp, "browser_ws_url", bad_browser)

    class NoopConnection:
        def __init__(self, ws_url):
            pass

        async def __aenter__(self):
            return self

        async def __aexit__(self, *args):
            return False

        async def call(self, *args, **kwargs):
            return {}

    monkeypatch.setattr(cdp, "CdpConnection", NoopConnection)
    with pytest.raises(RuntimeError, match="no browser page is open"):
        asyncio.run(cdp.page_ws_url(SANDBOX, 9223))

    async def good_browser(sandbox, cdp_port):
        return "ws://172.18.0.5:9223/devtools/browser/browser1"

    monkeypatch.setattr(cdp, "browser_ws_url", good_browser)
    with pytest.raises(RuntimeError, match="no browser page is open"):
        asyncio.run(cdp.page_ws_url(SANDBOX, 9223))


def test_page_ws_url_missing_ws_url(monkeypatch: pytest.MonkeyPatch):
    async def targets(sandbox, cdp_port):
        return [{"id": "p1", "type": "page"}]

    monkeypatch.setattr(cdp, "_page_targets", targets)
    with pytest.raises(RuntimeError, match="no WebSocket debugger URL"):
        asyncio.run(cdp.page_ws_url(SANDBOX, 9223))


def test_cdp_connection_lifecycle_and_call(monkeypatch: pytest.MonkeyPatch):
    class FakeWS:
        def __init__(self, messages):
            self.messages = list(messages)
            self.sent = []
            self.closed = False

        async def send(self, message):
            self.sent.append(json.loads(message))

        async def recv(self):
            value = self.messages.pop(0)
            if isinstance(value, BaseException):
                raise value
            return value

        async def close(self):
            self.closed = True

    ws = FakeWS(
        [
            '{"method":"event","params":{}}',
            "not-json",
            '{"id":1,"result":{"ok":true}}',
            '{"id":2,"result":{"ok":true}}',
        ]
    )

    async def fake_connect(url, **kwargs):
        assert url == "ws://example/ws"
        assert kwargs["max_size"] == 32 * 1024 * 1024
        return ws

    monkeypatch.setattr(cdp, "connect_ws", fake_connect)

    async def scenario():
        async with cdp.CdpConnection("ws://example/ws") as conn:
            result = await conn.call("Runtime.evaluate", {"expression": "1"})
            assert result == {"ok": True}
            assert ws.sent == [{"id": 1, "method": "Runtime.evaluate", "params": {"expression": "1"}}]
            result2 = await conn.call("Page.enable")
            assert result2 == {"ok": True}
            assert ws.sent[-1]["id"] == 2
        assert conn._ws is None
        assert ws.closed is True

    asyncio.run(scenario())


def test_cdp_connection_call_errors():
    class FakeWS:
        def __init__(self, responses):
            self.responses = list(responses)
            self.sent = []

        async def send(self, message):
            self.sent.append(json.loads(message))

        async def recv(self):
            value = self.responses.pop(0)
            if isinstance(value, BaseException):
                raise value
            if isinstance(value, float):
                await asyncio.sleep(value)
                return '{"id":1,"result":{}}'
            return value

    async def scenario():
        conn = cdp.CdpConnection("ws://x")
        with pytest.raises(RuntimeError, match="not open"):
            await conn.call("Page.enable")

        conn._ws = FakeWS(['{"id":1,"error":{"message":"bad command"}}'])
        with pytest.raises(RuntimeError, match="bad command"):
            await conn.call("Bad.method")

        conn._counter = 0
        conn._ws = FakeWS(['{"id":1,"error":"plain error"}'])
        with pytest.raises(RuntimeError, match="plain error"):
            await conn.call("Bad.method")

        conn._counter = 0
        conn._ws = FakeWS([ConnectionClosed(None, None)])
        with pytest.raises(RuntimeError, match="closed"):
            await conn.call("Page.enable")

        conn._counter = 0
        conn._ws = FakeWS([10.0])
        with pytest.raises(RuntimeError, match="timed out"):
            await conn.call("Page.enable", timeout_sec=0.001)

    asyncio.run(scenario())


def test_key_event_payloads():
    enter = cdp._key_event_payload("Enter")
    assert enter[0]["type"] == "keyDown"
    assert enter[0]["key"] == "Enter"
    assert enter[0]["code"] == "Enter"
    assert enter[0]["windowsVirtualKeyCode"] == 13
    assert enter[0]["text"] == "\r"
    assert enter[1]["type"] == "keyUp"

    space = cdp._key_event_payload(" ")
    assert space[0]["key"] == " "
    assert space[0]["code"] == "Space"
    assert space[0]["text"] == " "

    letter = cdp._key_event_payload("a")
    assert letter[0]["key"] == "a"
    assert letter[0]["code"] == "KeyA"
    assert letter[0]["windowsVirtualKeyCode"] == ord("A")
    assert letter[0]["text"] == "a"
    assert letter[0]["type"] == "keyDown"

    shifted = cdp._key_event_payload("Shift+a")
    assert shifted[0]["key"] == "A"
    assert shifted[0]["text"] == "A"
    assert shifted[0]["modifiers"] == 8

    combo = cdp._key_event_payload("Control+Shift+A")
    assert combo[0]["modifiers"] == 10
    assert combo[0]["key"] == "A"
    assert "text" not in combo[0]
    assert combo[0]["type"] == "keyDown"

    digit = cdp._key_event_payload("5")
    assert digit[0]["code"] == "Digit5"
    assert digit[0]["windowsVirtualKeyCode"] == ord("5")

    symbol = cdp._key_event_payload("!")
    assert symbol[0]["code"] == ""
    assert symbol[0]["windowsVirtualKeyCode"] == ord("!")
    assert symbol[0]["text"] == "!"

    arrow = cdp._key_event_payload("ArrowDown")
    assert arrow[0]["type"] == "rawKeyDown"
    assert arrow[0]["key"] == "ArrowDown"

    for bad in ("", "++", "Control+", "NotAKey", "Hyper+a"):
        with pytest.raises(ValueError):
            cdp._key_event_payload(bad)


class RecordingConnection:
    def __init__(self, calls=None, failure=None):
        self.calls = calls if calls is not None else []
        self.failure = failure

    async def call(self, method, params=None, *, timeout_sec=None):
        self.calls.append((method, params, timeout_sec))
        if self.failure and method in self.failure:
            raise self.failure[method]
        return {"method": method}


def test_dispatch_actions():
    async def scenario():
        conn = RecordingConnection()
        await cdp._dispatch_action(conn, Action(type="wait", ms=0))
        assert conn.calls == []

        await cdp._dispatch_action(conn, Action(type="goto", url="https://example.org"))
        assert conn.calls[-1] == ("Page.navigate", {"url": "https://example.org"}, None)

        await cdp._dispatch_action(conn, Action(type="navigate", url="https://two.example"))
        assert conn.calls[-1] == ("Page.navigate", {"url": "https://two.example"}, None)

        await cdp._dispatch_action(conn, Action(type="reload"))
        assert conn.calls[-1] == ("Page.reload", {}, None)

        await cdp._dispatch_action(conn, Action(type="click", x=10, y=20))
        assert [call[0] for call in conn.calls[-3:]] == [
            "Input.dispatchMouseEvent",
            "Input.dispatchMouseEvent",
            "Input.dispatchMouseEvent",
        ]
        assert conn.calls[-3][1]["type"] == "mouseMoved"
        assert conn.calls[-2][1]["button"] == "left"
        assert conn.calls[-2][1]["buttons"] == 1
        assert conn.calls[-1][1]["type"] == "mouseReleased"

        await cdp._dispatch_action(conn, Action(type="click", x=1, y=2, button="weird"))
        assert conn.calls[-2][1]["button"] == "left"

        await cdp._dispatch_action(conn, Action(type="click", x=1, y=2, button="RIGHT"))
        assert conn.calls[-2][1]["button"] == "right"
        assert conn.calls[-2][1]["buttons"] == 2

        await cdp._dispatch_action(conn, Action(type="type", text="hello"))
        assert conn.calls[-1] == ("Input.insertText", {"text": "hello"}, None)

        before = len(conn.calls)
        await cdp._dispatch_action(conn, Action(type="type", text=""))
        assert len(conn.calls) == before

        await cdp._dispatch_action(conn, Action(type="key", key="Enter"))
        assert conn.calls[-2][1]["type"] == "keyDown"
        assert conn.calls[-1][1]["type"] == "keyUp"

        await cdp._dispatch_action(conn, Action(type="scroll"))
        assert conn.calls[-1][1] == {
            "type": "mouseWheel",
            "x": 100.0,
            "y": 100.0,
            "deltaX": 0.0,
            "deltaY": 500.0,
        }
        await cdp._dispatch_action(conn, Action(type="scroll", x=5, y=6, delta_x=-1, delta_y=-2))
        assert conn.calls[-1][1]["x"] == 5
        assert conn.calls[-1][1]["deltaX"] == -1
        assert conn.calls[-1][1]["deltaY"] == -2

        for action in (
            Action(type="goto"),
            Action(type="click", x=1),
            Action(type="type"),
            Action(type="key"),
            Action(type="unknown"),
        ):
            with pytest.raises(ValueError):
                await cdp._dispatch_action(conn, action)

    asyncio.run(scenario())


def test_execute_actions_success_and_continue_on_error(monkeypatch: pytest.MonkeyPatch):
    class FakeConnection:
        def __init__(self, ws_url):
            self.calls = []
            self.ws_url = ws_url

        async def __aenter__(self):
            return self

        async def __aexit__(self, *args):
            return False

        async def call(self, method, params=None, *, timeout_sec=None):
            self.calls.append((method, params))
            return {"ok": True}

    async def fake_page_ws_url(sandbox, cdp_port):
        return "ws://page"

    monkeypatch.setattr(cdp, "page_ws_url", fake_page_ws_url)
    connections = []

    class ConnectionFactory(FakeConnection):
        def __init__(self, ws_url):
            super().__init__(ws_url)
            connections.append(self)

    monkeypatch.setattr(cdp, "CdpConnection", ConnectionFactory)

    async def scenario():
        actions = [
            Action(type="goto", url="https://example.org"),
            Action(type="reload"),
        ]
        result = await cdp.execute_actions(SANDBOX, 9223, actions)
        assert result == {"ok": True, "executed": 2, "errors": []}
        assert [call[0] for call in connections[-1].calls] == ["Page.navigate", "Page.reload"]

        failing_actions = [
            Action(type="click", x=1),
            Action(type="reload"),
            Action(type="type", text="ok"),
        ]
        stopped = await cdp.execute_actions(SANDBOX, 9223, failing_actions)
        assert stopped["ok"] is False
        assert stopped["executed"] == 0
        assert len(stopped["errors"]) == 1
        assert "action 0 (click)" in stopped["errors"][0]
        assert len(connections[-1].calls) == 0

        continued = await cdp.execute_actions(SANDBOX, 9223, failing_actions, continue_on_error=True)
        assert continued["ok"] is False
        assert continued["executed"] == 2
        assert len(continued["errors"]) == 1
        assert [call[0] for call in connections[-1].calls] == ["Page.reload", "Input.insertText"]

    asyncio.run(scenario())


def test_navigate_screenshot_and_raw_command(monkeypatch: pytest.MonkeyPatch):
    calls = []

    class FakeConnection:
        def __init__(self, ws_url):
            self.ws_url = ws_url

        async def __aenter__(self):
            return self

        async def __aexit__(self, *args):
            return False

        async def call(self, method, params=None, *, timeout_sec=None):
            calls.append((self.ws_url, method, params, timeout_sec))
            if method == "Page.captureScreenshot":
                return {"data": base64.b64encode(b"png-bytes").decode()}
            return {"result": method}

    async def fake_page_ws_url(sandbox, cdp_port):
        return "ws://172.18.0.5:9223/devtools/page/p1"

    monkeypatch.setattr(cdp, "page_ws_url", fake_page_ws_url)
    monkeypatch.setattr(cdp, "CdpConnection", FakeConnection)

    async def scenario():
        result = await cdp.navigate(SANDBOX, 9223, "https://example.org")
        assert result == {"result": "Page.navigate"}
        assert calls[-1][1] == "Page.navigate"
        assert calls[-1][2] == {"url": "https://example.org"}

        png = await cdp.page_screenshot(SANDBOX, 9223, "png", 80)
        assert png == b"png-bytes"
        assert calls[-1][1] == "Page.captureScreenshot"
        assert calls[-1][2] == {"format": "png", "fromSurface": True}
        assert calls[-1][3] == 25.0

        jpeg = await cdp.page_screenshot(SANDBOX, 9223, "jpeg", 55)
        assert jpeg == b"png-bytes"
        assert calls[-1][2] == {"format": "jpeg", "fromSurface": True, "quality": 55}

        raw = await cdp.raw_command(SANDBOX, 9223, "Runtime.evaluate", {"expression": "1"})
        assert raw == {"result": "Runtime.evaluate"}
        assert calls[-1][1] == "Runtime.evaluate"
        assert calls[-1][2] == {"expression": "1"}

        raw_default = await cdp.raw_command(SANDBOX, 9223, "Page.enable")
        assert calls[-1][2] == {}
        assert raw_default == {"result": "Page.enable"}

    asyncio.run(scenario())


def test_page_screenshot_rejects_empty_data(monkeypatch: pytest.MonkeyPatch):
    class FakeConnection:
        def __init__(self, ws_url):
            pass

        async def __aenter__(self):
            return self

        async def __aexit__(self, *args):
            return False

        async def call(self, *args, **kwargs):
            return {"data": ""}

    async def fake_page_ws_url(sandbox, cdp_port):
        return "ws://page"

    monkeypatch.setattr(cdp, "page_ws_url", fake_page_ws_url)
    monkeypatch.setattr(cdp, "CdpConnection", FakeConnection)
    with pytest.raises(RuntimeError, match="empty screenshot"):
        asyncio.run(cdp.page_screenshot(SANDBOX, 9223, "png", 80))
