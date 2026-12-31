from __future__ import annotations

import asyncio
import hmac
import logging
from contextlib import asynccontextmanager, suppress
from pathlib import Path
from typing import Any
from urllib.parse import quote

import httpx
from fastapi import APIRouter, Depends, FastAPI, Header, HTTPException, Query, Request, WebSocket
from fastapi.responses import FileResponse, JSONResponse, RedirectResponse, Response

from app import __version__
from app import cdp, preferences
from app.config import Settings, get_settings
from app.docker_runtime import RuntimeErrorWithLogs
from app.manager import LifecycleError, SandboxManager
from app.schemas import (
    ActionsRequest,
    CdpTicketRequest,
    CommandRequest,
    CreateSandboxRequest,
    NavigateRequest,
    ScreenshotRequest,
    SessionTicketRequest,
    SettingsUpdateRequest,
    UpdateSandboxRequest,
)
from app.tickets import InvalidTicket, issue_ticket, verify_ticket
from app.ws_proxy import proxy_websocket

logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
logger = logging.getLogger("docker-browser")

settings: Settings = get_settings()
manager = SandboxManager(settings)

ADMIN_DIR = Path(__file__).resolve().parent / "static" / "admin"
SESSION_COOKIE = "browser_session"


# ---------------------------------------------------------------------------
# helpers
# ---------------------------------------------------------------------------
def require_auth(authorization: str | None = Header(default=None)) -> None:
    expected = settings.admin_token
    if not authorization or not authorization.lower().startswith("bearer "):
        raise HTTPException(status_code=401, detail="missing bearer token")
    provided = authorization[7:].strip()
    if not hmac.compare_digest(provided, expected):
        raise HTTPException(status_code=401, detail="invalid admin token")


def public_base_url(request: Request) -> str:
    if settings.public_url:
        return settings.public_url.rstrip("/")
    return str(request.base_url).rstrip("/")


def ws_base_url(request: Request) -> str:
    base = public_base_url(request)
    if base.startswith("https://"):
        return "wss://" + base[len("https://") :]
    if base.startswith("http://"):
        return "ws://" + base[len("http://") :]
    return base


def _sandbox_or_404(ref: str) -> dict[str, Any]:
    sandbox = manager.store.get(ref)
    if sandbox is None:
        raise HTTPException(status_code=404, detail=f"sandbox {ref!r} not found")
    return sandbox


def _settings_payload() -> dict[str, Any]:
    return {
        "app_name": settings.app_name,
        "default_url": settings.default_url,
        "default_width": settings.default_width,
        "default_height": settings.default_height,
        "default_locale": settings.default_locale,
        "default_timezone": settings.default_timezone,
        "dark_mode": settings.dark_mode,
        "runtime_gpu": settings.runtime_gpu,
        "ticket_ttl_sec": settings.ticket_ttl_sec,
        "session_cookie_ttl_sec": settings.session_cookie_ttl_sec,
        "max_upload_bytes": settings.max_upload_bytes,
        "start_timeout_sec": settings.start_timeout_sec,
        "reconcile_interval_sec": settings.reconcile_interval_sec,
        "public_url": settings.public_url,
        "forwarded_allow_ips": settings.forwarded_allow_ips,
        "admin_token_default": settings.admin_token == "dev-admin-token",
        "ticket_secret_is_generated": settings.ticket_secret_is_generated,
        "cdp_port": settings.cdp_port,
        "session_port": settings.session_port,
        "vnc_port": settings.vnc_port,
    }


def _apply_effective_settings(new_settings: Settings) -> None:
    global settings
    settings = new_settings
    manager.settings = new_settings
    manager.store.settings = new_settings
    if hasattr(manager, "runtime"):
        manager.runtime.settings = new_settings


def _set_session_cookie(response: Response, sandbox_id: str, *, secure: bool) -> None:
    token, _ = issue_ticket(
        sandbox_id,
        "session_cookie",
        ttl_sec=settings.session_cookie_ttl_sec,
    )
    response.set_cookie(
        SESSION_COOKIE,
        token,
        max_age=settings.session_cookie_ttl_sec,
        httponly=True,
        secure=secure,
        samesite="lax",
        path=f"/session/{sandbox_id}",
    )


# ---------------------------------------------------------------------------
# lifespan
# ---------------------------------------------------------------------------
async def _reconcile_loop() -> None:
    while True:
        await asyncio.sleep(max(5, settings.reconcile_interval_sec))
        try:
            await asyncio.to_thread(manager.reconcile)
        except Exception:  # noqa: BLE001
            logger.exception("Sandbox reconciliation failed")


@asynccontextmanager
async def lifespan(_: FastAPI):
    overrides = preferences.load_overrides(settings)
    if overrides:
        _apply_effective_settings(preferences.apply_overrides(settings, overrides))
    if settings.admin_token == "dev-admin-token":
        logger.warning("BROWSER_ADMIN_TOKEN is using the insecure default; set a strong token before exposing the service.")
    if settings.ticket_secret_is_generated:
        logger.warning(
            "BROWSER_TICKET_SECRET is not set; using a random secret for this process. "
            "Existing CDP/session links will stop working after a restart."
        )
    await asyncio.to_thread(manager.startup)
    reconcile_task = asyncio.create_task(_reconcile_loop())
    try:
        yield
    finally:
        reconcile_task.cancel()
        with suppress(asyncio.CancelledError):
            await reconcile_task


app = FastAPI(
    title="Docker Browser",
    description="Self-hosted Chromium sandbox for AI agents with live noVNC takeover.",
    version=__version__,
    lifespan=lifespan,
)


@app.exception_handler(LifecycleError)
async def _lifecycle_error_handler(_: Request, exc: LifecycleError) -> JSONResponse:
    return JSONResponse(status_code=exc.status_code, content={"detail": exc.message})


@app.exception_handler(RuntimeErrorWithLogs)
async def _runtime_error_handler(_: Request, exc: RuntimeErrorWithLogs) -> JSONResponse:
    return JSONResponse(status_code=502, content={"detail": str(exc)})


# ---------------------------------------------------------------------------
# public / health / static
# ---------------------------------------------------------------------------
@app.get("/healthz", include_in_schema=False)
def healthz() -> dict[str, Any]:
    return {"status": "ok", "service": "docker-browser", "version": __version__}


@app.get("/", include_in_schema=False)
def root() -> RedirectResponse:
    return RedirectResponse(url="/admin", status_code=302)


@app.get("/favicon.ico", include_in_schema=False)
def favicon() -> Response:
    return Response(status_code=204)


@app.get("/admin", include_in_schema=False)
@app.get("/admin/{asset_path:path}", include_in_schema=False)
def admin_static(asset_path: str = "") -> Response:
    relative = asset_path or "index.html"
    candidate = (ADMIN_DIR / relative).resolve()
    try:
        candidate.relative_to(ADMIN_DIR.resolve())
    except ValueError as exc:
        raise HTTPException(status_code=404) from exc
    if not candidate.is_file():
        raise HTTPException(status_code=404)
    return FileResponse(candidate)


# ---------------------------------------------------------------------------
# authenticated management API
# ---------------------------------------------------------------------------
api = APIRouter(prefix="/api", dependencies=[Depends(require_auth)])


@api.get("/info")
def api_info() -> dict[str, Any]:
    docker_ok, docker_error = manager.runtime.available()
    return {
        "name": settings.app_name,
        "version": __version__,
        "docker_available": docker_ok,
        "docker_error": docker_error,
        "runtime_image": manager.runtime.resolve_image(),
        "runtime_network": manager.runtime.resolve_network(),
        "data_dir": str(settings.data_dir),
        "defaults": {
            "url": settings.default_url,
            "width": settings.default_width,
            "height": settings.default_height,
            "locale": settings.default_locale,
            "timezone": settings.default_timezone,
        },
        "settings": _settings_payload(),
    }


@api.get("/settings")
def get_settings_endpoint() -> dict[str, Any]:
    return {"settings": _settings_payload()}


@api.patch("/settings")
def update_settings(payload: SettingsUpdateRequest) -> dict[str, Any]:
    updates = payload.model_dump(exclude_unset=True)
    for key, value in updates.items():
        if key != "default_timezone" and value is None:
            raise HTTPException(status_code=422, detail=f"{key} cannot be null")
    overrides = preferences.load_overrides(settings)
    overrides.update(updates)
    try:
        overrides = preferences.validate_overrides(overrides)
    except Exception as exc:  # noqa: BLE001 - defensive; request was validated
        raise HTTPException(status_code=422, detail=str(exc)) from exc
    effective = preferences.apply_overrides(settings, overrides)
    preferences.save_overrides(effective, overrides)
    _apply_effective_settings(effective)
    return {"settings": _settings_payload()}


@api.post("/settings/reset")
def reset_settings() -> dict[str, Any]:
    env_settings = get_settings()
    reset_values = {field: getattr(env_settings, field) for field in preferences.EDITABLE_FIELDS}
    effective = preferences.apply_overrides(settings, reset_values)
    preferences.clear_overrides(settings)
    _apply_effective_settings(effective)
    return {"settings": _settings_payload()}


@api.get("/sandboxes")
def list_sandboxes() -> dict[str, Any]:
    return {"sandboxes": manager.store.all()}


@api.post("/sandboxes", status_code=201)
def create_sandbox(payload: CreateSandboxRequest) -> dict[str, Any]:
    return manager.create(payload.model_dump())


@api.get("/sandboxes/{ref}")
def get_sandbox(ref: str) -> dict[str, Any]:
    return _sandbox_or_404(ref)


@api.patch("/sandboxes/{ref}")
def update_sandbox(ref: str, payload: UpdateSandboxRequest) -> dict[str, Any]:
    return manager.update(ref, payload.model_dump(exclude_unset=True))


@api.delete("/sandboxes/{ref}", status_code=204)
def delete_sandbox(ref: str) -> Response:
    manager.delete(ref)
    return Response(status_code=204)


@api.post("/sandboxes/{ref}/start")
def start_sandbox(ref: str) -> dict[str, Any]:
    return manager.start(ref)


@api.post("/sandboxes/{ref}/stop")
def stop_sandbox(ref: str) -> dict[str, Any]:
    return manager.stop(ref)


@api.post("/sandboxes/{ref}/restart")
def restart_sandbox(ref: str) -> dict[str, Any]:
    return manager.restart(ref)


@api.get("/sandboxes/{ref}/logs")
def sandbox_logs(ref: str, tail: int = Query(default=200, ge=1, le=2000)) -> dict[str, Any]:
    return {"logs": manager.logs(ref, tail=tail)}


@api.get("/sandboxes/{ref}/browser/info")
def browser_info(ref: str) -> dict[str, Any]:
    return manager.browser_info(ref)


@api.post("/sandboxes/{ref}/browser/navigate")
async def browser_navigate(ref: str, payload: NavigateRequest) -> dict[str, Any]:
    sandbox = manager.require_running(ref)
    try:
        result = await cdp.navigate(sandbox, int(sandbox["cdp_port"]), payload.url)
    except Exception as exc:  # noqa: BLE001
        raise HTTPException(status_code=502, detail=f"navigate failed: {exc}") from exc
    manager.store.update(sandbox["id"], last_active_at=datetime_now())
    return {"ok": True, "result": result}


@api.get("/sandboxes/{ref}/browser/screenshot")
async def browser_screenshot(
    ref: str,
    type: str = Query(default="page", pattern="^(page|window)$"),
    format: str = Query(default="png", pattern="^(png|jpeg)$"),
    quality: int = Query(default=80, ge=1, le=100),
) -> Response:
    sandbox = manager.require_running(ref)
    try:
        if type == "window":
            if format != "png":
                raise HTTPException(status_code=422, detail="window screenshots currently support png only")
            image = await asyncio.to_thread(manager.runtime.window_screenshot, sandbox["container_id"])
            media_type = "image/png"
        else:
            image = await cdp.page_screenshot(sandbox, int(sandbox["cdp_port"]), format, quality)
            media_type = f"image/{format}"
    except HTTPException:
        raise
    except Exception as exc:  # noqa: BLE001
        raise HTTPException(status_code=502, detail=f"screenshot failed: {exc}") from exc
    return Response(content=image, media_type=media_type, headers={"Cache-Control": "no-store"})


@api.post("/sandboxes/{ref}/browser/actions")
async def browser_actions(ref: str, payload: ActionsRequest) -> dict[str, Any]:
    sandbox = manager.require_running(ref)
    try:
        result = await cdp.execute_actions(
            sandbox,
            int(sandbox["cdp_port"]),
            payload.actions,
            continue_on_error=payload.continue_on_error,
        )
    except Exception as exc:  # noqa: BLE001
        raise HTTPException(status_code=502, detail=f"browser actions failed: {exc}") from exc
    manager.store.update(sandbox["id"], last_active_at=datetime_now())
    return result


@api.post("/sandboxes/{ref}/browser/command")
async def browser_command(ref: str, payload: CommandRequest) -> dict[str, Any]:
    sandbox = manager.require_running(ref)
    try:
        result = await cdp.raw_command(sandbox, int(sandbox["cdp_port"]), payload.method, payload.params)
    except Exception as exc:  # noqa: BLE001
        raise HTTPException(status_code=502, detail=f"browser command failed: {exc}") from exc
    return {"result": result}


@api.post("/sandboxes/{ref}/cdp/ticket")
def create_cdp_ticket(ref: str, payload: CdpTicketRequest, request: Request) -> dict[str, Any]:
    sandbox = manager.require_running(ref)
    ttl = payload.ttl_sec or settings.ticket_ttl_sec
    ticket, expires_at = issue_ticket(sandbox["id"], "cdp", ttl_sec=ttl)
    cdp_url = (
        f"{ws_base_url(request)}/api/sandboxes/{sandbox['id']}/cdp/browser"
        f"?ticket={quote(ticket, safe='')}"
    )
    return {
        "sandbox_id": sandbox["id"],
        "ticket": ticket,
        "cdp_url": cdp_url,
        "expires_at": expires_at,
    }


@api.post("/sandboxes/{ref}/session/ticket")
def create_session_ticket(ref: str, payload: SessionTicketRequest, request: Request) -> dict[str, Any]:
    sandbox = manager.require_running(ref)
    ttl = payload.ttl_sec or 120
    ticket, expires_at = issue_ticket(sandbox["id"], "session", ttl_sec=ttl)
    session_url = (
        f"{public_base_url(request)}/session/{sandbox['id']}"
        f"?ticket={quote(ticket, safe='')}"
    )
    return {
        "sandbox_id": sandbox["id"],
        "ticket": ticket,
        "session_url": session_url,
        "expires_at": expires_at,
    }


# -- files -------------------------------------------------------------------
@api.get("/sandboxes/{ref}/files")
def list_files(ref: str, path: str | None = Query(default=None)) -> dict[str, Any]:
    return {"path": path or "", "entries": manager.list_files(ref, path)}


@api.put("/sandboxes/{ref}/files/{file_path:path}")
async def upload_file(ref: str, file_path: str, request: Request) -> dict[str, Any]:
    body = await request.body()
    if len(body) > settings.max_upload_bytes:
        raise HTTPException(
            status_code=413,
            detail=f"file exceeds the {settings.max_upload_bytes} byte upload limit",
        )
    return await asyncio.to_thread(manager.write_file, ref, file_path, body)


@api.get("/sandboxes/{ref}/files/{file_path:path}")
def download_file(ref: str, file_path: str) -> Response:
    target, _sandbox = manager.file_path(ref, file_path)
    return FileResponse(target, filename=target.name)


@api.delete("/sandboxes/{ref}/files/{file_path:path}", status_code=204)
def delete_file(ref: str, file_path: str) -> Response:
    manager.delete_file(ref, file_path)
    return Response(status_code=204)


def datetime_now() -> str:
    from app.store import utcnow

    return utcnow()


app.include_router(api)


# ---------------------------------------------------------------------------
# ticket-authenticated CDP WebSocket proxy
# ---------------------------------------------------------------------------
@app.websocket("/api/sandboxes/{ref}/cdp/browser")
async def cdp_ws_proxy(websocket: WebSocket, ref: str) -> None:
    sandbox = manager.store.get(ref)
    if sandbox is None:
        await websocket.close(code=4404, reason="sandbox not found")
        return
    ticket = websocket.query_params.get("ticket")
    try:
        verify_ticket(ticket, sandbox["id"], "cdp")
    except InvalidTicket as exc:
        await websocket.close(code=4401, reason=str(exc))
        return
    if sandbox.get("status") != "running" or not sandbox.get("host"):
        await websocket.close(code=4409, reason="sandbox is not running")
        return
    try:
        upstream_url = await cdp.browser_ws_url(sandbox, int(sandbox["cdp_port"]))
    except Exception as exc:  # noqa: BLE001
        logger.warning("Unable to resolve CDP URL for %s: %s", sandbox["id"], exc)
        await websocket.close(code=1011, reason="browser unavailable")
        return
    await proxy_websocket(websocket, upstream_url, max_size=32 * 1024 * 1024)


# ---------------------------------------------------------------------------
# ticket-authenticated live view (noVNC) session proxy
# ---------------------------------------------------------------------------
def _session_entry_response(request: Request, ref: str, ticket: str | None) -> Response:
    sandbox = manager.store.get(ref)
    if sandbox is None:
        raise HTTPException(status_code=404, detail="sandbox not found")
    try:
        verify_ticket(ticket, sandbox["id"], "session")
    except InvalidTicket as exc:
        raise HTTPException(status_code=401, detail=str(exc)) from exc
    sandbox_id = sandbox["id"]
    secure = request.url.scheme == "https" or bool(settings.public_url and settings.public_url.startswith("https://"))
    target = (
        f"/session/{sandbox_id}/vnc.html"
        "?autoconnect=true&resize=scale&reconnect=true&reconnect_delay=1500"
        f"&path=session/{sandbox_id}/websockify&bell=off"
    )
    response = RedirectResponse(url=target, status_code=302)
    _set_session_cookie(response, sandbox_id, secure=secure)
    return response


@app.get("/session/{ref}", include_in_schema=False)
def session_entry(request: Request, ref: str, ticket: str | None = Query(default=None)) -> Response:
    return _session_entry_response(request, ref, ticket)


@app.get("/session/{ref}/", include_in_schema=False)
def session_entry_slash(request: Request, ref: str, ticket: str | None = Query(default=None)) -> Response:
    return _session_entry_response(request, ref, ticket)


def _validate_session_cookie(ref: str, cookie: str | None) -> dict[str, Any]:
    sandbox = manager.store.get(ref)
    if sandbox is None:
        raise HTTPException(status_code=404, detail="sandbox not found")
    try:
        verify_ticket(cookie, sandbox["id"], "session_cookie")
    except InvalidTicket as exc:
        raise HTTPException(status_code=401, detail=str(exc)) from exc
    if sandbox.get("status") != "running" or not sandbox.get("host"):
        raise HTTPException(status_code=409, detail="sandbox is not running")
    return sandbox


@app.get("/session/{ref}/{asset_path:path}", include_in_schema=False)
async def session_asset_proxy(
    ref: str,
    asset_path: str,
    request: Request,
) -> Response:
    cookie = request.cookies.get(SESSION_COOKIE)
    sandbox = _validate_session_cookie(ref, cookie)
    upstream_base = f"http://{sandbox['host']}:{int(sandbox['session_port'])}/{asset_path.lstrip('/')}"
    if request.url.query:
        upstream_base = f"{upstream_base}?{request.url.query}"
    try:
        async with httpx.AsyncClient(timeout=15.0, trust_env=False, follow_redirects=True) as client:
            upstream = await client.get(upstream_base)
    except Exception as exc:  # noqa: BLE001
        raise HTTPException(status_code=502, detail="session proxy unavailable") from exc
    headers = {"Cache-Control": "no-store"}
    content_type = upstream.headers.get("content-type")
    if content_type:
        headers["Content-Type"] = content_type
    return Response(content=upstream.content, status_code=upstream.status_code, headers=headers)


@app.websocket("/session/{ref}/websockify")
async def session_websockify_proxy(websocket: WebSocket, ref: str) -> None:
    cookie = websocket.cookies.get(SESSION_COOKIE)
    try:
        sandbox = _validate_session_cookie(ref, cookie)
    except HTTPException as exc:
        await websocket.close(code=4401, reason=exc.detail)
        return
    query = str(websocket.url.query)
    upstream_url = f"ws://{sandbox['host']}:{int(sandbox['session_port'])}/websockify"
    if query:
        upstream_url = f"{upstream_url}?{query}"
    await proxy_websocket(websocket, upstream_url, max_size=32 * 1024 * 1024)
