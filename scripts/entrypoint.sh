#!/usr/bin/env bash
set -euo pipefail

ROLE="${1:-controller}"

case "${ROLE}" in
  controller|api)
    cd /opt/docker-browser
    exec uvicorn app.main:app \
      --host 0.0.0.0 \
      --port "${BROWSER_PORT:-8000}" \
      --proxy-headers \
      --forwarded-allow-ips="${BROWSER_FORWARDED_ALLOW_IPS:-127.0.0.1}"
    ;;
  runtime)
    exec /opt/docker-browser/scripts/runtime.sh
    ;;
  *)
    echo "Unknown role '${ROLE}'. Expected 'controller' or 'runtime'." >&2
    exit 1
    ;;
esac
