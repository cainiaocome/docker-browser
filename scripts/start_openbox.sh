#!/usr/bin/env bash
set -euo pipefail
export DISPLAY="${BROWSER_DISPLAY:-:99}"

for _ in $(seq 1 100); do
  if [ -S "/tmp/.X11-unix/X${DISPLAY#:}" ]; then
    break
  fi
  sleep 0.1
done

if command -v xsetroot >/dev/null 2>&1; then
  xsetroot -solid "#0b1220"
fi

exec openbox --config-file /opt/docker-browser/runtime/openbox-rc.xml
