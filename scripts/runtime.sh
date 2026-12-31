#!/usr/bin/env bash
set -euo pipefail

export DISPLAY="${BROWSER_DISPLAY:-:99}"
export BROWSER_SANDBOX_DIR="${BROWSER_SANDBOX_DIR:-/data/sandbox}"
export BROWSER_WORKSPACE_DIR="${BROWSER_WORKSPACE_DIR:-${BROWSER_SANDBOX_DIR}/workspace}"
export BROWSER_DOWNLOAD_DIR="${BROWSER_DOWNLOAD_DIR:-${BROWSER_WORKSPACE_DIR}/downloads}"
export BROWSER_UPLOAD_DIR="${BROWSER_UPLOAD_DIR:-${BROWSER_WORKSPACE_DIR}/uploads}"
export BROWSER_USER_DATA_DIR="${BROWSER_USER_DATA_DIR:-${BROWSER_SANDBOX_DIR}/browser-profile}"
export BROWSER_LOCALE="${BROWSER_LOCALE:-en-US}"
export BROWSER_WINDOW_WIDTH="${BROWSER_WINDOW_WIDTH:-1920}"
export BROWSER_WINDOW_HEIGHT="${BROWSER_WINDOW_HEIGHT:-1080}"
export BROWSER_DEFAULT_URL="${BROWSER_DEFAULT_URL:-about:blank}"
export BROWSER_DARK_MODE="${BROWSER_DARK_MODE:-true}"
export XVFB_SCREEN="${BROWSER_WINDOW_WIDTH}x${BROWSER_WINDOW_HEIGHT}x24"
export NOVNC_WEB_ROOT="${NOVNC_WEB_ROOT:-/usr/share/novnc}"

mkdir -p \
  "${BROWSER_DOWNLOAD_DIR}" \
  "${BROWSER_UPLOAD_DIR}" \
  "${BROWSER_USER_DATA_DIR}" \
  /var/log/docker-browser \
  /run/docker-browser \
  /tmp/chrome-cache

# Enterprise policy: force-install Chrome Web Store extensions configured by the
# controller. Chromium reads managed policies from this directory at startup.
POLICY_FILE="/etc/chromium/policies/managed/docker-browser.json"
if [ -n "${BROWSER_EXTENSION_POLICY_JSON:-}" ]; then
  mkdir -p "$(dirname "${POLICY_FILE}")"
  printf '%s\n' "${BROWSER_EXTENSION_POLICY_JSON}" > "${POLICY_FILE}"
else
  rm -f "${POLICY_FILE}"
fi

# Remove stale singleton files left by an unclean shutdown.
rm -f \
  "${BROWSER_USER_DATA_DIR}/SingletonCookie" \
  "${BROWSER_USER_DATA_DIR}/SingletonLock" \
  "${BROWSER_USER_DATA_DIR}/SingletonSocket" || true

# Chromium downloads to ~/Downloads by default; point that at the sandbox volume.
rm -rf /root/Downloads
ln -s "${BROWSER_DOWNLOAD_DIR}" /root/Downloads

# Both UTF-8 locales are generated in the image.
if [[ "${BROWSER_LOCALE,,}" == zh* ]]; then
  export LANG=zh_CN.UTF-8
  export LC_ALL=zh_CN.UTF-8
else
  export LANG=en_US.UTF-8
  export LC_ALL=en_US.UTF-8
fi

exec /usr/bin/supervisord -n -c /opt/docker-browser/runtime/supervisord.conf
