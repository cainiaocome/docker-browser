package manager

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cainiaocome/docker-browser/src/internal/config"
	"github.com/cainiaocome/docker-browser/src/internal/dockerclient"
	"github.com/cainiaocome/docker-browser/src/internal/runtime"
	"github.com/cainiaocome/docker-browser/src/internal/store"
)

type fakeRuntime struct {
	mu sync.Mutex

	image   string
	network string
	host    string

	availableResult bool
	availableError  string

	findError   error
	listError   error
	createError error
	waitError   error
	logsValue   string
	logsTail    int

	createCalls []createCall
	waitCalls   []waitCall
	removed     []string
	containers  map[string]*runtime.Container
	orphans     map[string]*runtime.Container

	windowBytes []byte
	windowErr   error

	nextID int
}

type createCall struct {
	sandbox runtimeSandbox
	paths   map[string]string
}

type runtimeSandbox struct {
	ID      string
	URL     string
	Width   int
	Height  int
	Locale  *string
	Timeout *string
}

type waitCall struct {
	host    string
	port    int
	timeout int
}

func newFakeRuntime(settings config.Settings) *fakeRuntime {
	return &fakeRuntime{
		image:           "ghcr.io/cainiaocome/docker-browser:test",
		network:         "test-net",
		host:            "172.18.0.3",
		availableResult: true,
		containers:      map[string]*runtime.Container{},
		orphans:         map[string]*runtime.Container{},
		nextID:          1,
		windowBytes:     []byte("\x89PNG\r\n\x1a\nwindow"),
		logsValue:       "runtime logs",
	}
}

func (f *fakeRuntime) Available() (bool, string) {
	return f.availableResult, f.availableError
}

func (f *fakeRuntime) ResolveImage() string {
	if f.image != "" {
		return f.image
	}
	return runtime.DefaultImage
}

func (f *fakeRuntime) ResolveNetwork() string {
	if f.network != "" {
		return f.network
	}
	return "test-net"
}

func (f *fakeRuntime) ResolveDataMount() (runtime.DataMount, error) {
	return runtime.DataMount{MountType: "bind", Source: "/data"}, nil
}

func (f *fakeRuntime) FindContainer(sandboxID string) *runtime.Container {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.findError != nil {
		return nil
	}
	return f.containers[sandboxID]
}

func (f *fakeRuntime) ListManagedSandboxIDs() []runtime.ManagedContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listError != nil {
		return nil
	}
	result := make([]runtime.ManagedContainer, 0, len(f.containers)+len(f.orphans))
	for id, container := range f.containers {
		result = append(result, runtime.ManagedContainer{SandboxID: id, Container: container})
	}
	for id, container := range f.orphans {
		result = append(result, runtime.ManagedContainer{SandboxID: id, Container: container})
	}
	return result
}

func (f *fakeRuntime) ReloadContainer(container *runtime.Container) error {
	return nil
}

func (f *fakeRuntime) RemoveContainer(container *runtime.Container) {
	if container == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if container.ID != "" {
		f.removed = append(f.removed, container.ID)
	}
	for id, existing := range f.containers {
		if existing == container || existing.ID == container.ID {
			delete(f.containers, id)
		}
	}
	for id, existing := range f.orphans {
		if existing == container || existing.ID == container.ID {
			delete(f.orphans, id)
		}
	}
}

func (f *fakeRuntime) RemoveSandboxContainer(sandboxID string) {
	f.mu.Lock()
	delete(f.containers, sandboxID)
	f.mu.Unlock()
}

func (f *fakeRuntime) GetContainer(containerID *string) *runtime.Container {
	if containerID == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, container := range f.containers {
		if container.ID == *containerID {
			return container
		}
	}
	return nil
}

func (f *fakeRuntime) CreateRuntimeContainer(sandbox store.Sandbox, workspacePaths map[string]string) (*runtime.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls = append(f.createCalls, createCall{
		sandbox: runtimeSandbox{ID: sandbox.ID, URL: sandbox.URL, Width: sandbox.Width, Height: sandbox.Height, Locale: sandbox.Locale, Timeout: sandbox.Timezone},
		paths:   workspacePaths,
	})
	if f.createError != nil {
		return nil, f.createError
	}
	container := &runtime.Container{
		ID:     "runtime-" + strconv.Itoa(f.nextID),
		Status: "running",
		Info: dockerclient.ContainerInfo{
			ID: "runtime",
			NetworkSettings: dockerclient.NetworkSettings{Networks: map[string]dockerclient.NetworkEndpoint{
				"test-net": {IPAddress: "172.18.0.3"},
			}},
		},
	}
	f.nextID++
	f.containers[sandbox.ID] = container
	return container, nil
}

func (f *fakeRuntime) ContainerHost(container *runtime.Container, preferredNetwork string) string {
	if container == nil {
		return ""
	}
	if f.host != "" {
		return f.host
	}
	return "172.18.0.3"
}

func (f *fakeRuntime) WaitForCDP(host string, port int, timeoutSec int) (map[string]interface{}, error) {
	f.mu.Lock()
	f.waitCalls = append(f.waitCalls, waitCall{host: host, port: port, timeout: timeoutSec})
	f.mu.Unlock()
	if f.waitError != nil {
		return nil, f.waitError
	}
	return map[string]interface{}{"Browser": "Chrome/120"}, nil
}

func (f *fakeRuntime) ContainerLogs(container *runtime.Container, tail int) string {
	f.mu.Lock()
	f.logsTail = tail
	f.mu.Unlock()
	if container == nil {
		return ""
	}
	return f.logsValue
}

func (f *fakeRuntime) WindowScreenshot(containerID string) ([]byte, error) {
	if f.windowErr != nil {
		return nil, f.windowErr
	}
	return f.windowBytes, nil
}

func managerSettings(t *testing.T) config.Settings {
	t.Helper()
	t.Setenv("BROWSER_DEFAULT_URL", "https://example.com")
	t.Setenv("BROWSER_DEFAULT_WIDTH", "1920")
	t.Setenv("BROWSER_DEFAULT_HEIGHT", "1080")
	t.Setenv("BROWSER_DEFAULT_LOCALE", "en-US")
	t.Setenv("BROWSER_DEFAULT_TIMEZONE", "")
	t.Setenv("BROWSER_START_TIMEOUT_SEC", "1")
	t.Setenv("BROWSER_GPU", "false")
	t.Setenv("BROWSER_DARK_MODE", "true")
	t.Setenv("BROWSER_TICKET_SECRET", "test-secret")
	settings, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	settings.DataDir = t.TempDir()
	settings.TicketSecretIsGenerated = false
	settings.RuntimeImage = stringPtr("ghcr.io/cainiaocome/docker-browser:test")
	settings.RuntimeNetwork = stringPtr("test-net")
	settings.MaxUploadBytes = 1024
	settings.TicketTTLSec = 31536000
	settings.StartTimeoutSec = 1
	settings.ReconcileIntervalSec = 15
	return settings
}

func testManager(t *testing.T, settings config.Settings) (*Manager, *fakeRuntime) {
	t.Helper()
	holder := config.NewHolder(settings)
	fake := newFakeRuntime(settings)
	m := NewWithRuntime(holder, fake)
	m.Store.Load()
	return m, fake
}

func intPtr(v int) *int { return &v }

func TestStartupLoadsStateAndReconciles(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	_, err := m.Store.Add(store.Sandbox{
		ID: "sb_existing", Name: "existing", Status: "running",
		CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", LastActiveAt: "2026-01-01T00:00:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	fake.containers["sb_existing"] = &runtime.Container{ID: "runtime-existing", Status: "running"}
	m.Startup()
	loaded, _ := m.Store.GetByID("sb_existing")
	if loaded.Status != "running" || loaded.ContainerID == nil || *loaded.ContainerID != "runtime-existing" || loaded.Host == nil || *loaded.Host != "172.18.0.3" {
		t.Fatalf("loaded = %+v", loaded)
	}
}

func TestCreateDefaultsAndPersistence(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	result, err := m.Create(CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(result.ID, "sb_") || result.Name != "sandbox-"+strings.TrimPrefix(result.ID, "sb_") {
		t.Fatalf("result = %+v", result)
	}
	if result.Status != "running" || result.URL != settings.DefaultURL || result.Width != settings.DefaultWidth || result.Height != settings.DefaultHeight {
		t.Fatalf("result = %+v", result)
	}
	if result.Locale == nil || *result.Locale != settings.DefaultLocale || result.Timezone != nil || result.HTTPProxy != nil {
		t.Fatalf("result = %+v", result)
	}
	if result.ContainerID == nil || *result.ContainerID != "runtime-1" || result.Host == nil || *result.Host == "" {
		t.Fatalf("result = %+v", result)
	}
	if len(fake.waitCalls) != 1 || fake.waitCalls[0].port != settings.CDPPort || fake.waitCalls[0].timeout != settings.StartTimeoutSec {
		t.Fatalf("wait calls = %+v", fake.waitCalls)
	}
	if info, err := os.Stat(filepath.Join(settings.SandboxWorkspaceDir(result.ID), "uploads")); err != nil || !info.IsDir() {
		t.Fatalf("uploads dir missing: %v", err)
	}
	reloaded := NewWithRuntime(config.NewHolder(settings), fake)
	reloaded.Store.Load()
	record, ok := reloaded.Store.GetByID(result.ID)
	if !ok || record.Name != result.Name {
		t.Fatalf("reloaded = %+v", record)
	}
}

func TestCreateWithExplicitFields(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	result, err := m.Create(CreateOptions{
		Name: stringPtr(" Demo_Box.1 "), URL: stringPtr("https://example.org"),
		Width: intPtr(1280), Height: intPtr(720), Locale: stringPtr("zh-CN"),
		Timezone: stringPtr("Asia/Shanghai"), HTTPProxy: stringPtr("http://proxy:8080"),
		HTTPSProxy: stringPtr("http://proxy:8443"), NoProxy: stringPtr("localhost,.internal"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Name != "Demo_Box.1" || result.URL != "https://example.org" || result.Width != 1280 || result.Height != 720 {
		t.Fatalf("result = %+v", result)
	}
	if result.Locale == nil || *result.Locale != "zh-CN" || result.Timezone == nil || *result.Timezone != "Asia/Shanghai" ||
		result.HTTPProxy == nil || *result.HTTPProxy != "http://proxy:8080" ||
		result.HTTPSProxy == nil || *result.HTTPSProxy != "http://proxy:8443" || result.NoProxy == nil || *result.NoProxy != "localhost,.internal" {
		t.Fatalf("result = %+v", result)
	}
	if len(fake.createCalls) != 1 || fake.createCalls[0].sandbox.ID != result.ID || fake.createCalls[0].sandbox.URL != "https://example.org" {
		t.Fatalf("create calls = %+v", fake.createCalls)
	}
}

func TestCreateRejectsInvalidNames(t *testing.T) {
	settings := managerSettings(t)
	m, _ := testManager(t, settings)
	for _, badName := range []string{"bad name", "-leading", ".dot", strings.Repeat("a", 64), "slash/name"} {
		_, err := m.Create(CreateOptions{Name: stringPtr(badName)})
		var lifecycle *LifecycleError
		if !errors.As(err, &lifecycle) || lifecycle.StatusCode != 400 {
			t.Errorf("name %q: expected 400, got %v", badName, err)
		}
		if len(m.Store.All()) != 0 {
			t.Errorf("name %q left records behind", badName)
		}
	}
}

func TestCreateRejectsDuplicateNameCaseInsensitively(t *testing.T) {
	settings := managerSettings(t)
	m, _ := testManager(t, settings)
	if _, err := m.Create(CreateOptions{Name: stringPtr("Unique")}); err != nil {
		t.Fatal(err)
	}
	_, err := m.Create(CreateOptions{Name: stringPtr("unique")})
	var lifecycle *LifecycleError
	if !errors.As(err, &lifecycle) || lifecycle.StatusCode != 409 {
		t.Fatalf("expected 409, got %v", err)
	}
	if len(m.Store.All()) != 1 {
		t.Fatal("expected one sandbox")
	}
}

func TestCreateBlankNameGeneratesDefault(t *testing.T) {
	settings := managerSettings(t)
	m, _ := testManager(t, settings)
	result, err := m.Create(CreateOptions{Name: stringPtr("   ")})
	if err != nil {
		t.Fatal(err)
	}
	if result.Name != "sandbox-"+strings.TrimPrefix(result.ID, "sb_") {
		t.Fatalf("name = %q", result.Name)
	}
}

func TestCreateStartupFailureMarksErrorAndCleansUp(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	fake.waitError = &runtime.ErrorWithLogs{Message: "CDP did not start"}
	_, err := m.Create(CreateOptions{Name: stringPtr("broken")})
	var lifecycle *LifecycleError
	if !errors.As(err, &lifecycle) || lifecycle.StatusCode != 502 || !strings.Contains(lifecycle.Message, "CDP did not start") {
		t.Fatalf("expected 502, got %v", err)
	}
	record, ok := m.Store.Get("broken")
	if !ok || record.Status != "error" || record.ContainerID != nil || record.Host != nil || record.Error == nil || !strings.Contains(*record.Error, "CDP did not start") {
		t.Fatalf("record = %+v", record)
	}
	if len(fake.containers) != 0 || len(fake.removed) == 0 {
		t.Fatalf("runtime cleanup failed: containers=%v removed=%v", fake.containers, fake.removed)
	}
}

func TestCreateContainerFailureMarksError(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	fake.createError = &runtime.ErrorWithLogs{Message: "docker unavailable"}
	_, err := m.Create(CreateOptions{Name: stringPtr("broken2")})
	var lifecycle *LifecycleError
	if !errors.As(err, &lifecycle) || lifecycle.StatusCode != 502 {
		t.Fatalf("expected 502, got %v", err)
	}
	record, _ := m.Store.Get("broken2")
	if record.Status != "error" || record.Error == nil || !strings.Contains(*record.Error, "docker unavailable") {
		t.Fatalf("record = %+v", record)
	}
}

func TestStartStopRestartAndDeleteLifecycle(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	created, err := m.Create(CreateOptions{Name: stringPtr("lifecycle")})
	if err != nil {
		t.Fatal(err)
	}
	workspace := settings.SandboxWorkspaceDir(created.ID)
	if err := os.WriteFile(filepath.Join(workspace, "uploads", "keep.txt"), []byte("persisted"), 0o600); err != nil {
		t.Fatal(err)
	}
	stopped, err := m.Stop("lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	if stopped.Status != "stopped" || stopped.ContainerID != nil || stopped.Host != nil || fake.FindContainer(created.ID) != nil {
		t.Fatalf("stopped = %+v", stopped)
	}
	if data, _ := os.ReadFile(filepath.Join(workspace, "uploads", "keep.txt")); string(data) != "persisted" {
		t.Fatal("workspace not preserved on stop")
	}
	started, err := m.Start(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if started.Status != "running" || started.ContainerID == nil || created.ContainerID == nil || *started.ContainerID == *created.ContainerID {
		t.Fatalf("started = %+v", started)
	}
	createCount := len(fake.createCalls)
	again, err := m.Start(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Status != "running" || len(fake.createCalls) != createCount {
		t.Fatalf("running start should be no-op: %+v creates=%d", again, len(fake.createCalls))
	}
	restarted, err := m.Restart(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.Status != "running" || restarted.ContainerID == nil || *restarted.ContainerID == *started.ContainerID {
		t.Fatalf("restarted = %+v", restarted)
	}
	deletedID, err := m.Delete("lifecycle")
	if err != nil {
		t.Fatal(err)
	}
	if deletedID != created.ID {
		t.Fatalf("deleted = %q", deletedID)
	}
	if _, ok := m.Store.GetByID(created.ID); ok {
		t.Fatal("sandbox should be deleted")
	}
	if _, err := os.Stat(workspace); !os.IsNotExist(err) {
		t.Fatalf("workspace should be removed: %v", err)
	}
}

func TestStartAndRestartFailurePaths(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	created, err := m.Create(CreateOptions{Name: stringPtr("fail-later")})
	if err != nil {
		t.Fatal(err)
	}
	fake.createError = &runtime.ErrorWithLogs{Message: "boom"}
	_, err = m.Restart(created.ID)
	var lifecycle *LifecycleError
	if !errors.As(err, &lifecycle) || lifecycle.StatusCode != 502 || !strings.Contains(lifecycle.Message, "failed to restart sandbox: boom") {
		t.Fatalf("restart error = %v", err)
	}
	record, _ := m.Store.GetByID(created.ID)
	if record.Status != "error" {
		t.Fatalf("record = %+v", record)
	}
	fake.createError = &runtime.ErrorWithLogs{Message: "start boom"}
	_, err = m.Start(created.ID)
	if !errors.As(err, &lifecycle) || lifecycle.StatusCode != 502 || !strings.Contains(lifecycle.Message, "failed to start sandbox: start boom") {
		t.Fatalf("start error = %v", err)
	}
}

func TestMissingSandboxOperationsRaise404(t *testing.T) {
	settings := managerSettings(t)
	m, _ := testManager(t, settings)
	actions := []func() error{
		func() error { _, err := m.Stop("missing"); return err },
		func() error { _, err := m.Start("missing"); return err },
		func() error { _, err := m.Restart("missing"); return err },
		func() error { _, err := m.Delete("missing"); return err },
		func() error { _, err := m.Logs("missing", 200); return err },
		func() error { _, err := m.BrowserInfo("missing"); return err },
		func() error { _, err := m.ListFiles("missing", ""); return err },
	}
	for _, action := range actions {
		err := action()
		var lifecycle *LifecycleError
		if !errors.As(err, &lifecycle) || lifecycle.StatusCode != 404 {
			t.Errorf("expected 404, got %v", err)
		}
	}
}

func TestRequireRunningChecksStatus(t *testing.T) {
	settings := managerSettings(t)
	m, _ := testManager(t, settings)
	created, _ := m.Create(CreateOptions{Name: stringPtr("running-check")})
	if _, err := m.RequireRunning(created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Stop(created.ID); err != nil {
		t.Fatal(err)
	}
	_, err := m.RequireRunning(created.ID)
	var lifecycle *LifecycleError
	if !errors.As(err, &lifecycle) || lifecycle.StatusCode != 409 {
		t.Fatalf("expected 409, got %v", err)
	}
}

func TestUpdateFieldsAndValidation(t *testing.T) {
	settings := managerSettings(t)
	m, _ := testManager(t, settings)
	if _, err := m.Create(CreateOptions{Name: stringPtr("first")}); err != nil {
		t.Fatal(err)
	}
	second, err := m.Create(CreateOptions{Name: stringPtr("second")})
	if err != nil {
		t.Fatal(err)
	}
	updated, err := m.Update("first", UpdateOptions{
		Name: stringPtr("renamed"), URL: stringPtr("https://new.example.com"),
		Locale: stringPtr("zh-CN"), Timezone: stringPtr(""), HTTPProxy: stringPtr("http://proxy:8080"),
		HTTPSProxy: stringPtr(""), NoProxy: stringPtr(""),
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != "renamed" || updated.URL != "https://new.example.com" || updated.Locale == nil || *updated.Locale != "zh-CN" ||
		updated.Timezone != nil || updated.HTTPProxy == nil || *updated.HTTPProxy != "http://proxy:8080" || updated.HTTPSProxy != nil || updated.NoProxy != nil {
		t.Fatalf("updated = %+v", updated)
	}
	unchanged, err := m.Update("renamed", UpdateOptions{Name: stringPtr("  ")})
	if err != nil || unchanged.Name != "renamed" {
		t.Fatalf("blank name changed value: %+v err=%v", unchanged, err)
	}
	if noFields, err := m.Update("renamed", UpdateOptions{}); err != nil || noFields.Name != "renamed" {
		t.Fatalf("no fields: %+v err=%v", noFields, err)
	}
	if _, err := m.Update("renamed", UpdateOptions{Name: stringPtr("SECOND")}); err == nil || lifecycleStatus(err) != 409 {
		t.Fatalf("expected 409, got %v", err)
	}
	if _, err := m.Update("renamed", UpdateOptions{Name: stringPtr("bad name")}); err == nil || lifecycleStatus(err) != 400 {
		t.Fatalf("expected 400, got %v", err)
	}
	if own, err := m.Update("renamed", UpdateOptions{Name: stringPtr("Renamed")}); err != nil || own.Name != "Renamed" {
		t.Fatalf("own rename: %+v err=%v", own, err)
	}
	if same, err := m.Update(second.ID, UpdateOptions{Name: stringPtr("second")}); err != nil || same.Name != "second" {
		t.Fatalf("same name: %+v err=%v", same, err)
	}
}

func lifecycleStatus(err error) int {
	var lifecycle *LifecycleError
	if errors.As(err, &lifecycle) {
		return lifecycle.StatusCode
	}
	return 0
}

func TestReconcileUpdatesAndCleansContainers(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	add := func(id, name, status string) {
		if _, err := m.Store.Add(store.Sandbox{
			ID: id, Name: name, Status: status,
			CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", LastActiveAt: "2026-01-01T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
	}
	add("sb_running", "running", "running")
	add("sb_missing", "missing", "running")
	add("sb_starting", "starting", "starting")
	add("sb_errored", "errored", "running")
	add("sb_leftover", "leftover", "stopped")
	fake.containers["sb_running"] = &runtime.Container{ID: "runtime-running", Status: "running"}
	fake.containers["sb_errored"] = &runtime.Container{ID: "runtime-errored", Status: "exited"}
	fake.containers["sb_leftover"] = &runtime.Container{ID: "runtime-leftover", Status: "exited"}
	fake.orphans["sb_orphan"] = &runtime.Container{ID: "runtime-orphan", Status: "running"}

	m.Reconcile()

	running, _ := m.Store.GetByID("sb_running")
	if running.Status != "running" || running.Host == nil || *running.Host != "172.18.0.3" || running.ContainerID == nil || *running.ContainerID != "runtime-running" {
		t.Fatalf("running = %+v", running)
	}
	missing, _ := m.Store.GetByID("sb_missing")
	if missing.Status != "stopped" || missing.Error == nil || !strings.Contains(*missing.Error, "no longer present") {
		t.Fatalf("missing = %+v", missing)
	}
	starting, _ := m.Store.GetByID("sb_starting")
	if starting.Status != "stopped" || starting.Error == nil || !strings.Contains(*starting.Error, "no longer present") {
		t.Fatalf("starting = %+v", starting)
	}
	errored, _ := m.Store.GetByID("sb_errored")
	if errored.Status != "error" || errored.Error == nil || !strings.Contains(*errored.Error, "runtime container is exited") {
		t.Fatalf("errored = %+v", errored)
	}
	if fake.FindContainer("sb_leftover") != nil {
		t.Fatal("leftover container should be removed")
	}
	if !contains(fake.removed, "runtime-leftover") || !contains(fake.removed, "runtime-orphan") {
		t.Fatalf("removed = %v", fake.removed)
	}
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func TestReconcilePreservesErrorForErroredStoppedContainer(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	_, _ = m.Store.Add(store.Sandbox{
		ID: "sb_error", Name: "error", Status: "error", Error: stringPtr("original failure"),
		CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z", LastActiveAt: "2026-01-01T00:00:00Z",
	})
	fake.containers["sb_error"] = &runtime.Container{ID: "runtime-error", Status: "exited"}
	m.Reconcile()
	record, _ := m.Store.GetByID("sb_error")
	if record.Status != "error" || record.Error == nil || *record.Error != "original failure" {
		t.Fatalf("record = %+v", record)
	}
}

func TestLogsClampsTailAndHandlesMissingContainer(t *testing.T) {
	settings := managerSettings(t)
	m, fake := testManager(t, settings)
	created, _ := m.Create(CreateOptions{Name: stringPtr("log-box")})
	logs, err := m.Logs(created.ID, 5)
	if err != nil || logs != "runtime logs" || fake.logsTail != 5 {
		t.Fatalf("logs=%q err=%v tail=%d", logs, err, fake.logsTail)
	}
	if _, err := m.Logs(created.ID, 999999); err != nil || fake.logsTail != 2000 {
		t.Fatalf("tail = %d err=%v", fake.logsTail, err)
	}
	if _, err := m.Stop(created.ID); err != nil {
		t.Fatal(err)
	}
	if logs, err := m.Logs(created.ID, 200); err != nil || logs != "" {
		t.Fatalf("stopped logs=%q err=%v", logs, err)
	}
}

func TestBrowserInfoCollectsVersionAndPages(t *testing.T) {
	var mu sync.Mutex
	versionDown := false
	listDown := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/json/version" {
			if versionDown {
				http.Error(w, "version down", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/120", "Protocol-Version": "1.3"})
			return
		}
		if r.URL.Path == "/json/list" {
			if listDown {
				http.Error(w, "list down", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode([]interface{}{
				map[string]interface{}{"id": "p1", "title": "First", "url": "https://one.example", "type": "page"},
				map[string]interface{}{"id": "w1", "title": "Worker", "url": "https://worker.example", "type": "service_worker"},
				map[string]interface{}{"id": "p2", "title": "Second", "url": "https://two.example", "type": "page"},
				"ignored",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	parsed, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(parsed.Port())
	settings := managerSettings(t)
	settings.CDPPort = port
	m, fake := testManager(t, settings)
	fake.host = "127.0.0.1"
	created, err := m.Create(CreateOptions{Name: stringPtr("info-box")})
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.BrowserInfo(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if result.BrowserVersion == nil || *result.BrowserVersion != "Chrome/120" || result.ProtocolVersion == nil || *result.ProtocolVersion != "1.3" {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Pages) != 2 || result.Pages[0].ID != "p1" || result.Pages[1].ID != "p2" || result.ActivePage == nil || result.ActivePage.ID != "p1" {
		t.Fatalf("pages = %+v active=%+v", result.Pages, result.ActivePage)
	}
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	mu.Lock()
	versionDown = true
	listDown = true
	mu.Unlock()
	broken, err := m.BrowserInfo(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if broken.BrowserVersion != nil || !strings.Contains(broken.Error, "browser version unavailable") || len(broken.Pages) != 0 {
		t.Fatalf("broken = %+v", broken)
	}
}

func TestFileOperationsAndPathSafety(t *testing.T) {
	settings := managerSettings(t)
	m, _ := testManager(t, settings)
	created, _ := m.Create(CreateOptions{Name: stringPtr("files-box")})
	workspace := settings.SandboxWorkspaceDir(created.ID)

	listed, err := m.ListFiles(created.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 2 || listed[0].Name != "downloads" || listed[1].Name != "uploads" || !listed[0].IsDir {
		t.Fatalf("listed = %+v", listed)
	}
	written, err := m.WriteFile(created.ID, "uploads/nested/hello.txt", []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if written["path"] != "uploads/nested/hello.txt" || written["size"] != 5 {
		t.Fatalf("written = %v", written)
	}
	if data, _ := os.ReadFile(filepath.Join(workspace, "uploads", "nested", "hello.txt")); string(data) != "hello" {
		t.Fatal("file content mismatch")
	}
	root, _ := m.ListFiles(created.ID, "uploads")
	if len(root) != 1 || root[0].Name != "nested" {
		t.Fatalf("root = %+v", root)
	}
	nested, _ := m.ListFiles(created.ID, "uploads/nested")
	if len(nested) != 1 || nested[0].Path != "uploads/nested/hello.txt" || nested[0].Size != 5 {
		t.Fatalf("nested = %+v", nested)
	}
	target, _, err := m.FilePath(created.ID, "uploads/nested/hello.txt")
	if err != nil || target == "" {
		t.Fatalf("file path=%q err=%v", target, err)
	}
	if err := m.DeleteFile(created.ID, "uploads/nested"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "uploads", "nested")); !os.IsNotExist(err) {
		t.Fatal("nested dir should be deleted")
	}
	expectLifecycle := func(label string, err error, status int) {
		t.Helper()
		if lifecycleStatus(err) != status {
			t.Errorf("%s: expected %d, got %v", label, status, err)
		}
	}
	_, err = m.WriteFile(created.ID, "", []byte("x"))
	expectLifecycle("empty path", err, 400)
	_, err = m.WriteFile(created.ID, "uploads/", []byte("x"))
	expectLifecycle("dir suffix", err, 400)
	_, err = m.WriteFile(created.ID, "uploads", []byte("x"))
	expectLifecycle("write dir", err, 400)
	_, _, err = m.FilePath(created.ID, "missing.txt")
	expectLifecycle("missing file", err, 404)
	_, _, err = m.FilePath(created.ID, "uploads")
	expectLifecycle("file path dir", err, 400)
	expectLifecycle("delete root", m.DeleteFile(created.ID, ""), 400)
	expectLifecycle("delete missing", m.DeleteFile(created.ID, "nope"), 404)

	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600)
	if err := os.Symlink(outside, filepath.Join(workspace, "link")); err != nil {
		t.Fatal(err)
	}
	_, err = m.WriteFile(created.ID, "link/new.txt", []byte("x"))
	expectLifecycle("symlink write", err, 400)
	_, _, err = m.FilePath(created.ID, "link/secret.txt")
	expectLifecycle("symlink read", err, 400)
	_, err = m.ListFiles(created.ID, "link")
	expectLifecycle("symlink list", err, 400)
	expectLifecycle("symlink delete", m.DeleteFile(created.ID, "link/secret.txt"), 400)
	if _, err := os.Stat(filepath.Join(outside, "new.txt")); !os.IsNotExist(err) {
		t.Fatal("outside write occurred")
	}
	if data, _ := os.ReadFile(filepath.Join(outside, "secret.txt")); string(data) != "secret" {
		t.Fatal("outside file changed")
	}
	for _, traversal := range []string{"../escape.txt", "uploads/../../escape.txt", "/../../escape.txt"} {
		_, err = m.WriteFile(created.ID, traversal, []byte("x"))
		expectLifecycle("traversal "+traversal, err, 400)
	}
	writtenAbs, err := m.WriteFile(created.ID, "/uploads/abs.txt", []byte("abs"))
	if err != nil || writtenAbs["path"] != "uploads/abs.txt" {
		t.Fatalf("absolute path write: %v err=%v", writtenAbs, err)
	}
}
