from __future__ import annotations

import json
from pathlib import Path
from types import SimpleNamespace

import pytest

from app import manager as manager_module
from app.docker_runtime import RuntimeErrorWithLogs
from app.manager import LifecycleError, SandboxManager
from tests.helpers import FakeContainer, FakeRuntime


@pytest.fixture
def manager(settings):
    sandbox_manager = SandboxManager(settings)
    sandbox_manager.runtime = FakeRuntime(settings)
    sandbox_manager.store.load()
    return sandbox_manager


def test_startup_loads_state_and_reconciles(settings, manager):
    manager.store.add(
        {
            "id": "sb_existing",
            "name": "existing",
            "status": "running",
            "created_at": "2026-01-01T00:00:00Z",
            "updated_at": "2026-01-01T00:00:00Z",
            "last_active_at": "2026-01-01T00:00:00Z",
        }
    )
    container = FakeContainer("runtime-existing", sandbox_id="sb_existing")
    manager.runtime.containers["sb_existing"] = container
    manager.startup()
    loaded = manager.store.get_by_id("sb_existing")
    assert loaded["status"] == "running"
    assert loaded["container_id"] == "runtime-existing"
    assert loaded["host"] == "172.18.0.3"


def test_create_defaults_and_persistence(settings, manager):
    result = manager.create({})
    assert result["id"].startswith("sb_")
    assert result["name"] == f"sandbox-{result['id'].split('_', 1)[1]}"
    assert result["status"] == "running"
    assert result["url"] == settings.default_url
    assert result["width"] == settings.default_width
    assert result["height"] == settings.default_height
    assert result["locale"] == settings.default_locale
    assert result["timezone"] is None
    assert result["http_proxy"] is None
    assert result["container_id"] == "runtime-1"
    assert result["host"]
    assert manager.runtime.wait_calls[0][1:] == (settings.cdp_port, settings.start_timeout_sec)
    assert (settings.sandbox_workspace_dir(result["id"]) / "uploads").is_dir()

    reloaded = SandboxManager(settings)
    reloaded.store.load()
    assert reloaded.store.get_by_id(result["id"])["name"] == result["name"]


def test_create_with_explicit_fields(settings, manager):
    result = manager.create(
        {
            "name": " Demo_Box.1 ",
            "url": "https://example.org",
            "width": 1280,
            "height": 720,
            "locale": "zh-CN",
            "timezone": "Asia/Shanghai",
            "http_proxy": "http://proxy:8080",
            "https_proxy": "http://proxy:8443",
            "no_proxy": "localhost,.internal",
        }
    )
    assert result["name"] == "Demo_Box.1"
    assert result["url"] == "https://example.org"
    assert result["width"] == 1280
    assert result["height"] == 720
    assert result["locale"] == "zh-CN"
    assert result["timezone"] == "Asia/Shanghai"
    assert result["http_proxy"] == "http://proxy:8080"
    assert result["https_proxy"] == "http://proxy:8443"
    assert result["no_proxy"] == "localhost,.internal"
    created_sandbox = manager.runtime.create_calls[0]["sandbox"]
    assert created_sandbox["id"] == result["id"]
    assert created_sandbox["url"] == "https://example.org"


@pytest.mark.parametrize("bad_name", ["bad name", "-leading", ".dot", "a" * 64, "slash/name"])
def test_create_rejects_invalid_names(manager, bad_name: str):
    with pytest.raises(LifecycleError) as exc:
        manager.create({"name": bad_name})
    assert exc.value.status_code == 400
    assert manager.store.all() == []


def test_create_rejects_duplicate_name_case_insensitively(manager):
    manager.create({"name": "Unique"})
    with pytest.raises(LifecycleError) as exc:
        manager.create({"name": "unique"})
    assert exc.value.status_code == 409
    assert len(manager.store.all()) == 1


def test_create_blank_name_generates_default(manager):
    result = manager.create({"name": "   "})
    assert result["name"] == f"sandbox-{result['id'].split('_', 1)[1]}"


def test_create_startup_failure_marks_error_and_cleans_up(manager):
    manager.runtime.wait_error = RuntimeErrorWithLogs("CDP did not start")
    with pytest.raises(LifecycleError) as exc:
        manager.create({"name": "broken"})
    assert exc.value.status_code == 502
    assert "CDP did not start" in exc.value.message
    record = manager.store.get("broken")
    assert record["status"] == "error"
    assert record["container_id"] is None
    assert record["host"] is None
    assert "CDP did not start" in record["error"]
    assert manager.runtime.containers == {}
    assert manager.runtime.removed


def test_create_container_failure_marks_error(manager):
    manager.runtime.create_error = RuntimeErrorWithLogs("docker unavailable")
    with pytest.raises(LifecycleError) as exc:
        manager.create({"name": "broken2"})
    assert exc.value.status_code == 502
    record = manager.store.get("broken2")
    assert record["status"] == "error"
    assert "docker unavailable" in record["error"]


def test_start_stop_restart_and_delete_lifecycle(manager):
    created = manager.create({"name": "lifecycle"})
    sandbox_id = created["id"]
    workspace = manager.settings.sandbox_workspace_dir(sandbox_id)
    (workspace / "uploads" / "keep.txt").write_text("persisted")

    stopped = manager.stop("lifecycle")
    assert stopped["status"] == "stopped"
    assert stopped["container_id"] is None
    assert stopped["host"] is None
    assert manager.runtime.find_container(sandbox_id) is None
    assert (workspace / "uploads" / "keep.txt").read_text() == "persisted"

    started = manager.start(sandbox_id)
    assert started["status"] == "running"
    assert started["container_id"] != created["container_id"]
    assert (workspace / "uploads" / "keep.txt").read_text() == "persisted"
    create_count = len(manager.runtime.create_calls)
    again = manager.start(sandbox_id)
    assert again["status"] == "running"
    assert len(manager.runtime.create_calls) == create_count

    restarted = manager.restart(sandbox_id)
    assert restarted["status"] == "running"
    assert restarted["container_id"] != started["container_id"]

    deleted_id = manager.delete("lifecycle")
    assert deleted_id == sandbox_id
    assert manager.store.get_by_id(sandbox_id) is None
    assert not workspace.exists()
    assert manager.runtime.find_container(sandbox_id) is None


def test_start_and_restart_failure_paths(manager):
    created = manager.create({"name": "fail-later"})
    sandbox_id = created["id"]
    manager.runtime.create_error = RuntimeErrorWithLogs("boom")
    with pytest.raises(LifecycleError) as exc:
        manager.restart(sandbox_id)
    assert exc.value.status_code == 502
    assert "failed to restart sandbox: boom" in exc.value.message
    assert manager.store.get_by_id(sandbox_id)["status"] == "error"

    manager.runtime.create_error = RuntimeErrorWithLogs("start boom")
    with pytest.raises(LifecycleError) as exc:
        manager.start(sandbox_id)
    assert exc.value.status_code == 502
    assert "failed to start sandbox: start boom" in exc.value.message


def test_missing_sandbox_operations_raise_404(manager):
    for action in (
        lambda: manager.stop("missing"),
        lambda: manager.start("missing"),
        lambda: manager.restart("missing"),
        lambda: manager.delete("missing"),
        lambda: manager.logs("missing"),
        lambda: manager.browser_info("missing"),
        lambda: manager.list_files("missing"),
    ):
        with pytest.raises(LifecycleError) as exc:
            action()
        assert exc.value.status_code == 404


def test_require_running_checks_status_and_container(manager):
    created = manager.create({"name": "running-check"})
    sandbox_id = created["id"]
    assert manager.require_running(sandbox_id)["status"] == "running"
    manager.stop(sandbox_id)
    with pytest.raises(LifecycleError) as exc:
        manager.require_running(sandbox_id)
    assert exc.value.status_code == 409


def test_update_fields_and_validation(manager):
    manager.create({"name": "first"})
    second = manager.create({"name": "second"})
    updated = manager.update(
        "first",
        {
            "name": "renamed",
            "url": "https://new.example.com",
            "locale": "zh-CN",
            "timezone": "",
            "http_proxy": "http://proxy:8080",
            "https_proxy": "",
            "no_proxy": "",
        },
    )
    assert updated["name"] == "renamed"
    assert updated["url"] == "https://new.example.com"
    assert updated["locale"] == "zh-CN"
    assert updated["timezone"] is None
    assert updated["http_proxy"] == "http://proxy:8080"
    assert updated["https_proxy"] is None
    assert updated["no_proxy"] is None

    unchanged = manager.update("renamed", {"name": "  "})
    assert unchanged["name"] == "renamed"
    no_fields = manager.update("renamed", {})
    assert no_fields["name"] == "renamed"

    with pytest.raises(LifecycleError) as exc:
        manager.update("renamed", {"name": "SECOND"})
    assert exc.value.status_code == 409
    with pytest.raises(LifecycleError) as exc:
        manager.update("renamed", {"name": "bad name"})
    assert exc.value.status_code == 400
    # Updating a sandbox to its own current name is allowed.
    assert manager.update("renamed", {"name": "Renamed"})["name"] == "Renamed"
    assert manager.update(second["id"], {"name": "second"})["name"] == "second"


def test_reconcile_updates_and_cleans_containers(settings, manager):
    running = manager.store.add(
        {
            "id": "sb_running",
            "name": "running",
            "status": "running",
            "created_at": "2026-01-01T00:00:00Z",
            "updated_at": "2026-01-01T00:00:00Z",
            "last_active_at": "2026-01-01T00:00:00Z",
        }
    )
    missing = manager.store.add(
        {
            "id": "sb_missing",
            "name": "missing",
            "status": "running",
            "created_at": "2026-01-01T00:00:01Z",
            "updated_at": "2026-01-01T00:00:01Z",
            "last_active_at": "2026-01-01T00:00:01Z",
        }
    )
    starting = manager.store.add(
        {
            "id": "sb_starting",
            "name": "starting",
            "status": "starting",
            "created_at": "2026-01-01T00:00:02Z",
            "updated_at": "2026-01-01T00:00:02Z",
            "last_active_at": "2026-01-01T00:00:02Z",
        }
    )
    errored = manager.store.add(
        {
            "id": "sb_errored",
            "name": "errored",
            "status": "running",
            "created_at": "2026-01-01T00:00:03Z",
            "updated_at": "2026-01-01T00:00:03Z",
            "last_active_at": "2026-01-01T00:00:03Z",
        }
    )
    stopped_leftover = manager.store.add(
        {
            "id": "sb_leftover",
            "name": "leftover",
            "status": "stopped",
            "created_at": "2026-01-01T00:00:04Z",
            "updated_at": "2026-01-01T00:00:04Z",
            "last_active_at": "2026-01-01T00:00:04Z",
        }
    )

    running_container = FakeContainer("runtime-running", sandbox_id="sb_running", status="running", ip="172.18.0.10")
    errored_container = FakeContainer("runtime-errored", sandbox_id="sb_errored", status="exited")
    leftover_container = FakeContainer("runtime-leftover", sandbox_id="sb_leftover", status="exited")
    orphan_container = FakeContainer("runtime-orphan", sandbox_id="sb_orphan")
    manager.runtime.containers.update(
        {
            "sb_running": running_container,
            "sb_errored": errored_container,
            "sb_leftover": leftover_container,
        }
    )
    manager.runtime.orphans.append(("sb_orphan", orphan_container))

    manager.reconcile()

    assert manager.store.get_by_id("sb_running")["status"] == "running"
    assert manager.store.get_by_id("sb_running")["host"] == "172.18.0.10"
    assert manager.store.get_by_id("sb_running")["container_id"] == "runtime-running"
    assert manager.store.get_by_id("sb_missing")["status"] == "stopped"
    assert "no longer present" in manager.store.get_by_id("sb_missing")["error"]
    assert manager.store.get_by_id("sb_starting")["status"] == "stopped"
    assert "no longer present" in manager.store.get_by_id("sb_starting")["error"]
    assert manager.store.get_by_id("sb_errored")["status"] == "error"
    assert "runtime container is exited" in manager.store.get_by_id("sb_errored")["error"]
    assert manager.runtime.find_container("sb_leftover") is None
    assert "runtime-leftover" in manager.runtime.removed
    assert "runtime-orphan" in manager.runtime.removed
    assert running["id"] == "sb_running"
    assert missing["id"] == "sb_missing"
    assert starting["id"] == "sb_starting"
    assert stopped_leftover["id"] == "sb_leftover"


def test_reconcile_preserves_error_for_errored_stopped_container(manager):
    manager.store.add(
        {
            "id": "sb_error",
            "name": "error",
            "status": "error",
            "error": "original failure",
            "created_at": "2026-01-01T00:00:00Z",
            "updated_at": "2026-01-01T00:00:00Z",
            "last_active_at": "2026-01-01T00:00:00Z",
        }
    )
    container = FakeContainer("runtime-error", sandbox_id="sb_error", status="exited")
    manager.runtime.containers["sb_error"] = container
    manager.reconcile()
    record = manager.store.get_by_id("sb_error")
    assert record["status"] == "error"
    assert record["error"] == "original failure"


def test_logs_clamps_tail_and_handles_missing_container(manager):
    created = manager.create({"name": "log-box"})
    assert manager.logs(created["id"], tail=5) == "runtime logs"
    assert manager.runtime.logs_tail == 5
    manager.logs(created["id"], tail=999999)
    assert manager.runtime.logs_tail == 2000
    manager.stop(created["id"])
    assert manager.logs(created["id"]) == ""


def test_browser_info_collects_version_and_pages(manager, monkeypatch: pytest.MonkeyPatch):
    created = manager.create({"name": "info-box"})

    class Response:
        def __init__(self, data):
            self._data = data

        def raise_for_status(self):
            return None

        def json(self):
            return self._data

    class FakeClient:
        def __init__(self, responses):
            self.responses = responses
            self.urls = []

        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

        def get(self, url):
            self.urls.append(url)
            value = self.responses[url]
            if isinstance(value, Exception):
                raise value
            return Response(value)

    host = created["host"]
    port = created["cdp_port"]
    responses = {
        f"http://{host}:{port}/json/version": {"Browser": "Chrome/120", "Protocol-Version": "1.3"},
        f"http://{host}:{port}/json/list": [
            {"id": "p1", "title": "First", "url": "https://one.example", "type": "page"},
            {"id": "w1", "title": "Worker", "url": "https://worker.example", "type": "service_worker"},
            {"id": "p2", "title": "Second", "url": "https://two.example", "type": "page"},
            "ignored",
        ],
    }
    monkeypatch.setattr(manager_module.httpx, "Client", lambda **kwargs: FakeClient(responses))
    result = manager.browser_info(created["id"])
    assert result["sandbox_id"] == created["id"]
    assert result["browser_version"] == "Chrome/120"
    assert result["protocol_version"] == "1.3"
    assert [page["id"] for page in result["pages"]] == ["p1", "p2"]
    assert result["active_page"]["id"] == "p1"
    assert "error" not in result

    responses[f"http://{host}:{port}/json/version"] = RuntimeError("version down")
    responses[f"http://{host}:{port}/json/list"] = RuntimeError("list down")
    broken = manager.browser_info(created["id"])
    assert broken["browser_version"] is None
    assert "version down" in broken["error"]
    assert broken["pages"] == []


def test_file_operations_and_path_safety(manager, tmp_path: Path):
    created = manager.create({"name": "files-box"})
    sandbox_id = created["id"]
    workspace = manager.settings.sandbox_workspace_dir(sandbox_id)

    listed = manager.list_files(sandbox_id)
    names = [entry["name"] for entry in listed]
    assert names == ["downloads", "uploads"]
    assert listed[0]["is_dir"] is True

    written = manager.write_file(sandbox_id, "uploads/nested/hello.txt", b"hello")
    assert written == {"path": "uploads/nested/hello.txt", "size": 5}
    assert (workspace / "uploads" / "nested" / "hello.txt").read_bytes() == b"hello"

    root_listing = manager.list_files(sandbox_id, "uploads")
    assert [entry["name"] for entry in root_listing] == ["nested"]
    nested_listing = manager.list_files(sandbox_id, "uploads/nested")
    assert nested_listing[0]["path"] == "uploads/nested/hello.txt"
    assert nested_listing[0]["size"] == 5

    target, _ = manager.file_path(sandbox_id, "uploads/nested/hello.txt")
    assert target.read_bytes() == b"hello"
    manager.delete_file(sandbox_id, "uploads/nested")
    assert not (workspace / "uploads" / "nested").exists()

    with pytest.raises(LifecycleError) as exc:
        manager.write_file(sandbox_id, "", b"x")
    assert exc.value.status_code == 400
    with pytest.raises(LifecycleError) as exc:
        manager.write_file(sandbox_id, "uploads/", b"x")
    assert exc.value.status_code == 400
    with pytest.raises(LifecycleError) as exc:
        manager.write_file(sandbox_id, "uploads", b"x")
    assert exc.value.status_code == 400
    with pytest.raises(LifecycleError) as exc:
        manager.file_path(sandbox_id, "missing.txt")
    assert exc.value.status_code == 404
    with pytest.raises(LifecycleError) as exc:
        manager.file_path(sandbox_id, "uploads")
    assert exc.value.status_code == 400
    with pytest.raises(LifecycleError) as exc:
        manager.delete_file(sandbox_id, "")
    assert exc.value.status_code == 400
    with pytest.raises(LifecycleError) as exc:
        manager.delete_file(sandbox_id, "nope")
    assert exc.value.status_code == 404

    outside = tmp_path / "outside"
    outside.mkdir()
    (outside / "secret.txt").write_text("secret")
    (workspace / "link").symlink_to(outside, target_is_directory=True)
    for action in (
        lambda: manager.write_file(sandbox_id, "link/new.txt", b"x"),
        lambda: manager.file_path(sandbox_id, "link/secret.txt"),
        lambda: manager.list_files(sandbox_id, "link"),
        lambda: manager.delete_file(sandbox_id, "link/secret.txt"),
    ):
        with pytest.raises(LifecycleError) as exc:
            action()
        assert exc.value.status_code == 400
    assert not (outside / "new.txt").exists()
    assert (outside / "secret.txt").read_text() == "secret"

    for traversal in ("../escape.txt", "uploads/../../escape.txt", "/../../escape.txt"):
        with pytest.raises(LifecycleError) as exc:
            manager.write_file(sandbox_id, traversal, b"x")
        assert exc.value.status_code == 400
    # Absolute paths are interpreted relative to the workspace, never the host root.
    written_abs = manager.write_file(sandbox_id, "/uploads/abs.txt", b"abs")
    assert written_abs["path"] == "uploads/abs.txt"
