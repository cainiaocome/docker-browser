from __future__ import annotations

import json

import pytest

from app.store import SandboxStore, utcnow


def record(sandbox_id: str, name: str, created_at: str = "2026-01-01T00:00:00Z") -> dict:
    return {
        "id": sandbox_id,
        "name": name,
        "status": "stopped",
        "created_at": created_at,
        "updated_at": created_at,
        "last_active_at": created_at,
    }


def test_load_without_state_file_is_empty(settings):
    store = SandboxStore(settings)
    store.load()
    assert store.all() == []


def test_add_update_delete_and_persistence(settings):
    store = SandboxStore(settings)
    store.load()
    first = store.add(record("sb_1", "First", "2026-01-01T00:00:00Z"))
    store.add(record("sb_2", "Second", "2026-01-02T00:00:00Z"))
    assert first["id"] == "sb_1"
    assert [item["id"] for item in store.all()] == ["sb_1", "sb_2"]

    old_updated = store.get_by_id("sb_1")["updated_at"]
    updated = store.update("sb_1", name="Renamed")
    assert updated["name"] == "Renamed"
    assert updated["updated_at"] != old_updated

    reloaded = SandboxStore(settings)
    reloaded.load()
    assert reloaded.get_by_id("sb_1")["name"] == "Renamed"
    assert reloaded.get("first") is None  # old name no longer matches
    assert reloaded.get("renamed")["id"] == "sb_1"
    assert reloaded.get("second")["id"] == "sb_2"

    reloaded.delete("sb_1")
    assert reloaded.get_by_id("sb_1") is None
    assert json.loads(settings.state_file.read_text("utf-8"))["sandboxes"].keys() == {"sb_2"}


def test_update_missing_raises_key_error(settings):
    store = SandboxStore(settings)
    store.load()
    with pytest.raises(KeyError):
        store.update("missing", name="x")


def test_get_returns_copies(settings):
    store = SandboxStore(settings)
    store.add(record("sb_1", "Demo"))
    fetched = store.get("sb_1")
    fetched["name"] = "Mutated"
    fetched["extra"] = True
    assert store.get("sb_1")["name"] == "Demo"
    assert "extra" not in store.get("sb_1")
    listed = store.all()[0]
    listed["name"] = "Changed"
    assert store.all()[0]["name"] == "Demo"


def test_lookup_is_case_insensitive_by_name_and_id_exact(settings):
    store = SandboxStore(settings)
    store.add(record("sb_1", "My-Box"))
    assert store.get("my-box")["id"] == "sb_1"
    assert store.get("SB_1") is None
    assert store.get_by_id("sb_1")["name"] == "My-Box"
    assert store.get("unknown") is None
    assert store.get_by_id("unknown") is None


def test_name_in_use_and_exclusions(settings):
    store = SandboxStore(settings)
    store.add(record("sb_1", "Demo"))
    assert store.name_in_use("demo") is True
    assert store.name_in_use("DEMO") is True
    assert store.name_in_use("demo", exclude_id="sb_1") is False
    assert store.name_in_use("other") is False


@pytest.mark.parametrize(
    "content, expected",
    [
        ("{not json", {}),
        ("[]", {}),
        ('{"sandboxes":"bad"}', {}),
        ('{"sandboxes":{"sb_1":{"id":"sb_1","name":"ok"},"sb_2":{"name":"no id"},"sb_3":"bad"}}', {"sb_1": "ok"}),
    ],
)
def test_load_handles_corrupt_or_invalid_state(settings, content: str, expected: dict):
    settings.data_dir.mkdir(parents=True, exist_ok=True)
    settings.state_file.write_text(content, "utf-8")
    store = SandboxStore(settings)
    store.load()
    loaded = {item["id"]: item["name"] for item in store.all()}
    assert loaded == expected
    if content == "{not json":
        backups = list(settings.data_dir.glob("sandboxes.corrupt-*.json"))
        assert len(backups) == 1


def test_save_is_atomic_and_leaves_no_temp_files(settings):
    store = SandboxStore(settings)
    store.add(record("sb_1", "Demo"))
    leftovers = [p for p in settings.data_dir.iterdir() if p.name.startswith(".sandboxes-")]
    assert leftovers == []
    assert json.loads(settings.state_file.read_text("utf-8"))["version"] == 1


def test_ensure_dirs_and_delete_files(settings):
    store = SandboxStore(settings)
    paths = store.ensure_dirs("sb_1")
    assert set(paths) == {"base", "workspace", "downloads", "uploads", "profile"}
    for path in paths.values():
        assert path.is_dir()
    (paths["uploads"] / "hello.txt").write_text("hello")
    store.delete_files("sb_1")
    assert not paths["base"].exists()
    store.delete_files("sb_1")  # deleting missing files is a no-op


def test_utcnow_format_is_iso_z():
    value = utcnow()
    assert value.endswith("Z")
    assert "T" in value
