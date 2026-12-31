from __future__ import annotations

import asyncio
import base64
import json
import logging
from contextlib import suppress
from typing import Any
from urllib.parse import urlparse, urlunparse

import httpx
from websockets.exceptions import ConnectionClosed

from app.ws_proxy import connect_ws

logger = logging.getLogger(__name__)

CDP_TIMEOUT_SEC = 20.0


def normalize_cdp_url(url: str, host: str, port: int) -> str:
    parsed = urlparse(url)
    scheme = "ws" if parsed.scheme in {"ws", "http", ""} else "wss"
    return urlunparse((scheme, f"{host}:{port}", parsed.path, parsed.params, parsed.query, parsed.fragment))


async def _json_get(url: str, timeout: float = 4.0) -> Any:
    async with httpx.AsyncClient(timeout=timeout, trust_env=False) as client:
        response = await client.get(url)
        response.raise_for_status()
        return response.json()


def cdp_base_url(sandbox: dict[str, Any], port: int) -> str:
    return f"http://{sandbox['host']}:{port}"


async def browser_ws_url(sandbox: dict[str, Any], cdp_port: int) -> str:
    version = await _json_get(f"{cdp_base_url(sandbox, cdp_port)}/json/version")
    if not isinstance(version, dict) or not version.get("webSocketDebuggerUrl"):
        raise RuntimeError("browser did not report a CDP WebSocket URL")
    return normalize_cdp_url(version["webSocketDebuggerUrl"], sandbox["host"], cdp_port)


async def _page_targets(sandbox: dict[str, Any], cdp_port: int) -> list[dict[str, Any]]:
    listing = await _json_get(f"{cdp_base_url(sandbox, cdp_port)}/json/list")
    if not isinstance(listing, list):
        return []
    return [item for item in listing if isinstance(item, dict) and item.get("type") == "page"]


class CdpConnection:
    def __init__(self, ws_url: str, *, timeout_sec: float = CDP_TIMEOUT_SEC) -> None:
        self.ws_url = ws_url
        self.timeout_sec = timeout_sec
        self._ws: Any = None
        self._counter = 0

    async def __aenter__(self) -> "CdpConnection":
        self._ws = await connect_ws(self.ws_url, max_size=32 * 1024 * 1024)
        return self

    async def __aexit__(self, exc_type, exc, tb) -> None:  # noqa: ANN001
        if self._ws is not None:
            with suppress(Exception):
                await self._ws.close()
            self._ws = None

    async def call(self, method: str, params: dict[str, Any] | None = None, *, timeout_sec: float | None = None) -> dict[str, Any]:
        if self._ws is None:
            raise RuntimeError("CDP connection is not open")
        self._counter += 1
        call_id = self._counter
        await self._ws.send(json.dumps({"id": call_id, "method": method, "params": params or {}}))
        timeout = timeout_sec or self.timeout_sec
        loop = asyncio.get_running_loop()
        deadline = loop.time() + timeout
        while True:
            remaining = deadline - loop.time()
            if remaining <= 0:
                raise RuntimeError(f"CDP call timed out: {method}")
            try:
                message = await asyncio.wait_for(self._ws.recv(), timeout=remaining)
            except asyncio.TimeoutError as exc:
                raise RuntimeError(f"CDP call timed out: {method}") from exc
            except ConnectionClosed as exc:
                raise RuntimeError("CDP connection closed") from exc
            try:
                response = json.loads(message)
            except (TypeError, json.JSONDecodeError):
                continue
            if response.get("id") != call_id:
                continue
            if "error" in response:
                error = response["error"]
                raise RuntimeError(str(error.get("message", "CDP error")) if isinstance(error, dict) else str(error))
            return response.get("result", {})


async def page_ws_url(sandbox: dict[str, Any], cdp_port: int) -> str:
    targets = await _page_targets(sandbox, cdp_port)
    if not targets:
        # All pages were closed. Ask the browser to open a fresh one.
        try:
            async with CdpConnection(await browser_ws_url(sandbox, cdp_port)) as browser_conn:
                await browser_conn.call("Target.createTarget", {"url": "about:blank"})
        except Exception as exc:  # noqa: BLE001
            raise RuntimeError(f"no browser page is open and a new one could not be created: {exc}") from exc
        targets = await _page_targets(sandbox, cdp_port)
    if not targets:
        raise RuntimeError("no browser page is open")
    target = targets[0]
    ws_url = target.get("webSocketDebuggerUrl")
    if not ws_url:
        raise RuntimeError("page target has no WebSocket debugger URL")
    return normalize_cdp_url(ws_url, sandbox["host"], cdp_port)


async def navigate(sandbox: dict[str, Any], cdp_port: int, url: str) -> dict[str, Any]:
    ws_url = await page_ws_url(sandbox, cdp_port)
    async with CdpConnection(ws_url) as conn:
        return await conn.call("Page.navigate", {"url": url})


async def page_screenshot(sandbox: dict[str, Any], cdp_port: int, image_format: str, quality: int) -> bytes:
    ws_url = await page_ws_url(sandbox, cdp_port)
    params: dict[str, Any] = {"format": image_format, "fromSurface": True}
    if image_format == "jpeg":
        params["quality"] = quality
    async with CdpConnection(ws_url) as conn:
        result = await conn.call("Page.captureScreenshot", params, timeout_sec=25.0)
    data = result.get("data")
    if not data:
        raise RuntimeError("browser returned an empty screenshot")
    return base64.b64decode(data)


async def raw_command(sandbox: dict[str, Any], cdp_port: int, method: str, params: dict[str, Any] | None = None) -> dict[str, Any]:
    ws_url = await page_ws_url(sandbox, cdp_port)
    async with CdpConnection(ws_url) as conn:
        return await conn.call(method, params or {})


SPECIAL_KEYS: dict[str, tuple[str, str, int]] = {
    "enter": ("Enter", "Enter", 13),
    "return": ("Enter", "Enter", 13),
    "tab": ("Tab", "Tab", 9),
    "escape": ("Escape", "Escape", 27),
    "esc": ("Escape", "Escape", 27),
    "backspace": ("Backspace", "Backspace", 8),
    "delete": ("Delete", "Delete", 46),
    "arrowup": ("ArrowUp", "ArrowUp", 38),
    "up": ("ArrowUp", "ArrowUp", 38),
    "arrowdown": ("ArrowDown", "ArrowDown", 40),
    "down": ("ArrowDown", "ArrowDown", 40),
    "arrowleft": ("ArrowLeft", "ArrowLeft", 37),
    "left": ("ArrowLeft", "ArrowLeft", 37),
    "arrowright": ("ArrowRight", "ArrowRight", 39),
    "right": ("ArrowRight", "ArrowRight", 39),
    "home": ("Home", "Home", 36),
    "end": ("End", "End", 35),
    "pageup": ("PageUp", "PageUp", 33),
    "pagedown": ("PageDown", "PageDown", 34),
    "space": (" ", "Space", 32),
    " ": (" ", "Space", 32),
}
MODIFIER_BITS = {"alt": 1, "control": 2, "ctrl": 2, "meta": 4, "cmd": 4, "command": 4, "shift": 8}
BUTTON_BITS = {"left": 1, "right": 2, "middle": 4}


def _key_event_payload(key_spec: str) -> list[dict[str, Any]]:
    if key_spec == " ":
        parts = [" "]
    else:
        parts = [part.strip() for part in key_spec.split("+") if part.strip()]
    if not parts:
        raise ValueError("key action requires a key")
    key_name = parts[-1]
    modifiers = 0
    for modifier in parts[:-1]:
        bit = MODIFIER_BITS.get(modifier.casefold())
        if bit is None:
            raise ValueError(f"unsupported modifier {modifier!r}")
        modifiers |= bit

    lookup = key_name.casefold()
    if lookup in SPECIAL_KEYS:
        key, code, vk = SPECIAL_KEYS[lookup]
        text = ""
        if key == "Enter":
            text = "\r"
        elif key == "Space" or key == " ":
            text = " "
    elif len(key_name) == 1:
        key = key_name
        if key.isalpha():
            code = f"Key{key.upper()}"
            vk = ord(key.upper())
            if modifiers & 8:
                key = key.upper()
        elif key.isdigit():
            code = f"Digit{key}"
            vk = ord(key)
        else:
            code = ""
            vk = ord(key)
        text = "" if modifiers & (1 | 2 | 4) else key
    else:
        raise ValueError(f"unsupported key {key_name!r}")

    down = {
        "type": "keyDown" if modifiers or text else "rawKeyDown",
        "key": key,
        "code": code,
        "windowsVirtualKeyCode": vk,
        "nativeVirtualKeyCode": vk,
        "modifiers": modifiers,
    }
    if text:
        down["text"] = text
        down["unmodifiedText"] = text
    up = {
        "type": "keyUp",
        "key": key,
        "code": code,
        "windowsVirtualKeyCode": vk,
        "nativeVirtualKeyCode": vk,
        "modifiers": modifiers,
    }
    return [down, up]


async def _dispatch_action(conn: CdpConnection, action: Any) -> None:
    action_type = action.type.casefold()
    if action_type == "wait":
        await asyncio.sleep((action.ms or 500) / 1000.0)
        return
    if action_type in {"goto", "navigate"}:
        if not action.url:
            raise ValueError("goto action requires url")
        await conn.call("Page.navigate", {"url": action.url})
        return
    if action_type == "reload":
        await conn.call("Page.reload", {})
        return
    if action_type == "click":
        if action.x is None or action.y is None:
            raise ValueError("click action requires x and y")
        button_name = (action.button or "left").casefold()
        button = button_name if button_name in BUTTON_BITS else "left"
        buttons = BUTTON_BITS[button]
        await conn.call(
            "Input.dispatchMouseEvent",
            {"type": "mouseMoved", "x": action.x, "y": action.y, "button": "none", "buttons": 0},
        )
        await conn.call(
            "Input.dispatchMouseEvent",
            {
                "type": "mousePressed",
                "x": action.x,
                "y": action.y,
                "button": button,
                "buttons": buttons,
                "clickCount": 1,
            },
        )
        await conn.call(
            "Input.dispatchMouseEvent",
            {
                "type": "mouseReleased",
                "x": action.x,
                "y": action.y,
                "button": button,
                "buttons": 0,
                "clickCount": 1,
            },
        )
        return
    if action_type in {"type", "insert_text"}:
        if action.text is None:
            raise ValueError("type action requires text")
        if action.text:
            await conn.call("Input.insertText", {"text": action.text})
        return
    if action_type == "key":
        if not action.key:
            raise ValueError("key action requires key")
        for event in _key_event_payload(action.key):
            await conn.call("Input.dispatchKeyEvent", event)
        return
    if action_type == "scroll":
        x = action.x if action.x is not None else 100.0
        y = action.y if action.y is not None else 100.0
        await conn.call(
            "Input.dispatchMouseEvent",
            {
                "type": "mouseWheel",
                "x": x,
                "y": y,
                "deltaX": action.delta_x or 0.0,
                "deltaY": action.delta_y if action.delta_y is not None else 500.0,
            },
        )
        return
    raise ValueError(f"unsupported action type {action.type!r}")


async def execute_actions(
    sandbox: dict[str, Any],
    cdp_port: int,
    actions: list[Any],
    *,
    continue_on_error: bool = False,
) -> dict[str, Any]:
    ws_url = await page_ws_url(sandbox, cdp_port)
    executed = 0
    errors: list[str] = []
    async with CdpConnection(ws_url) as conn:
        for index, action in enumerate(actions):
            try:
                await _dispatch_action(conn, action)
                executed += 1
            except Exception as exc:  # noqa: BLE001
                message = f"action {index} ({getattr(action, 'type', '?')}): {exc}"
                errors.append(message)
                if not continue_on_error:
                    break
    return {"ok": not errors, "executed": executed, "errors": errors}
