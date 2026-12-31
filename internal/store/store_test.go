package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testRecord(id, name, createdAt string) Sandbox {
	return Sandbox{
		ID: id, Name: name, Status: "stopped",
		CreatedAt: createdAt, UpdatedAt: createdAt, LastActiveAt: createdAt,
	}
}

func TestLoadWithoutStateFileIsEmpty(t *testing.T) {
	s := New(t.TempDir())
	s.Load()
	if len(s.All()) != 0 {
		t.Fatal("expected empty store")
	}
}

func TestAddUpdateDeleteAndPersistence(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	s.Load()
	first, err := s.Add(testRecord("sb_1", "First", "2026-01-01T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != "sb_1" {
		t.Fatal(first.ID)
	}
	if _, err := s.Add(testRecord("sb_2", "Second", "2026-01-02T00:00:00Z")); err != nil {
		t.Fatal(err)
	}
	all := s.All()
	if len(all) != 2 || all[0].ID != "sb_1" || all[1].ID != "sb_2" {
		t.Fatalf("unexpected list: %+v", all)
	}
	oldUpdated := s.mustGetByID(t, "sb_1").UpdatedAt
	updated, err := s.Update("sb_1", map[string]interface{}{"name": "Renamed"})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "Renamed" || updated.UpdatedAt == oldUpdated {
		t.Fatalf("updated = %+v", updated)
	}
	reloaded := New(dir)
	reloaded.Load()
	if got, ok := reloaded.Get("first"); ok {
		t.Fatalf("old name should not match: %+v", got)
	}
	if got, ok := reloaded.Get("renamed"); !ok || got.ID != "sb_1" {
		t.Fatalf("renamed lookup: %+v %v", got, ok)
	}
	if got, ok := reloaded.Get("second"); !ok || got.ID != "sb_2" {
		t.Fatalf("second lookup: %+v %v", got, ok)
	}
	if err := reloaded.Delete("sb_1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := reloaded.GetByID("sb_1"); ok {
		t.Fatal("sb_1 should be deleted")
	}
	data, err := os.ReadFile(filepath.Join(dir, "sandboxes.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Sandboxes map[string]json.RawMessage `json:"sandboxes"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed.Sandboxes["sb_2"]; !ok || len(parsed.Sandboxes) != 1 {
		t.Fatalf("persisted keys: %v", parsed.Sandboxes)
	}
}

func (s *Store) mustGetByID(t *testing.T, id string) Sandbox {
	t.Helper()
	item, ok := s.GetByID(id)
	if !ok {
		t.Fatalf("missing %s", id)
	}
	return item
}

func TestUpdateMissingReturnsError(t *testing.T) {
	s := New(t.TempDir())
	s.Load()
	if _, err := s.Update("missing", map[string]interface{}{"name": "x"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestGetReturnsCopies(t *testing.T) {
	s := New(t.TempDir())
	locale := "en-US"
	record := testRecord("sb_1", "Demo", "2026-01-01T00:00:00Z")
	record.Locale = &locale
	if _, err := s.Add(record); err != nil {
		t.Fatal(err)
	}
	fetched, _ := s.Get("sb_1")
	fetched.Name = "Mutated"
	*fetched.Locale = "fr-FR"
	check, _ := s.Get("sb_1")
	if check.Name != "Demo" || check.Locale == nil || *check.Locale != "en-US" {
		t.Fatalf("store was mutated: %+v", check)
	}
	listed := s.All()[0]
	listed.Name = "Changed"
	if got, _ := s.Get("sb_1"); got.Name != "Demo" {
		t.Fatalf("store list mutated: %+v", got)
	}
}

func TestLookupCaseInsensitiveNameAndExactID(t *testing.T) {
	s := New(t.TempDir())
	if _, err := s.Add(testRecord("sb_1", "My-Box", "2026-01-01T00:00:00Z")); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.Get("my-box"); !ok || got.ID != "sb_1" {
		t.Fatalf("name lookup: %+v %v", got, ok)
	}
	if _, ok := s.Get("SB_1"); ok {
		t.Fatal("ID lookup should be exact")
	}
	if got, ok := s.GetByID("sb_1"); !ok || got.Name != "My-Box" {
		t.Fatalf("id lookup: %+v %v", got, ok)
	}
	if _, ok := s.Get("unknown"); ok {
		t.Fatal("unknown ref should not exist")
	}
	if _, ok := s.GetByID("unknown"); ok {
		t.Fatal("unknown id should not exist")
	}
}

func TestNameInUseAndExclusion(t *testing.T) {
	s := New(t.TempDir())
	if _, err := s.Add(testRecord("sb_1", "Demo", "2026-01-01T00:00:00Z")); err != nil {
		t.Fatal(err)
	}
	if !s.NameInUse("demo", "") || !s.NameInUse("DEMO", "") {
		t.Fatal("name should be in use")
	}
	if s.NameInUse("demo", "sb_1") {
		t.Fatal("excluded id should not conflict")
	}
	if s.NameInUse("other", "") {
		t.Fatal("unexpected conflict")
	}
}

func TestLoadHandlesCorruptOrInvalidState(t *testing.T) {
	cases := []struct {
		content  string
		expected map[string]string
		backup   bool
	}{
		{"{not json", map[string]string{}, true},
		{"[]", map[string]string{}, false},
		{`{"sandboxes":"bad"}`, map[string]string{}, false},
		{`{"sandboxes":{"sb_1":{"id":"sb_1","name":"ok"},"sb_2":{"name":"no id"},"sb_3":"bad"}}`, map[string]string{"sb_1": "ok"}, false},
	}
	for _, tc := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "sandboxes.json"), []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		s := New(dir)
		s.Load()
		loaded := map[string]string{}
		for _, item := range s.All() {
			loaded[item.ID] = item.Name
		}
		if len(loaded) != len(tc.expected) {
			t.Fatalf("content %q: loaded %v, want %v", tc.content, loaded, tc.expected)
		}
		for id, name := range tc.expected {
			if loaded[id] != name {
				t.Fatalf("content %q: loaded %v, want %v", tc.content, loaded, tc.expected)
			}
		}
		if tc.backup {
			matches, _ := filepath.Glob(filepath.Join(dir, "sandboxes.corrupt-*.json"))
			if len(matches) != 1 {
				t.Fatalf("expected one backup, got %v", matches)
			}
		}
	}
}

func TestSaveIsAtomicAndLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	if _, err := s.Add(testRecord("sb_1", "Demo", "2026-01-01T00:00:00Z")); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".sandboxes-") {
			t.Fatalf("leftover temp file: %s", entry.Name())
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "sandboxes.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Version != 1 {
		t.Fatalf("version = %d", parsed.Version)
	}
}

func TestEnsureDirsAndDeleteFiles(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	paths, err := s.EnsureDirs("sb_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 5 {
		t.Fatalf("paths = %v", paths)
	}
	for _, path := range paths {
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			t.Fatalf("missing dir %s: %v", path, err)
		}
	}
	if err := os.WriteFile(filepath.Join(paths["uploads"], "hello.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.DeleteFiles("sb_1")
	if _, err := os.Stat(paths["base"]); !os.IsNotExist(err) {
		t.Fatalf("expected base removed, got %v", err)
	}
	s.DeleteFiles("sb_1")
}

func TestUTCNowFormatIsISOZ(t *testing.T) {
	value := UTCNow()
	if !strings.HasSuffix(value, "Z") || !strings.Contains(value, "T") {
		t.Fatalf("timestamp = %q", value)
	}
}
