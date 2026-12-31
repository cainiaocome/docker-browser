from __future__ import annotations

from dataclasses import replace
from types import SimpleNamespace

import pytest
from docker.errors import DockerException, ImageNotFound, NotFound

from app import docker_runtime as runtime_module
from app.docker_runtime import DEFAULT_IMAGE, DockerRuntime, RuntimeErrorWithLogs
from tests.helpers import FakeContainer


class FakeImages:
    def __init__(self):
        self.get_calls = []
        self.pull_calls = []
        self.missing = False
        self.pull_error = None

    def get(self, name: str):
        self.get_calls.append(name)
        if self.missing:
            raise ImageNotFound("missing")
        return object()

    def pull(self, name: str):
        self.pull_calls.append(name)
        if self.pull_error:
            raise self.pull_error
        return object()


class FakeContainersAPI:
    def __init__(self):
        self.create_kwargs = []
        self.create_error = None
        self.created_container = None
        self.list_items = []
        self.list_error = None
        self.list_calls = []
        self.get_container = None
        self.get_error = None

    def create(self, **kwargs):
        self.create_kwargs.append(kwargs)
        if self.create_error:
            raise self.create_error
        if self.created_container is None:
            self.created_container = FakeContainer("runtime-created", sandbox_id=kwargs["labels"].get("docker-browser.sandbox.id"))
        return self.created_container

    def list(self, all: bool = True, filters=None):
        self.list_calls.append({"all": all, "filters": filters})
        if self.list_error:
            raise self.list_error
        return list(self.list_items)

    def get(self, name: str):
        if self.get_error:
            raise self.get_error
        if self.get_container is None:
            raise NotFound("missing")
        return self.get_container


class FakeDockerClient:
    def __init__(self):
        self.images = FakeImages()
        self.containers = FakeContainersAPI()
        self.ping_result = True
        self.ping_error = None

    def ping(self):
        if self.ping_error:
            raise self.ping_error
        return self.ping_result


@pytest.fixture
def runtime(settings):
    rt = DockerRuntime(settings)
    client = FakeDockerClient()
    rt._client = client
    return rt, client


def test_resolve_image_prefers_explicit_then_self_then_default(settings):
    rt = DockerRuntime(replace(settings, runtime_image="explicit/image:1"))
    assert rt.resolve_image() == "explicit/image:1"

    rt = DockerRuntime(replace(settings, runtime_image=None))
    rt._self_container = FakeContainer(image="inspected/image:2")
    assert rt.resolve_image() == "inspected/image:2"

    rt = DockerRuntime(replace(settings, runtime_image=None))
    rt._self_container = None
    assert rt.resolve_image() == DEFAULT_IMAGE


def test_resolve_network_prefers_explicit_then_self_networks(settings):
    rt = DockerRuntime(replace(settings, runtime_network="explicit-net"))
    assert rt.resolve_network() == "explicit-net"

    rt = DockerRuntime(replace(settings, runtime_network=None))
    container = FakeContainer()
    container.attrs["NetworkSettings"]["Networks"] = {
        "bridge": {"IPAddress": "172.17.0.2"},
        "custom-net": {"IPAddress": "172.20.0.2"},
    }
    rt._self_container = container
    assert rt.resolve_network() == "custom-net"

    container.attrs["NetworkSettings"]["Networks"] = {"bridge": {"IPAddress": "172.17.0.2"}}
    assert rt.resolve_network() == "bridge"

    rt._self_container = None
    assert rt.resolve_network() == "bridge"


def test_resolve_data_mount_volume_bind_and_errors(settings, tmp_path):
    rt = DockerRuntime(settings)
    rt._self_container = None
    host_mount = rt.resolve_data_mount()
    assert host_mount.mount_type == "bind"
    assert host_mount.source == str(settings.data_dir.resolve())

    container = FakeContainer()
    container.attrs["Mounts"] = [{"Type": "volume", "Name": "data-volume", "Destination": str(settings.data_dir)}]
    rt._self_container = container
    volume_mount = rt.resolve_data_mount()
    assert volume_mount.mount_type == "volume"
    assert volume_mount.source == "data-volume"

    bind_source = tmp_path / "bound-data"
    container.attrs["Mounts"] = [{"Type": "bind", "Source": str(bind_source), "Destination": str(settings.data_dir)}]
    bind_mount = rt.resolve_data_mount()
    assert bind_mount.mount_type == "bind"
    assert bind_mount.source == str(bind_source)

    container.attrs["Mounts"] = [{"Type": "volume", "Name": "other", "Destination": "/not-data"}]
    with pytest.raises(RuntimeErrorWithLogs, match="not mounted"):
        rt.resolve_data_mount()


def test_available_reports_status_and_error(runtime):
    rt, client = runtime
    assert rt.available() == (True, None)
    client.ping_error = RuntimeError("daemon down")
    ok, error = rt.available()
    assert ok is False
    assert "daemon down" in error


def test_ensure_image_pulls_missing_and_handles_pull_failure(runtime):
    rt, client = runtime
    rt.ensure_image("example/image:1")
    assert client.images.get_calls == ["example/image:1"]
    assert client.images.pull_calls == []

    client.images.missing = True
    rt.ensure_image("example/image:1")
    assert client.images.pull_calls == ["example/image:1"]

    client.images.pull_error = DockerException("registry down")
    with pytest.raises(RuntimeErrorWithLogs, match="Unable to pull runtime image"):
        rt.ensure_image("example/image:2")


def test_find_and_list_managed_containers(runtime):
    rt, client = runtime
    container = FakeContainer("runtime-1", sandbox_id="sb_1")
    client.containers.list_items = [container]
    found = rt.find_container("sb_1")
    assert found is container
    assert client.containers.list_calls[-1] == {
        "all": True,
        "filters": {
            "label": [
                "docker-browser.managed=true",
                "docker-browser.sandbox.id=sb_1",
            ]
        },
    }

    container2 = FakeContainer("runtime-2")
    container2.labels = {"docker-browser.managed": "true"}
    client.containers.list_items = [container, container2]
    items = rt.list_managed_sandbox_ids()
    assert [(sid, c.id) for sid, c in items] == [("sb_1", "runtime-1")]

    client.containers.list_error = DockerException("list error")
    assert rt.find_container("sb_1") is None
    assert rt.list_managed_sandbox_ids() == []


def test_get_container_and_remove_container(runtime):
    rt, client = runtime
    container = FakeContainer("runtime-1", status="running")
    client.containers.get_container = container
    assert rt.get_container("runtime-1") is container
    assert rt.get_container(None) is None
    client.containers.get_error = NotFound("nope")
    assert rt.get_container("runtime-1") is None

    container.status = "running"
    rt.remove_container(container, timeout=3)
    assert container.stop_calls == [3]
    assert container.remove_calls == [True]

    stopped = FakeContainer("runtime-2", status="exited")
    rt.remove_container(stopped)
    assert stopped.stop_calls == []
    assert stopped.remove_calls == [True]

    rt.remove_container(None)


def test_remove_container_swallows_stop_and_remove_errors(runtime):
    rt, _ = runtime

    class ErrorContainer(FakeContainer):
        def reload(self):
            raise RuntimeError("huh")

        def stop(self, timeout=None):
            raise RuntimeError("stop failed")

        def remove(self, force=False):
            raise RuntimeError("remove failed")

    container = ErrorContainer()
    rt.remove_container(container)


def test_create_runtime_container_builds_expected_configuration(settings, runtime):
    rt, client = runtime
    sandbox = {
        "id": "sb_1234",
        "url": "https://example.org",
        "width": 1280,
        "height": 720,
        "locale": "zh-CN",
        "timezone": "Asia/Shanghai",
        "http_proxy": "http://proxy:8080",
        "https_proxy": "http://proxy:8443",
        "no_proxy": "localhost,.internal",
    }
    paths = {"base": settings.data_dir / "sandboxes" / "sb_1234"}
    container = rt.create_runtime_container(sandbox, workspace_paths=paths)
    assert container.started is True
    kwargs = client.containers.create_kwargs[-1]
    assert kwargs["image"] == settings.runtime_image
    assert kwargs["command"] == ["runtime"]
    assert kwargs["name"] == "docker-browser-sb-sb_1234"
    assert kwargs["network"] == settings.runtime_network
    assert kwargs["labels"] == {
        "docker-browser.managed": "true",
        "docker-browser.sandbox.id": "sb_1234",
    }
    assert kwargs["detach"] is True
    assert kwargs["shm_size"] == 1024 * 1024 * 1024
    assert len(kwargs["mounts"]) == 1
    mount = kwargs["mounts"][0]
    assert mount["Target"] == str(settings.data_dir)
    assert mount["Source"] == str(settings.data_dir.resolve())
    assert mount["Type"] == "bind"
    env = kwargs["environment"]
    assert env["BROWSER_ROLE"] == "runtime"
    assert env["BROWSER_SANDBOX_ID"] == "sb_1234"
    assert env["BROWSER_SANDBOX_DIR"] == str(paths["base"])
    assert env["BROWSER_DEFAULT_URL"] == "https://example.org"
    assert env["BROWSER_WINDOW_WIDTH"] == "1280"
    assert env["BROWSER_WINDOW_HEIGHT"] == "720"
    assert env["BROWSER_LOCALE"] == "zh-CN"
    assert env["BROWSER_DISPLAY"] == settings.display
    assert env["BROWSER_DARK_MODE"] == "true"
    assert env["TZ"] == "Asia/Shanghai"
    assert env["HTTP_PROXY"] == env["http_proxy"] == "http://proxy:8080"
    assert env["HTTPS_PROXY"] == env["https_proxy"] == "http://proxy:8443"
    assert env["NO_PROXY"] == env["no_proxy"] == "localhost,.internal"
    assert "BROWSER_GPU" not in env
    assert client.images.get_calls[-1] == settings.runtime_image
    assert client.containers.list_calls  # stale container cleanup happened first


def test_create_runtime_container_defaults_gpu_and_proxy_no_proxy(settings, runtime):
    rt, client = runtime
    rt._self_container = None
    sandbox = {"id": "sb_1", "url": "", "width": 1440, "height": 900}
    paths = {"base": settings.data_dir / "sandboxes" / "sb_1"}
    rt.create_runtime_container(sandbox, workspace_paths=paths)
    env = client.containers.create_kwargs[-1]["environment"]
    assert env["BROWSER_DEFAULT_URL"] == settings.default_url
    assert env["BROWSER_LOCALE"] == settings.default_locale
    assert "TZ" not in env
    assert "HTTP_PROXY" not in env
    assert "NO_PROXY" not in env

    rt_gpu = DockerRuntime(replace(settings, runtime_gpu=True))
    rt_gpu._client = FakeDockerClient()
    rt_gpu._self_container = None
    sandbox2 = {
        "id": "sb_2",
        "url": "https://example.org",
        "width": 800,
        "height": 600,
        "http_proxy": "http://proxy:8080",
    }
    rt_gpu.create_runtime_container(sandbox2, workspace_paths={"base": "/data/sb_2"})
    env2 = rt_gpu._client.containers.create_kwargs[-1]["environment"]
    assert env2["BROWSER_GPU"] == "true"
    assert env2["BROWSER_DARK_MODE"] == "true"
    assert env2["HTTP_PROXY"] == "http://proxy:8080"
    assert env2["NO_PROXY"] == "localhost,127.0.0.1"

    rt_light = DockerRuntime(replace(settings, dark_mode=False))
    rt_light._client = FakeDockerClient()
    rt_light._self_container = None
    rt_light.create_runtime_container(sandbox, workspace_paths=paths)
    env3 = rt_light._client.containers.create_kwargs[-1]["environment"]
    assert env3["BROWSER_DARK_MODE"] == "false"


def test_create_runtime_container_failure_cleans_up(settings, runtime):
    rt, client = runtime
    client.containers.create_error = DockerException("cannot create")
    old = FakeContainer("old-runtime", sandbox_id="sb_1")
    client.containers.created_container = None
    # list() is used by remove_sandbox_container(); return the stale container.
    client.containers.list_items = [old]
    with pytest.raises(RuntimeErrorWithLogs, match="Unable to create runtime container"):
        rt.create_runtime_container(
            {"id": "sb_1", "url": "about:blank", "width": 800, "height": 600},
            workspace_paths={"base": settings.data_dir / "sb_1"},
        )
    assert old.removed is True


def test_container_host_preferred_and_fallback():
    rt = DockerRuntime.__new__(DockerRuntime)
    container = FakeContainer()
    container.attrs["NetworkSettings"]["Networks"] = {
        "test-net": {"IPAddress": "172.18.0.5"},
        "other-net": {"IPAddress": "172.19.0.5"},
    }
    assert rt.container_host(container, "test-net") == "172.18.0.5"
    assert rt.container_host(container, "other-net") == "172.19.0.5"
    assert rt.container_host(container, "missing-net") == "172.18.0.5"
    container.attrs["NetworkSettings"]["Networks"] = {}
    container.attrs["NetworkSettings"]["IPAddress"] = "172.17.0.9"
    assert rt.container_host(container) == "172.17.0.9"
    container.attrs["NetworkSettings"]["IPAddress"] = ""
    assert rt.container_host(container) == ""


def test_wait_for_cdp_success_retry_and_timeout(runtime, monkeypatch: pytest.MonkeyPatch):
    rt, _ = runtime

    class Response:
        def __init__(self, status_code, payload=None):
            self.status_code = status_code
            self._payload = payload or {}

        def json(self):
            return self._payload

    class Client:
        def __init__(self, responses):
            self.responses = list(responses)
            self.urls = []

        def __enter__(self):
            return self

        def __exit__(self, *args):
            return False

        def get(self, url):
            self.urls.append(url)
            value = self.responses.pop(0)
            if isinstance(value, Exception):
                raise value
            return value

    responses = [RuntimeError("connection refused"), Response(503), Response(200, {"Browser": "Chrome/120"})]
    client = Client(responses)
    monkeypatch.setattr(runtime_module.httpx, "Client", lambda **kwargs: client)
    sleeps = []
    monkeypatch.setattr(runtime_module.time, "sleep", lambda seconds: sleeps.append(seconds))
    ticks = iter([0.0, 1.0, 2.0, 3.0])
    monkeypatch.setattr(runtime_module.time, "monotonic", lambda: next(ticks))
    result = rt.wait_for_cdp("172.18.0.5", 9223, 5)
    assert result == {"Browser": "Chrome/120"}
    assert sleeps == [0.4, 0.4]
    assert client.urls == ["http://172.18.0.5:9223/json/version"] * 3

    monkeypatch.setattr(runtime_module.time, "monotonic", lambda: 0.0)
    with pytest.raises(RuntimeErrorWithLogs, match="did not become ready"):
        rt.wait_for_cdp("172.18.0.5", 9223, 0)


def test_container_logs_decodes_and_handles_errors(runtime):
    rt, _ = runtime
    container = FakeContainer()
    container.logs_output = b"hello \xff"
    assert rt.container_logs(container) == "hello \ufffd"
    container.logs_output = "text logs"
    assert rt.container_logs(container) == "text logs"
    assert rt.container_logs(None) == ""
    container.logs_error = RuntimeError("logs failed")
    assert rt.container_logs(container) == ""


def test_window_screenshot_success_failure_and_cleanup(runtime):
    rt, client = runtime
    container = FakeContainer("runtime-1")
    client.containers.get_container = container
    data = rt.window_screenshot("runtime-1")
    assert data.startswith(b"\x89PNG")
    assert container.exec_calls[0]["cmd"] == ["scrot", "-o", "/tmp/docker-browser-window.png"]
    assert container.exec_calls[0]["environment"] == {"DISPLAY": ":99"}
    assert container.exec_calls[0]["demux"] is False
    assert container.exec_calls[-1]["cmd"] == ["rm", "-f", "/tmp/docker-browser-window.png"]

    container.exec_results = [SimpleNamespace(exit_code=1, output=b"scrot failed")]
    with pytest.raises(RuntimeErrorWithLogs, match="scrot failed"):
        rt.window_screenshot("runtime-1")

    container.archive_error = RuntimeError("archive failed")
    with pytest.raises(RuntimeErrorWithLogs, match="unable to read window screenshot"):
        rt.window_screenshot("runtime-1")

    client.containers.get_container = None
    with pytest.raises(RuntimeErrorWithLogs, match="runtime container not found"):
        rt.window_screenshot("missing")


def test_get_archive_missing_member_is_reported(runtime, monkeypatch: pytest.MonkeyPatch):
    rt, client = runtime
    container = FakeContainer("runtime-1")
    client.containers.get_container = container
    import io
    import tarfile

    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w"):
        pass
    container.archive = buf.getvalue()
    # An empty tar archive has no member -> runtime error with cleanup still happening.
    with pytest.raises(RuntimeErrorWithLogs, match="archive is empty"):
        rt.window_screenshot("runtime-1")
    assert container.exec_calls[-1]["cmd"][0] == "rm"
