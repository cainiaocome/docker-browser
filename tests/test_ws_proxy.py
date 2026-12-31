from __future__ import annotations

import asyncio
from types import SimpleNamespace

import pytest
from websockets.exceptions import ConnectionClosed

from app import ws_proxy


class State:
    def __init__(self, name: str):
        self.name = name


class FakeWebSocket:
    def __init__(self, incoming=()):
        self.incoming = list(incoming)
        self.accepted = False
        self.sent = []
        self.closed = []
        self.client_state = State("CONNECTED")
        self.application_state = State("CONNECTED")

    async def accept(self):
        self.accepted = True

    async def receive(self):
        if not self.incoming:
            await asyncio.Event().wait()
        item = self.incoming.pop(0)
        if item is None:
            return {"type": "websocket.disconnect"}
        if isinstance(item, bytes):
            return {"type": "websocket.receive", "bytes": item}
        return {"type": "websocket.receive", "text": item}

    async def send_text(self, message):
        self.sent.append(("text", message))

    async def send_bytes(self, message):
        self.sent.append(("bytes", message))

    async def close(self, code=1000, reason=None):
        self.closed.append((code, reason))
        self.client_state.name = "DISCONNECTED"
        self.application_state.name = "DISCONNECTED"


class HangingUpstream:
    def __init__(self):
        self.sent = []
        self.closed = False
        self._event = asyncio.Event()

    async def send(self, message):
        self.sent.append(message)

    async def close(self):
        self.closed = True

    def __aiter__(self):
        return self

    async def __anext__(self):
        await self._event.wait()
        raise StopAsyncIteration


class ScriptedUpstream:
    def __init__(self, messages):
        self.messages = list(messages)
        self.sent = []
        self.closed = False

    async def send(self, message):
        self.sent.append(message)

    async def close(self):
        self.closed = True

    def __aiter__(self):
        return self

    async def __anext__(self):
        if not self.messages:
            raise StopAsyncIteration
        value = self.messages.pop(0)
        if isinstance(value, BaseException):
            raise value
        return value


def test_connect_ws_options(monkeypatch: pytest.MonkeyPatch):
    captured = {}

    async def fake_ws_connect(url, **kwargs):
        captured["url"] = url
        captured["kwargs"] = kwargs
        return SimpleNamespace(url=url)

    monkeypatch.setattr(ws_proxy, "ws_connect", fake_ws_connect)

    async def scenario():
        result = await ws_proxy.connect_ws("ws://example/ws", open_timeout=3, max_size=1234)
        assert result.url == "ws://example/ws"
        assert captured["kwargs"]["open_timeout"] == 3
        assert captured["kwargs"]["ping_interval"] == 20
        assert captured["kwargs"]["ping_timeout"] == 20
        assert captured["kwargs"]["max_size"] == 1234
        if "proxy" in ws_proxy._WS_PARAMETERS:
            assert captured["kwargs"]["proxy"] is None

        await ws_proxy.connect_ws("ws://example/ws", proxy="http://proxy:8080")
        if "proxy" in ws_proxy._WS_PARAMETERS:
            assert captured["kwargs"]["proxy"] == "http://proxy:8080"

    asyncio.run(scenario())


def test_proxy_relays_client_messages_and_closes(monkeypatch: pytest.MonkeyPatch):
    upstream = HangingUpstream()
    calls = []

    async def fake_connect(url, **kwargs):
        calls.append((url, kwargs))
        return upstream

    monkeypatch.setattr(ws_proxy, "connect_ws", fake_connect)
    websocket = FakeWebSocket(["hello", b"binary", None])

    async def scenario():
        await ws_proxy.proxy_websocket(websocket, "ws://upstream/ws", max_size=999)
        assert websocket.accepted is True
        assert upstream.sent == ["hello", b"binary"]
        assert upstream.closed is True
        assert calls == [("ws://upstream/ws", {"max_size": 999})]
        assert websocket.sent == []
        assert websocket.closed

    asyncio.run(scenario())


def test_proxy_relays_upstream_messages(monkeypatch: pytest.MonkeyPatch):
    upstream = ScriptedUpstream(["server-text", b"server-bytes"])

    async def fake_connect(url, **kwargs):
        return upstream

    monkeypatch.setattr(ws_proxy, "connect_ws", fake_connect)
    websocket = FakeWebSocket()

    async def scenario():
        await ws_proxy.proxy_websocket(websocket, "ws://upstream/ws")
        assert websocket.sent == [("text", "server-text"), ("bytes", b"server-bytes")]
        assert upstream.closed is True
        assert websocket.closed == [(1000, None)]

    asyncio.run(scenario())


def test_proxy_handles_upstream_close_exception(monkeypatch: pytest.MonkeyPatch):
    upstream = ScriptedUpstream([ConnectionClosed(None, None)])

    async def fake_connect(url, **kwargs):
        return upstream

    monkeypatch.setattr(ws_proxy, "connect_ws", fake_connect)
    websocket = FakeWebSocket()

    async def scenario():
        await ws_proxy.proxy_websocket(websocket, "ws://upstream/ws")
        assert upstream.closed is True
        assert websocket.closed

    asyncio.run(scenario())


def test_proxy_upstream_connection_failure_closes_websocket(monkeypatch: pytest.MonkeyPatch):
    async def failing_connect(url, **kwargs):
        raise ConnectionError("refused")

    monkeypatch.setattr(ws_proxy, "connect_ws", failing_connect)
    websocket = FakeWebSocket()

    async def scenario():
        await ws_proxy.proxy_websocket(websocket, "ws://upstream/ws")
        assert websocket.accepted is True
        assert websocket.closed == [(1011, "upstream unavailable")]

    asyncio.run(scenario())
