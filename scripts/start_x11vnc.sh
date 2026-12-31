#!/usr/bin/env bash
set -euo pipefail
export DISPLAY="${BROWSER_DISPLAY:-:99}"
VNC_PORT="${VNC_PORT:-5900}"

for _ in $(seq 1 100); do
  if [ -S "/tmp/.X11-unix/X${DISPLAY#:}" ]; then
    break
  fi
  sleep 0.1
done

exec x11vnc \
  -display "${DISPLAY}" \
  -forever \
  -shared \
  -rfbport "${VNC_PORT}" \
  -nopw \
  -localhost \
  -xkb \
  -nobell \
  -noxdamage \
  -nowf
