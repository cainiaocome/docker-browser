from __future__ import annotations

import re
import shutil
import subprocess
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]


def test_shell_scripts_are_executable_and_valid():
    scripts = sorted((ROOT / "scripts").glob("*.sh"))
    assert scripts
    for script in scripts:
        assert script.stat().st_mode & 0o111, f"{script.name} is not executable"
        result = subprocess.run(
            ["bash", "-n", str(script)],
            capture_output=True,
            text=True,
            timeout=10,
        )
        assert result.returncode == 0, f"{script.name}: {result.stderr}"


def test_entrypoint_rejects_unknown_role():
    result = subprocess.run(
        ["bash", str(ROOT / "scripts" / "entrypoint.sh"), "bogus"],
        capture_output=True,
        text=True,
        timeout=10,
    )
    assert result.returncode == 1
    assert "Unknown role" in result.stderr
    assert "controller" in result.stderr and "runtime" in result.stderr


def test_admin_inline_javascript_parses():
    node = shutil.which("node")
    if not node:
        pytest.skip("node is not installed")
    html = (ROOT / "app" / "static" / "admin" / "index.html").read_text("utf-8")
    scripts = re.findall(r"<script(?:\s[^>]*)?>([\s\S]*?)</script>", html)
    inline = [script for script in scripts if script.strip()]
    assert inline, "expected inline admin JavaScript"
    assert ">Copy CDP URL</button>" in html
    assert "document.execCommand(\"copy\")" in html
    assert 'id="settings-btn"' in html
    assert 'id="settings-overlay"' in html
    assert 'id="settings-form"' in html
    assert 'id="set-dark-mode"' in html
    assert 'id="set-gpu"' in html
    assert 'id="set-ticket-ttl"' in html
    assert "/api/settings" in html
    assert "Reset to .env defaults" in html
    for index, script in enumerate(inline):
        path = ROOT / "tests" / f".admin-inline-{index}.js"
        path.write_text(script, "utf-8")
        try:
            result = subprocess.run(
                [node, "--check", str(path)],
                capture_output=True,
                text=True,
                timeout=20,
            )
            assert result.returncode == 0, result.stderr
        finally:
            path.unlink(missing_ok=True)


def test_dockerfile_and_compose_reference_expected_assets():
    dockerfile = (ROOT / "Dockerfile").read_text("utf-8")
    assert "COPY app ./app" in dockerfile
    assert "COPY scripts ./scripts" in dockerfile
    assert "COPY runtime ./runtime" in dockerfile
    assert "tint2" in dockerfile
    assert "x11-xserver-utils" in dockerfile
    assert "EXPOSE 8000" in dockerfile
    assert 'ENTRYPOINT ["/opt/docker-browser/scripts/entrypoint.sh"]' in dockerfile
    assert 'CMD ["controller"]' in dockerfile

    compose = (ROOT / "compose.yaml").read_text("utf-8")
    assert "ghcr.io/cainiaocome/docker-browser" in compose
    assert "/var/run/docker.sock:/var/run/docker.sock" in compose
    assert "8000" in compose
    assert "healthcheck" in compose


def test_runtime_supervisor_references_existing_scripts():
    config = (ROOT / "runtime" / "supervisord.conf").read_text("utf-8")
    referenced = set(re.findall(r"/opt/docker-browser/scripts/([A-Za-z0-9_.-]+)", config))
    for script_name in referenced:
        assert (ROOT / "scripts" / script_name).is_file()
    for program in ("xvfb", "openbox", "tint2", "chromium", "socat-cdp", "x11vnc", "novnc"):
        assert f"[program:{program}]" in config


def test_novnc_and_vnc_ports_match_controller_defaults():
    novnc = (ROOT / "scripts" / "start_novnc.sh").read_text("utf-8")
    x11vnc = (ROOT / "scripts" / "start_x11vnc.sh").read_text("utf-8")
    assert 'NOVNC_PORT="${NOVNC_PORT:-6080}"' in novnc
    assert 'VNC_PORT="${VNC_PORT:-5900}"' in novnc
    assert 'VNC_PORT="${VNC_PORT:-5900}"' in x11vnc
    assert "-nobell" in x11vnc
    assert '127.0.0.1:${VNC_PORT}' in novnc


def test_chromium_dark_mode_default_and_override_are_supported():
    chromium = (ROOT / "scripts" / "start_chromium.sh").read_text("utf-8")
    runtime = (ROOT / "scripts" / "runtime.sh").read_text("utf-8")
    assert 'BROWSER_DARK_MODE="${BROWSER_DARK_MODE:-true}"' in chromium
    assert 'BROWSER_DARK_MODE="${BROWSER_DARK_MODE:-true}"' in runtime
    assert "WebContentsForceDark" in chromium
    assert "--force-dark-mode" in chromium
    assert 'case "${BROWSER_DARK_MODE,,}" in' in chromium


def test_lightweight_desktop_panel_and_background():
    tint2 = (ROOT / "runtime" / "tint2rc").read_text("utf-8")
    assert "panel_items = TC" in tint2
    assert "panel_position = bottom center horizontal" in tint2
    assert "taskbar_mode = single_desktop" in tint2
    assert "mouse_left = toggle_iconify" in tint2
    assert "panel_shadow" not in tint2
    assert "wm_strut" not in tint2

    openbox = (ROOT / "scripts" / "start_openbox.sh").read_text("utf-8")
    assert 'xsetroot -solid "#0b1220"' in openbox

    # The wildcard window rule must not override tint2's dock placement.
    assert '<application class="*">\n      <decor>no</decor>\n    </application>' in (
        ROOT / "runtime" / "openbox-rc.xml"
    ).read_text("utf-8")

    start_tint2 = ROOT / "scripts" / "start_tint2.sh"
    assert start_tint2.stat().st_mode & 0o111
    tint2_script = start_tint2.read_text("utf-8")
    assert "exec tint2 -c /opt/docker-browser/runtime/tint2rc" in tint2_script


def test_env_file_is_ignored():
    gitignore = (ROOT / ".gitignore").read_text("utf-8").splitlines()
    assert ".env" in gitignore
    assert "!.env.example" in gitignore
