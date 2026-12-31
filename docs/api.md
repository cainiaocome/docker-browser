# API Reference

Base URL: `http://<host>:8000`

API overview: `/docs` · OpenAPI JSON: `/openapi.json`

## Authentication

- Management endpoints under `/api/*` require `Authorization: Bearer <BROWSER_ADMIN_TOKEN>`.
- `GET /healthz`, `/admin`, `/docs`, and `/session/*` do not use the admin token.
- CDP WebSocket connections authenticate with a short-lived signed `ticket` query parameter created by `POST /api/sandboxes/{id}/cdp/ticket`.
- Live-view entry authenticates with a short-lived `ticket` query parameter, then sets an HTTP-only `browser_session` cookie scoped to `/session/{id}`. The noVNC assets and WebSocket use that cookie.

Errors return JSON with `{"detail": "..."}` (except binary downloads/screenshots and WebSockets).

## Health

### `GET /healthz`

```json
{"status": "ok", "service": "docker-browser", "version": "0.1.0"}
```

## Service info

### `GET /api/info`

Returns settings the dashboard uses: defaults, effective settings, Docker availability, detected runtime image/network, and data directory.

## Settings

### `GET /api/settings`

Return the effective settings as `{"settings": {...}}`. Secrets and tokens are never included; status flags indicate whether the admin token is the default and whether the ticket secret is generated per restart.

### `PATCH /api/settings`

Partially update runtime-tunable settings. All fields are optional; only supplied fields change. Values are persisted atomically in `settings.json` inside `BROWSER_DATA_DIR` and applied immediately.

Editable fields:

| Field | Range / type |
| --- | --- |
| `public_url` | `http://` or `https://` URL, up to 2048 chars; empty string or `null` clears it and falls back to the request host |
| `default_url` | non-empty string, up to 2048 chars |
| `default_width` / `default_height` | 320–3840 / 240–2160 |
| `default_locale` | 2–32 chars |
| `default_timezone` | string up to 64 chars; empty string or `null` clears it |
| `dark_mode` / `runtime_gpu` | boolean |
| `extension_ids` | array of Chrome Web Store IDs (32 lowercase `a`–`p` chars), maximum 50 |
| `ticket_ttl_sec` / `session_cookie_ttl_sec` | 30–31536000 seconds |
| `max_upload_bytes` | 1–107374182400 |
| `start_timeout_sec` | 1–3600 |
| `reconcile_interval_sec` | 5–3600 |

`public_url` applies immediately to newly generated CDP/live-view URLs and session cookie `Secure` behavior. Browser defaults and `extension_ids` apply to newly created sandboxes or restarted sandboxes. Dark mode, GPU, and limits apply to new requests or restarted sandboxes. Deployment-level settings from `.env` (tokens, secrets, ports, image/network, data directory) are not editable here.

### `POST /api/settings/reset`

Remove persisted overrides and restore the `.env` defaults for all editable fields. Returns the restored effective settings.

## Sandboxes

Sandbox references (`{ref}`) can be the sandbox `id` (`sb_xxxxxxxx`) or its `name` (case-insensitive).

### `GET /api/sandboxes`

```json
{
  "sandboxes": [
    {
      "id": "sb_1a2b3c4d",
      "name": "demo",
      "status": "running",
      "created_at": "2026-01-01T00:00:00Z",
      "updated_at": "2026-01-01T00:00:04Z",
      "last_active_at": "2026-01-01T00:00:04Z",
      "url": "https://example.com",
      "width": 1920,
      "height": 1080,
      "locale": "en-US",
      "timezone": null,
      "http_proxy": null,
      "https_proxy": null,
      "no_proxy": null,
      "container_id": "...",
      "host": "172.18.0.3",
      "cdp_port": 9223,
      "session_port": 6080,
      "error": null
    }
  ]
}
```

`status` is one of `starting`, `running`, `stopped`, or `error`.

### `POST /api/sandboxes`

Create and start a sandbox.

Request fields (all optional):

| Field | Type | Default | Notes |
| --- | --- | --- | --- |
| `name` | string | `sandbox-<id>` | 1–63 chars: letters, digits, `.`, `_`, `-`; must be unique |
| `url` | string | `BROWSER_DEFAULT_URL` | Initial page |
| `width` | integer | `1920` | 320–3840 |
| `height` | integer | `1080` | 240–2160 |
| `locale` | string | `en-US` | Passed to Chromium `--lang` |
| `timezone` | string | unset | IANA name, e.g. `Asia/Shanghai` |
| `http_proxy` / `https_proxy` | string | unset | Applied to Chromium |
| `no_proxy` | string | `localhost,127.0.0.1` when a proxy is set | Proxy bypass list |

Returns `201` with the sandbox record. Startup waits until CDP responds or returns `502` if startup fails (the errored record remains visible and can be deleted/restarted).

### `GET /api/sandboxes/{ref}`

Return one sandbox record.

### `PATCH /api/sandboxes/{ref}`

Update mutable fields: `name`, `url`, `locale`, `timezone`, `http_proxy`, `https_proxy`, `no_proxy`. Runtime-affecting fields take effect on the next restart/start.

### `DELETE /api/sandboxes/{ref}`

Remove the runtime container and delete the sandbox profile, workspace, and files. Returns `204`.

### `POST /api/sandboxes/{ref}/start`

Start a stopped/errored sandbox or no-op if running. Reuses the existing profile and workspace.

### `POST /api/sandboxes/{ref}/stop`

Stop and remove the runtime container. Preserves all data. Status becomes `stopped`.

### `POST /api/sandboxes/{ref}/restart`

Recreate the runtime container using the existing workspace.

### `GET /api/sandboxes/{ref}/logs?tail=200`

Return recent runtime container logs as `{"logs": "..."}`.

## Browser control

### `GET /api/sandboxes/{ref}/browser/info`

Return browser version, protocol version, and open page targets.

```json
{
  "sandbox_id": "sb_1a2b3c4d",
  "browser_version": "Chrome/120.0.0.0",
  "protocol_version": "1.3",
  "pages": [{"id": "...", "title": "Example Domain", "url": "https://example.com/", "type": "page"}],
  "active_page": {"id": "...", "title": "Example Domain", "url": "https://example.com/", "type": "page"}
}
```

### `GET /api/sandboxes/{ref}/browser/screenshot`

Query parameters:

- `type`: `page` (default) or `window`
- `format`: `png` (default) or `jpeg` (`window` supports `png` only)
- `quality`: 1–100 for JPEG (default 80)

Returns image bytes with `Cache-Control: no-store`.

### `POST /api/sandboxes/{ref}/browser/navigate`

```json
{"url": "https://example.com"}
```

Returns `{"ok": true, "result": { ...CDP Page.navigate result... }}`.

### `POST /api/sandboxes/{ref}/browser/actions`

Execute browser actions sequentially on the active page.

```json
{
  "actions": [
    {"type": "goto", "url": "https://example.com"},
    {"type": "click", "x": 320, "y": 240, "button": "left"},
    {"type": "type", "text": "hello"},
    {"type": "key", "key": "Enter"},
    {"type": "scroll", "x": 400, "y": 300, "delta_x": 0, "delta_y": 600},
    {"type": "wait", "ms": 1000},
    {"type": "reload"}
  ],
  "continue_on_error": false
}
```

Supported actions:

| Type | Fields | Description |
| --- | --- | --- |
| `goto` / `navigate` | `url` | Navigate active page |
| `click` | `x`, `y`, optional `button` (`left`/`right`/`middle`) | Dispatch mouse click at page coordinates |
| `type` | `text` | Insert text into the focused element |
| `key` | `key` | Press a key or chord, e.g. `Enter`, `Tab`, `Escape`, `ArrowDown`, `Control+A` |
| `scroll` | optional `x`, `y`, `delta_x`, `delta_y` | Dispatch mouse wheel event (default `delta_y: 500`) |
| `wait` | `ms` | Sleep (0–120000 ms) |
| `reload` | — | Reload active page |

Response: `{"ok": true, "executed": 7, "errors": []}`.

### `POST /api/sandboxes/{ref}/browser/command`

Send a raw CDP command to the active page target.

```json
{"method": "Runtime.evaluate", "params": {"expression": "document.title", "returnByValue": true}}
```

Response: `{"result": { ...CDP result... }}`.

## CDP access

### `POST /api/sandboxes/{ref}/cdp/ticket`

Request body: `{"ttl_sec": 31536000}` (optional; range 30–31536000; default `BROWSER_TICKET_TTL_SEC`, 365 days).

Response:

```json
{
  "sandbox_id": "sb_1a2b3c4d",
  "ticket": "...",
  "cdp_url": "ws://localhost:8000/api/sandboxes/sb_1a2b3c4d/cdp/browser?ticket=...",
  "expires_at": 1767225600
}
```

`cdp_url` is a browser-level Chromium DevTools WebSocket endpoint. Pass it directly to Playwright:

```python
browser = playwright.chromium.connect_over_cdp(cdp_url)
```

The ticket stays valid until `expires_at` and can be used for reconnects within that window. Use `wss://` automatically when the API is reached over HTTPS or `BROWSER_PUBLIC_URL` is `https://`.

### `WebSocket /api/sandboxes/{ref}/cdp/browser?ticket=...`

Ticket-authenticated proxy to the runtime browser's CDP WebSocket. Supports messages up to 32 MiB.

## Live view (noVNC)

### `POST /api/sandboxes/{ref}/session/ticket`

Request body: `{"ttl_sec": 120}` (optional; range 30–3600; default 120).

Response:

```json
{
  "sandbox_id": "sb_1a2b3c4d",
  "ticket": "...",
  "session_url": "http://localhost:8000/session/sb_1a2b3c4d?ticket=...",
  "expires_at": 1767225600
}
```

### `GET /session/{ref}?ticket=...`

Validates the entry ticket, sets the `browser_session` HTTP-only cookie scoped to `/session/{id}`, and redirects to noVNC (`vnc.html`).

### `GET /session/{ref}/{asset}`

Proxies noVNC static assets from the runtime container. Requires the session cookie.

### `WebSocket /session/{ref}/websockify`

Proxies the noVNC RFB WebSocket to the runtime's websockify server. Requires the session cookie.

## Files

The sandbox workspace is `<data>/sandboxes/<id>/workspace`. Paths must stay inside that directory; `..` traversal is rejected.

### `GET /api/sandboxes/{ref}/files?path=`

List a workspace directory (default: root).

```json
{
  "path": "",
  "entries": [
    {"name": "downloads", "path": "downloads", "is_dir": true, "size": 4096, "modified_at": 1767225600.0},
    {"name": "uploads", "path": "uploads", "is_dir": true, "size": 4096, "modified_at": 1767225600.0}
  ]
}
```

### `PUT /api/sandboxes/{ref}/files/{path}`

Raw request body upload. Parent directories are created. Returns `{"path": "...", "size": 123}`. Body size is limited by `BROWSER_MAX_UPLOAD_BYTES`.

### `GET /api/sandboxes/{ref}/files/{path}`

Download a file.

### `DELETE /api/sandboxes/{ref}/files/{path}`

Delete a file or directory inside the workspace. Returns `204`.
