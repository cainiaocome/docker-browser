from __future__ import annotations

import asyncio
import inspect
import logging
from contextlib import suppress
from typing import Any

from fastapi import WebSocket, WebSocketDisconnect
from websockets.asyncio.client import connect as ws_connect
from websockets.exceptions import ConnectionClosed

logger = logging.getLogger(__name__)

_WS_PARAMETERS = inspect.signature(ws_connect).parameters


async def connect_ws(url: str, **kwargs: Any):
    options: dict[str, Any] = {
        "open_timeout": 10,
        "ping_interval": 20,
        "ping_timeout": 20,
        "max_size": 32 * 1024 * 1024,
    }
    options.update(kwargs)
    if "proxy" in _WS_PARAMETERS:
        options.setdefault("proxy", None)
    return await ws_connect(url, **options)


async def proxy_websocket(websocket: WebSocket, upstream_url: str, *, max_size: int = 32 * 1024 * 1024) -> None:
    """Accept a client WebSocket and relay frames to/from an upstream WebSocket."""
    await websocket.accept()
    try:
        upstream = await connect_ws(upstream_url, max_size=max_size)
    except Exception as exc:  # noqa: BLE001
        logger.warning("Upstream WebSocket connection failed (%s): %s", upstream_url, exc)
        await websocket.close(code=1011, reason="upstream unavailable")
        return

    async def client_to_upstream() -> None:
        while True:
            message = await websocket.receive()
            if message.get("type") == "websocket.disconnect":
                return
            if message.get("text") is not None:
                await upstream.send(message["text"])
            elif message.get("bytes") is not None:
                await upstream.send(message["bytes"])

    async def upstream_to_client() -> None:
        try:
            async for message in upstream:
                if isinstance(message, bytes):
                    await websocket.send_bytes(message)
                else:
                    await websocket.send_text(message)
        except ConnectionClosed:
            return

    client_task = asyncio.create_task(client_to_upstream())
    upstream_task = asyncio.create_task(upstream_to_client())
    try:
        done, pending = await asyncio.wait(
            {client_task, upstream_task},
            return_when=asyncio.FIRST_COMPLETED,
        )
        for task in pending:
            task.cancel()
            with suppress(asyncio.CancelledError):
                await task
        for task in done:
            with suppress(WebSocketDisconnect, ConnectionClosed, asyncio.CancelledError):
                task.result()
    except WebSocketDisconnect:
        pass
    finally:
        for task in (client_task, upstream_task):
            if not task.done():
                task.cancel()
        await upstream.close()
        with suppress(Exception):
            if websocket.client_state.name != "DISCONNECTED" and websocket.application_state.name != "DISCONNECTED":
                await websocket.close()
