#!/usr/bin/env bash
set -euo pipefail
export DISPLAY="${BROWSER_DISPLAY:-:99}"

BROWSER_BIN="${BROWSER_BIN:-/usr/bin/chromium}"
BROWSER_WINDOW_WIDTH="${BROWSER_WINDOW_WIDTH:-1920}"
BROWSER_WINDOW_HEIGHT="${BROWSER_WINDOW_HEIGHT:-1080}"
BROWSER_LOCALE="${BROWSER_LOCALE:-en-US}"
BROWSER_USER_DATA_DIR="${BROWSER_USER_DATA_DIR:-/data/sandbox/browser-profile}"
BROWSER_DEFAULT_URL="${BROWSER_DEFAULT_URL:-about:blank}"
BROWSER_DARK_MODE="${BROWSER_DARK_MODE:-true}"

for _ in $(seq 1 100); do
  if [ -S "/tmp/.X11-unix/X${DISPLAY#:}" ]; then
    break
  fi
  sleep 0.1
done

mkdir -p "${BROWSER_USER_DATA_DIR}" /tmp/chrome-cache
rm -f "${BROWSER_USER_DATA_DIR}"/Singleton{Cookie,Lock,Socket} || true

PROXY_FLAGS=()
if [ -n "${HTTP_PROXY:-}" ] || [ -n "${HTTPS_PROXY:-}" ]; then
  if [ -n "${HTTP_PROXY:-}" ] && [ -n "${HTTPS_PROXY:-}" ]; then
    _proxy_server="http=${HTTP_PROXY};https=${HTTPS_PROXY}"
  elif [ -n "${HTTP_PROXY:-}" ]; then
    _proxy_server="${HTTP_PROXY}"
  else
    _proxy_server="${HTTPS_PROXY}"
  fi
  PROXY_FLAGS+=("--proxy-server=${_proxy_server}")
fi
if [ -n "${NO_PROXY:-}" ]; then
  PROXY_FLAGS+=("--proxy-bypass-list=${NO_PROXY}")
fi

CHROMIUM_FEATURES="UseOzonePlatform"
DARK_FLAGS=()
case "${BROWSER_DARK_MODE,,}" in
  1|true|yes|on)
    CHROMIUM_FEATURES="${CHROMIUM_FEATURES},WebContentsForceDark"
    DARK_FLAGS+=("--force-dark-mode")
    ;;
esac

NETWORK_FLAGS=()
if [ -z "${BROWSER_EXTENSION_POLICY_JSON:-}" ]; then
  # Extension updates/force-installs require background networking; keep it
  # disabled for normal sandboxes without managed extensions.
  NETWORK_FLAGS+=("--disable-background-networking")
fi

if [ "${BROWSER_GPU:-false}" = "true" ]; then
  GPU_FLAGS=(
    "--ignore-gpu-blocklist"
    "--enable-webgl"
    "--enable-webgl2"
    "--use-gl=angle"
    "--use-angle=swiftshader"
  )
else
  GPU_FLAGS=("--disable-gpu")
fi

exec "${BROWSER_BIN}" \
  --lang="${BROWSER_LOCALE}" \
  --gtk-version=3 \
  --enable-features="${CHROMIUM_FEATURES}" \
  --ozone-platform=x11 \
  --display="${DISPLAY}" \
  --no-sandbox \
  --no-first-run \
  --no-default-browser-check \
  "${NETWORK_FLAGS[@]+"${NETWORK_FLAGS[@]}"}" \
  --disable-dev-shm-usage \
  --disable-sync \
  --disable-translate \
  --disable-blink-features=AutomationControlled \
  --disable-features=TranslateUI,Translate,MediaRouter \
  --test-type \
  --hide-crash-restore-bubble \
  --force-color-profile=srgb \
  "${DARK_FLAGS[@]+"${DARK_FLAGS[@]}"}" \
  "${GPU_FLAGS[@]}" \
  "${PROXY_FLAGS[@]+"${PROXY_FLAGS[@]}"}" \
  --window-position=0,0 \
  --window-size="${BROWSER_WINDOW_WIDTH},${BROWSER_WINDOW_HEIGHT}" \
  --start-maximized \
  --user-data-dir="${BROWSER_USER_DATA_DIR}" \
  --disk-cache-dir=/tmp/chrome-cache \
  --remote-debugging-address=127.0.0.1 \
  --remote-debugging-port=9222 \
  --remote-allow-origins=* \
  "${BROWSER_DEFAULT_URL}"
