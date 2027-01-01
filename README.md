# Docker Browser

Self-hosted Chromium sandbox for AI agents. Run a real GUI Chromium browser in Docker on your server, automate it over CDP with Playwright or Puppeteer, and watch or take over the same session from your own browser with noVNC.

One static Go controller binary and one runtime image, in a single image and Compose file; no local build required.

- **Published image**: `ghcr.io/cainiaocome/docker-browser:latest`
- **Repository**: <https://github.com/cainiaocome/docker-browser>
- **License**: MIT

---

## Features

- **Single static Go controller** — the dashboard, API, WebSocket proxies, and Docker orchestration are compiled into one static `docker-browser` binary inside the same GHCR image as the browser runtime. `docker compose up -d` pulls everything; nothing is built locally.
- **Multi-sandbox** — create, start, stop, restart, and delete isolated browser containers from the dashboard or REST API. Each sandbox has its own profile, downloads, uploads, and workspace.
- **Agent automation** — connect Playwright/Puppeteer over a ticketed CDP WebSocket endpoint, use the built-in browser actions API, or send raw CDP commands.
- **Live view and human takeover** — open noVNC from the dashboard, log in or solve a challenge manually, then hand control back to your agent. The agent and the human share the same browser.
- **Lightweight desktop** — Openbox with a minimal `tint2` taskbar and desktop background, so a minimized Chromium window can be restored from the live view.
- **Persistent workspaces** — browser profiles, cookies, logins, downloads, and files survive stop/start and controller restarts.
- **Simple auth** — one admin token protects the dashboard and REST API. Signed tickets protect CDP and live-view links.
- **Self-contained dashboard** — plain HTML/CSS/JS served by the controller; no frontend build step or external CDN.
- **Editable settings** — tune browser defaults, public URL, dark mode, GPU mode, and limits from the dashboard; values are stored in the data volume with read-only deployment info shown alongside.

## Quick start

Requirements: a Linux Docker host with Docker Engine and Docker Compose v2. `linux/amd64` is supported.

```bash
mkdir docker-browser && cd docker-browser
curl -fsSLO https://raw.githubusercontent.com/cainiaocome/docker-browser/main/compose.yaml
```

Create a `.env` file (recommended). The service works with defaults, but you should change the token before exposing it:

```dotenv
BROWSER_ADMIN_TOKEN=replace-with-a-long-random-token
BROWSER_TICKET_SECRET=replace-with-a-long-random-secret
```

Start it:

```bash
docker compose pull
docker compose up -d
```

Or use the included Makefile:

```bash
make up        # pulls the latest image and starts the service
make logs      # optional: follow logs
make help      # list all targets
```

Lifecycle targets:

```bash
make down      # stops controller and all sandbox browser containers; keeps data volume
make destroy   # removes all containers, network, and the data volume (all browser data is lost)
make restart   # pulls and recreates the controller; sandbox containers are left running
```

Open <http://localhost:8000/admin> and sign in with your `BROWSER_ADMIN_TOKEN` (default: `dev-admin-token`).

Create a sandbox, click **Live view**, and watch Chromium appear in noVNC. Click **Copy CDP URL** to copy the WebSocket endpoint for your agent.

### Docker run (without Compose)

```bash
docker volume create docker-browser-data

docker run -d \
  --name docker-browser \
  --restart unless-stopped \
  -p 8000:8000 \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v docker-browser-data:/data \
  -e BROWSER_ADMIN_TOKEN="replace-with-a-long-random-token" \
  -e BROWSER_TICKET_SECRET="replace-with-a-long-random-secret" \
  ghcr.io/cainiaocome/docker-browser:latest
```

The controller detects that `/data` is the `docker-browser-data` volume and mounts the same volume into each sandbox container. No host source directory is needed.

> The controller talks to the Docker socket to create per-sandbox runtime containers. Give it access to `/var/run/docker.sock`. Do not expose the API to untrusted users: this is a single-node, trusted-environment service, not hardened multi-tenant isolation.

## How it works

```text
                +-------------------------------------------------------+
Browser / API   |  docker-browser controller container                  |
client  ------> |  Go HTTP API · admin dashboard · CDP/noVNC proxy      |
                |  /data/sandboxes.json · /data/sandboxes/<id>/...      |
                +--------------------------+----------------------------+
                                           | Docker socket
                    +----------------------+----------------------+
                    |                                             |
         sandbox container (same image)               sandbox container
         Xvfb + Openbox + tint2 + Chromium            Xvfb + Openbox + tint2 + Chromium
         x11vnc + noVNC · CDP on :9223                ...
         mounts the same /data volume
```

- The default role of the image is `controller`. It serves the dashboard/API and creates runtime containers with the same image using the `runtime` role.
- Each runtime container runs `Xvfb`, `Openbox`, a `tint2` taskbar/panel, Chromium, `x11vnc`, noVNC/websockify, and a local CDP relay.
- Runtime ports are **not published** on the host. The controller reaches them over the Docker network and proxies CDP and noVNC with signed tickets.
- Data lives in one Docker volume at `/data`:
  ```text
  /data/sandboxes.json
  /data/settings.json
  /data/sandboxes/<sandbox-id>/
    browser-profile/
    workspace/
      downloads/
      uploads/
  ```

Stop (`pause`) removes the runtime container but preserves the profile and files. Start recreates the runtime using the existing workspace. Delete removes the container and data.

## Using the API

All management endpoints require `Authorization: Bearer <BROWSER_ADMIN_TOKEN>`. Interactive OpenAPI docs are available at <http://localhost:8000/docs>.

### Create a sandbox

```bash
curl -sS -X POST http://localhost:8000/api/sandboxes \
  -H "Authorization: Bearer dev-admin-token" \
  -H "Content-Type: application/json" \
  -d '{"name":"demo","url":"https://example.com","width":1920,"height":1080}'
```

### Get a CDP URL for Playwright

```bash
curl -sS -X POST http://localhost:8000/api/sandboxes/demo/cdp/ticket \
  -H "Authorization: Bearer dev-admin-token" \
  -H "Content-Type: application/json" \
  -d '{}'
```

```python
import httpx
from playwright.sync_api import sync_playwright

BASE = "http://localhost:8000"
HEADERS = {"Authorization": "Bearer dev-admin-token"}

sandbox = httpx.post(f"{BASE}/api/sandboxes", json={"url": "https://example.com"}, headers=HEADERS).json()
sandbox_id = sandbox["id"]

cdp_url = httpx.post(
    f"{BASE}/api/sandboxes/{sandbox_id}/cdp/ticket", json={}, headers=HEADERS
).json()["cdp_url"]

with sync_playwright() as p:
    browser = p.chromium.connect_over_cdp(cdp_url)
    page = browser.contexts[0].pages[0]
    page.goto("https://example.com")
    print(page.title())
    browser.close()
```

See [`examples/playwright_connect.py`](examples/playwright_connect.py) for a complete runnable example.

### Screenshots and browser actions

```bash
# PDF/PNG page screenshot (or type=window for the full desktop)
curl -sS "http://localhost:8000/api/sandboxes/demo/browser/screenshot?type=page&format=png" \
  -H "Authorization: Bearer dev-admin-token" -o screen.png

# Navigate
curl -sS -X POST http://localhost:8000/api/sandboxes/demo/browser/navigate \
  -H "Authorization: Bearer dev-admin-token" \
  -H "Content-Type: application/json" \
  -d '{"url":"https://example.com"}'

# Execute GUI actions
curl -sS -X POST http://localhost:8000/api/sandboxes/demo/browser/actions \
  -H "Authorization: Bearer dev-admin-token" \
  -H "Content-Type: application/json" \
  -d '{"actions":[
        {"type":"click","x":450,"y":320},
        {"type":"type","text":"hello world"},
        {"type":"key","key":"Enter"},
        {"type":"wait","ms":1000},
        {"type":"scroll","delta_y":600}
      ]}'
```

Action types: `goto`/`navigate`, `click`, `type`, `key` (supports `Enter`, `Tab`, `Escape`, arrows, `Control+A`, etc.), `scroll`, `wait`, `reload`.

### Live view / human handoff

```bash
curl -sS -X POST http://localhost:8000/api/sandboxes/demo/session/ticket \
  -H "Authorization: Bearer dev-admin-token" \
  -H "Content-Type: application/json" \
  -d '{}'
```

Open the returned `session_url` in a browser. It sets an HTTP-only sandbox cookie and redirects to noVNC. Stop agent actions before taking over, then resume agent actions when finished.

### File exchange

The sandbox workspace is available over HTTP and on disk inside the container:

```bash
# Upload a file (raw request body)
curl -sS -X PUT http://localhost:8000/api/sandboxes/demo/files/uploads/input.txt \
  -H "Authorization: Bearer dev-admin-token" \
  --data-binary "hello from the host"

# List files
curl -sS http://localhost:8000/api/sandboxes/demo/files \
  -H "Authorization: Bearer dev-admin-token"

# Download a file
curl -sS http://localhost:8000/api/sandboxes/demo/files/uploads/input.txt \
  -H "Authorization: Bearer dev-admin-token"
```

Browser downloads are saved to `workspace/downloads/`. Files uploaded to `workspace/uploads/` are visible to the browser via the workspace. Full endpoint reference: [`docs/api.md`](docs/api.md).

## Configuration

Put variables in `.env` next to `compose.yaml`, or pass them with `docker run -e`. See [`.env.example`](.env.example) for a copyable file containing every option.

Many runtime-tunable settings can also be edited from the dashboard **Settings** panel (or `GET`/`PATCH /api/settings` and `POST /api/settings/reset`). Saved overrides live in `settings.json` inside the data volume, take precedence over `.env` defaults, and apply immediately without a restart. Deployment-level settings (admin token, ticket secret, image/network, ports, data directory) remain environment-only and are shown read-only in the panel.

Extensions can be force-installed through Chromium's managed policy mechanism without any Google enterprise account or domain: set `BROWSER_EXTENSION_IDS` (or the **Extensions** field in Settings) to comma-separated Chrome Web Store extension IDs. The controller generates an `ExtensionInstallForcelist` policy at runtime in each sandbox container, Chromium downloads/updates the extensions from the Chrome Web Store, and has background networking enabled for extension installs. For example, uBlock Origin Lite is `ddkjiahejlhfcafbddmgiahcphecmpfh`. Extension changes apply to newly created or restarted sandboxes, and the extension files/settings live in the sandbox browser profile.

| Variable | Default | Description |
| --- | --- | --- |
| `BROWSER_APP_NAME` | `docker-browser` | Service name reported by `/api/info`. |
| `BROWSER_ADMIN_TOKEN` | `dev-admin-token` | Bearer token for the dashboard and REST API. Change this for any shared or public deployment. |
| `BROWSER_TICKET_SECRET` | random per startup | HMAC secret for CDP and live-view tickets. Set it to keep links valid across restarts. |
| `BROWSER_PUBLIC_URL` | derived from request | Public base URL, e.g. `https://browser.example.com`, when behind a reverse proxy or TLS terminator. Can also be set in the dashboard Settings panel. |
| `BROWSER_BIND_HOST` | `0.0.0.0` | Host interface for the published controller port (Compose only). Use `127.0.0.1` with an SSH tunnel or local reverse proxy. |
| `BROWSER_PORT` | `8000` | Host port for the controller (Compose only). |
| `BROWSER_CONTAINER_NAME` | `docker-browser` | Controller container name (Compose only). |
| `BROWSER_DATA_VOLUME` | `docker-browser-data` | Docker volume name used for persistent sandbox data (Compose only). |
| `BROWSER_IMAGE` | `ghcr.io/cainiaocome/docker-browser:latest` | Image used by Compose for the controller (Compose only). |
| `BROWSER_RUNTIME_IMAGE` | controller's image | Image used for sandbox containers. Defaults to the image the controller is running. |
| `BROWSER_RUNTIME_NETWORK` | detected | Docker network to attach sandbox containers to. Auto-detected from the controller container by default. |
| `BROWSER_DATA_DIR` | `/data` | Data directory inside the controller (and runtime) containers. Compose mounts the data volume here. |
| `BROWSER_DEFAULT_URL` | `https://example.com` | Default starting URL for new sandboxes. |
| `BROWSER_DEFAULT_WIDTH` / `HEIGHT` | `1920` / `1080` | Default desktop size. |
| `BROWSER_DEFAULT_LOCALE` | `en-US` | Default Chromium locale. |
| `BROWSER_DEFAULT_TIMEZONE` | unset | Default container timezone. |
| `BROWSER_DARK_MODE` | `true` | Dark Chromium UI plus automatic dark rendering for web contents; set to `false` for default light rendering. |
| `BROWSER_TICKET_TTL_SEC` | `31536000` | Default CDP ticket lifetime (365 days). |
| `BROWSER_SESSION_COOKIE_TTL_SEC` | `43200` | Live-view cookie lifetime (12 hours). |
| `BROWSER_START_TIMEOUT_SEC` | `45` | How long to wait for a new sandbox's CDP endpoint. |
| `BROWSER_RECONCILE_INTERVAL_SEC` | `15` | How often the controller reconciles sandboxes with Docker. |
| `BROWSER_MAX_UPLOAD_BYTES` | `104857600` | Upload size limit (100 MiB). |
| `BROWSER_FORWARDED_ALLOW_IPS` | `127.0.0.1` (`*` in Compose) | Controller trusted proxy list for `X-Forwarded-*` headers. |
| `BROWSER_GPU` | `false` | Set to `true` to enable software WebGL/SwiftShader flags in sandbox Chromium. |
| `BROWSER_EXTENSION_IDS` | unset | Comma-separated Chrome Web Store extension IDs to force-install via Chromium managed policy (for example `ddkjiahejlhfcafbddmgiahcphecmpfh` for uBlock Origin Lite). New/restarted sandboxes need Web Store access. |

### Reverse proxy / HTTPS

Set `BROWSER_PUBLIC_URL=https://browser.example.com` so generated CDP and live-view URLs use the public HTTPS host (`wss://` for CDP). If you rely on `X-Forwarded-Proto`/`X-Forwarded-Host`, restrict `BROWSER_FORWARDED_ALLOW_IPS` to your proxy's IP/CIDR.

Example Caddy config:

```caddy
browser.example.com {
    reverse_proxy 127.0.0.1:8000
}
```

Keep the controller port bound to `127.0.0.1` in that setup (`BROWSER_BIND_HOST=127.0.0.1`).

## Refresh / upgrade

```bash
make up          # pulls latest, starts/recreates
# or
docker compose pull && docker compose up -d
```

Pinned tags (`latest`, `sha-<short>`, semantic version tags from git tags) are published to GHCR by GitHub Actions on pushes to `main` and `v*` tags.

## Development

Local development requires Go 1.25 or newer. The controller is a single static Go binary (`CGO_ENABLED=0`, pure Go) with the dashboard embedded; the runtime uses shell scripts and Chromium/Xvfb/noVNC. It uses the official Docker Go SDK (`github.com/moby/moby/client`, built on `github.com/moby/moby/api`) for container orchestration and `github.com/chromedp/cdproto` for typed CDP helpers; the raw CDP command endpoint still passes arbitrary methods through. There is no frontend build step.

```text
.
├── src/
│   ├── cmd/docker-browser/   # controller entrypoint
│   └── internal/             # config, server, manager, runtime, dockerclient, cdp, wsproxy, store, tickets
├── scripts/                  # controller/runtime entrypoint and desktop startup scripts
├── runtime/                  # supervisord, Openbox, and tint2 configuration
├── docs/                     # API reference
├── examples/                 # Playwright CDP connection example
├── Dockerfile
├── compose.yaml
├── Makefile
├── go.mod
└── .env.example
```

```bash
go test ./...       # Go unit and API tests
make test           # go vet, bash -n, Go test suite
make build          # build image locally (multi-stage Go + Debian runtime)
make up             # pull and start via compose
go run ./src/cmd/docker-browser  # run controller on host (needs Docker + BROWSER_DATA_DIR + BROWSER_RUNTIME_IMAGE)
```

### Tests

`make test` runs `go vet ./...`, shell syntax checks, and the fast Go test suite without requiring Docker. It covers configuration parsing and persistence, ticket signing/verification, sandbox state, Docker API requests, sandbox lifecycle/reconciliation, filesystem/path safety, CDP command encoding, WebSocket proxying, REST API routes, settings UI/API behavior, noVNC session routing, shell scripts, and admin JavaScript syntax.

The Docker end-to-end regression test requires a local image:

```bash
make build
BROWSER_TEST_IMAGE=docker-browser:e2e-test make test-integration
```

CI sets up Go, runs `go vet`, shell syntax checks, and the Go test suite on every push and pull request before publishing multi-tag images to GHCR via [`.github/workflows/publish.yml`](.github/workflows/publish.yml).

## Security and limitations

- Target deployment is a single trusted node. Sandboxes are separate containers/workspaces, but they are not a hardened boundary for mutually untrusted tenants.
- The controller needs access to `/var/run/docker.sock`, which is effectively root on the Docker host. Protect the controller API and token accordingly.
- Admin tokens, ticket secrets, ticketed CDP URLs, and live-view URLs grant access to browsers; keep them private.
- A runtime container stop does not suspend memory; it removes the container and keeps the on-disk profile/files.
- Runtime containers use the Docker restart policy `unless-stopped`, so they survive Docker daemon or host restarts; the controller reconciles their state and addresses when it comes back. Dashboard Stop/Restart/Delete still removes the container deliberately.
- Browser logins may expire or fail to restore depending on the site; profile persistence is best-effort.
- Only `linux/amd64` images are published by the default workflow.

## Why this is simpler than a local-build setup

- One published image serves both controller and runtime roles.
- No repo clone or host source path is required on the server; Compose only needs the image, a volume, and the Docker socket.
- Runtime containers share the same named volume automatically; paths don't need to match the host checkout.
- The controller auto-detects its Docker network, runtime image, and data volume, so a plain `docker run` also works.
- The dashboard is bundled; there is no Node/pnpm build.
