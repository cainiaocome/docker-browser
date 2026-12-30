#!/usr/bin/env bash
set -euo pipefail
VNC_PORT="${VNC_PORT:-5900}"
NOVNC_PORT="${NOVNC_PORT:-6080}"
NOVNC_WEB_ROOT="${NOVNC_WEB_ROOT:-/usr/share/novnc}"

exec websockify --web="${NOVNC_WEB_ROOT}" "0.0.0.0:${NOVNC_PORT}" "127.0.0.1:${VNC_PORT}"
