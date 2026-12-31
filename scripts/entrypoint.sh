#!/usr/bin/env bash
set -euo pipefail

ROLE="${1:-controller}"

case "${ROLE}" in
  controller|api)
    cd /opt/docker-browser
    exec /opt/docker-browser/docker-browser
    ;;
  runtime)
    exec /opt/docker-browser/scripts/runtime.sh
    ;;
  *)
    echo "Unknown role '${ROLE}'. Expected 'controller' or 'runtime'." >&2
    exit 1
    ;;
esac
