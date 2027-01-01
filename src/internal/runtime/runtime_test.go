package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cainiaocome/docker-browser/src/internal/config"
	"github.com/cainiaocome/docker-browser/src/internal/dockerclient"
	"github.com/cainiaocome/docker-browser/src/internal/store"
)

type fakeEngine struct {
	mu sync.Mutex

	pingErr     error
	inspectImg  func(name string) error
	pullCalls   []string
	pullErr     error
	listCalls   [][]string
	listItems   []dockerclient.ContainerSummary
	listErr     error
	inspectMap  map[string]dockerclient.ContainerInfo
	createReqs  []dockerclient.CreateContainerRequest
	createID    string
	createErr   error
	startErr    error
	stopCalls   []int
	stopErr     error
	removeCalls []string
	removeErr   error
	logsValue   string
	logsErr     error
	logsTail    int
	execCalls   []execCall
	execResults []execResult
	archiveData []byte
	archiveErr  error
}

type execCall struct {
	containerID string
	cmd         []string
	env         []string
}

type execResult struct {
	code   int
	output []byte
	err    error
}

func (f *fakeEngine) Ping(ctx context.Context) error { return f.pingErr }

func (f *fakeEngine) InspectImage(ctx context.Context, name string) error {
	if f.inspectImg != nil {
		return f.inspectImg(name)
	}
	return nil
}

func (f *fakeEngine) PullImage(ctx context.Context, name string) error {
	f.mu.Lock()
	f.pullCalls = append(f.pullCalls, name)
	f.mu.Unlock()
	return f.pullErr
}

func (f *fakeEngine) ListContainers(ctx context.Context, all bool, labelFilters []string) ([]dockerclient.ContainerSummary, error) {
	f.mu.Lock()
	f.listCalls = append(f.listCalls, append([]string(nil), labelFilters...))
	f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.listItems, nil
}

func (f *fakeEngine) InspectContainer(ctx context.Context, id string) (dockerclient.ContainerInfo, error) {
	if f.inspectMap != nil {
		if info, ok := f.inspectMap[id]; ok {
			return info, nil
		}
	}
	return dockerclient.ContainerInfo{}, dockerclient.ErrNotFound
}

func (f *fakeEngine) CreateContainer(ctx context.Context, req dockerclient.CreateContainerRequest) (string, error) {
	f.mu.Lock()
	f.createReqs = append(f.createReqs, req)
	f.mu.Unlock()
	if f.createErr != nil {
		return "", f.createErr
	}
	if f.createID != "" {
		return f.createID, nil
	}
	return "runtime-created", nil
}

func (f *fakeEngine) StartContainer(ctx context.Context, id string) error { return f.startErr }

func (f *fakeEngine) StopContainer(ctx context.Context, id string, timeout int) error {
	f.mu.Lock()
	f.stopCalls = append(f.stopCalls, timeout)
	f.mu.Unlock()
	return f.stopErr
}

func (f *fakeEngine) RemoveContainer(ctx context.Context, id string) error {
	f.mu.Lock()
	f.removeCalls = append(f.removeCalls, id)
	f.mu.Unlock()
	return f.removeErr
}

func (f *fakeEngine) Logs(ctx context.Context, id string, tail int) (string, error) {
	f.logsTail = tail
	if f.logsErr != nil {
		return "", f.logsErr
	}
	return f.logsValue, nil
}

func (f *fakeEngine) Archive(ctx context.Context, containerID, path string) ([]byte, error) {
	if f.archiveErr != nil {
		return nil, f.archiveErr
	}
	return f.archiveData, nil
}

func (f *fakeEngine) Exec(ctx context.Context, containerID string, cmd []string, env []string) (int, []byte, error) {
	f.mu.Lock()
	f.execCalls = append(f.execCalls, execCall{containerID: containerID, cmd: append([]string(nil), cmd...), env: append([]string(nil), env...)})
	var result execResult
	if len(f.execResults) > 0 {
		result = f.execResults[0]
		f.execResults = f.execResults[1:]
	}
	f.mu.Unlock()
	return result.code, result.output, result.err
}

func testSettings(t *testing.T, mutate func(*config.Settings)) config.Settings {
	t.Helper()
	settings := config.Settings{
		AppName: "docker-browser", AdminToken: "test-admin-token", TicketSecret: "test-secret",
		DataDir: t.TempDir(), ForwardedAllowIPs: "*",
		DefaultURL: "https://example.com", DefaultWidth: 1920, DefaultHeight: 1080,
		DefaultLocale: "en-US", TicketTTLSec: 31536000, SessionCookieTTLSec: 43200,
		MaxUploadBytes: 1024, StartTimeoutSec: 1, ReconcileIntervalSec: 15,
		DarkMode: true, CDPPort: 9223, SessionPort: 6080, VNCPort: 5900, Display: ":99",
	}
	image := "ghcr.io/cainiaocome/docker-browser:test"
	network := "test-net"
	settings.RuntimeImage = &image
	settings.RuntimeNetwork = &network
	if mutate != nil {
		mutate(&settings)
	}
	return settings
}

func newRuntime(settings config.Settings, engine Engine) *DockerRuntime {
	return NewWithEngine(config.NewHolder(settings), engine)
}

func strPtr(v string) *string { return &v }

func intPtr(v int) *int { return &v }

func TestResolveImagePreference(t *testing.T) {
	explicit := strPtr("explicit/image:1")
	settings := testSettings(t, func(s *config.Settings) { s.RuntimeImage = explicit })
	rt := newRuntime(settings, &fakeEngine{})
	if got := rt.ResolveImage(); got != "explicit/image:1" {
		t.Fatalf("ResolveImage = %q", got)
	}

	settings.RuntimeImage = nil
	rt = newRuntime(settings, &fakeEngine{})
	rt.selfInspected = true
	rt.selfContainer = &dockerclient.ContainerInfo{Config: dockerclient.ContainerConfig{Image: "inspected/image:2"}}
	if got := rt.ResolveImage(); got != "inspected/image:2" {
		t.Fatalf("ResolveImage = %q", got)
	}

	rt = newRuntime(settings, &fakeEngine{})
	rt.selfInspected = true
	rt.selfContainer = nil
	if got := rt.ResolveImage(); got != DefaultImage {
		t.Fatalf("ResolveImage = %q", got)
	}
}

func TestResolveNetworkPreference(t *testing.T) {
	explicit := strPtr("explicit-net")
	settings := testSettings(t, func(s *config.Settings) { s.RuntimeNetwork = explicit })
	rt := newRuntime(settings, &fakeEngine{})
	if got := rt.ResolveNetwork(); got != "explicit-net" {
		t.Fatalf("ResolveNetwork = %q", got)
	}

	settings.RuntimeNetwork = nil
	rt = newRuntime(settings, &fakeEngine{})
	rt.selfInspected = true
	rt.selfContainer = &dockerclient.ContainerInfo{NetworkSettings: dockerclient.NetworkSettings{Networks: map[string]dockerclient.NetworkEndpoint{
		"bridge":     {IPAddress: "172.17.0.2"},
		"custom-net": {IPAddress: "172.20.0.2"},
	}}}
	if got := rt.ResolveNetwork(); got != "custom-net" {
		t.Fatalf("ResolveNetwork = %q", got)
	}
	rt.selfContainer.NetworkSettings.Networks = map[string]dockerclient.NetworkEndpoint{"bridge": {IPAddress: "172.17.0.2"}}
	if got := rt.ResolveNetwork(); got != "bridge" {
		t.Fatalf("ResolveNetwork = %q", got)
	}
	rt.selfContainer = nil
	if got := rt.ResolveNetwork(); got != "bridge" {
		t.Fatalf("ResolveNetwork = %q", got)
	}
}

func TestResolveDataMountVolumeBindAndErrors(t *testing.T) {
	settings := testSettings(t, nil)
	rt := newRuntime(settings, &fakeEngine{})
	rt.selfInspected = true
	rt.selfContainer = nil
	mount, err := rt.ResolveDataMount()
	if err != nil {
		t.Fatal(err)
	}
	if mount.MountType != "bind" || mount.Source != filepath.Clean(settings.DataDir) {
		t.Fatalf("mount = %+v", mount)
	}

	rt.selfContainer = &dockerclient.ContainerInfo{Mounts: []dockerclient.MountInfo{{Type: "volume", Name: "data-volume", Destination: settings.DataDir}}}
	mount, err = rt.ResolveDataMount()
	if err != nil || mount.MountType != "volume" || mount.Source != "data-volume" {
		t.Fatalf("mount=%+v err=%v", mount, err)
	}

	bindSource := filepath.Join(t.TempDir(), "bound-data")
	rt.selfContainer.Mounts = []dockerclient.MountInfo{{Type: "bind", Source: bindSource, Destination: settings.DataDir}}
	mount, err = rt.ResolveDataMount()
	if err != nil || mount.MountType != "bind" || mount.Source != bindSource {
		t.Fatalf("mount=%+v err=%v", mount, err)
	}

	rt.selfContainer.Mounts = []dockerclient.MountInfo{{Type: "volume", Name: "other", Destination: "/not-data"}}
	if _, err := rt.ResolveDataMount(); err == nil || !strings.Contains(err.Error(), "not mounted") {
		t.Fatalf("expected not mounted error, got %v", err)
	}
}

func TestAvailableReportsStatusAndError(t *testing.T) {
	engine := &fakeEngine{}
	rt := newRuntime(testSettings(t, nil), engine)
	if ok, msg := rt.Available(); !ok || msg != "" {
		t.Fatalf("available = %v %q", ok, msg)
	}
	engine.pingErr = errors.New("daemon down")
	if ok, msg := rt.Available(); ok || !strings.Contains(msg, "daemon down") {
		t.Fatalf("available = %v %q", ok, msg)
	}
}

func TestEnsureImagePullsMissingAndHandlesFailure(t *testing.T) {
	engine := &fakeEngine{}
	rt := newRuntime(testSettings(t, nil), engine)
	engine.inspectImg = func(name string) error { return nil }
	if err := rt.EnsureImage("example/image:1"); err != nil {
		t.Fatal(err)
	}
	if len(engine.pullCalls) != 0 {
		t.Fatalf("unexpected pull: %v", engine.pullCalls)
	}
	engine.inspectImg = func(name string) error {
		if name == "example/image:1" {
			return dockerclient.ErrNotFound
		}
		return errors.New("daemon error")
	}
	if err := rt.EnsureImage("example/image:1"); err != nil {
		t.Fatal(err)
	}
	if len(engine.pullCalls) != 1 || engine.pullCalls[0] != "example/image:1" {
		t.Fatalf("pull calls = %v", engine.pullCalls)
	}
	engine.inspectImg = func(name string) error { return dockerclient.ErrNotFound }
	engine.pullErr = errors.New("registry down")
	if err := rt.EnsureImage("example/image:2"); err == nil || !strings.Contains(err.Error(), "Unable to pull runtime image") {
		t.Fatalf("expected pull failure, got %v", err)
	}
}

func TestFindAndListManagedContainers(t *testing.T) {
	engine := &fakeEngine{
		listItems: []dockerclient.ContainerSummary{{
			ID: "runtime-1", State: "running",
			Labels: map[string]string{ManagedLabel: "true", SandboxLabel: "sb_1"},
		}, {
			ID: "runtime-2", Labels: map[string]string{ManagedLabel: "true"},
		}},
	}
	rt := newRuntime(testSettings(t, nil), engine)
	found := rt.FindContainer("sb_1")
	if found == nil || found.ID != "runtime-1" {
		t.Fatalf("found = %+v", found)
	}
	if len(engine.listCalls) == 0 || len(engine.listCalls[len(engine.listCalls)-1]) != 2 {
		t.Fatalf("list calls = %+v", engine.listCalls)
	}
	items := rt.ListManagedSandboxIDs()
	if len(items) != 1 || items[0].SandboxID != "sb_1" || items[0].Container.ID != "runtime-1" {
		t.Fatalf("items = %+v", items)
	}
	engine.listErr = errors.New("list error")
	if rt.FindContainer("sb_1") != nil || len(rt.ListManagedSandboxIDs()) != 0 {
		t.Fatal("expected empty result on list error")
	}
}

func TestGetAndRemoveContainer(t *testing.T) {
	info := dockerclient.ContainerInfo{ID: "runtime-1", State: dockerclient.ContainerState{Status: "running"}}
	engine := &fakeEngine{inspectMap: map[string]dockerclient.ContainerInfo{"runtime-1": info}}
	rt := newRuntime(testSettings(t, nil), engine)
	id := "runtime-1"
	if got := rt.GetContainer(&id); got == nil || got.ID != "runtime-1" {
		t.Fatalf("GetContainer = %+v", got)
	}
	if rt.GetContainer(nil) != nil {
		t.Fatal("nil id should yield nil")
	}
	missing := "missing"
	if rt.GetContainer(&missing) != nil {
		t.Fatal("missing should yield nil")
	}

	container := &Container{ID: "runtime-1", Status: "running"}
	rt.RemoveContainer(container)
	if len(engine.stopCalls) != 1 || engine.stopCalls[0] != 10 {
		t.Fatalf("stop calls = %v", engine.stopCalls)
	}
	if len(engine.removeCalls) == 0 || engine.removeCalls[len(engine.removeCalls)-1] != "runtime-1" {
		t.Fatalf("remove calls = %v", engine.removeCalls)
	}

	engine.inspectMap["runtime-2"] = dockerclient.ContainerInfo{ID: "runtime-2", State: dockerclient.ContainerState{Status: "exited"}}
	rt.RemoveContainer(&Container{ID: "runtime-2", Status: "exited"})
	if len(engine.stopCalls) != 1 {
		t.Fatalf("exited container should not stop: %v", engine.stopCalls)
	}
	rt.RemoveContainer(nil)
}

func TestRemoveContainerSwallowsErrors(t *testing.T) {
	engine := &fakeEngine{stopErr: errors.New("stop failed"), removeErr: errors.New("remove failed")}
	engine.inspectMap = map[string]dockerclient.ContainerInfo{"runtime-1": {ID: "runtime-1", State: dockerclient.ContainerState{Status: "running"}}}
	rt := newRuntime(testSettings(t, nil), engine)
	rt.RemoveContainer(&Container{ID: "runtime-1"})
}

func TestCreateRuntimeContainerBuildsExpectedConfiguration(t *testing.T) {
	settings := testSettings(t, nil)
	settings.DataDir = t.TempDir()
	engine := &fakeEngine{listItems: []dockerclient.ContainerSummary{{ID: "stale", Labels: map[string]string{SandboxLabel: "sb_1234"}}}}
	engine.inspectMap = map[string]dockerclient.ContainerInfo{"stale": {ID: "stale", State: dockerclient.ContainerState{Status: "running"}}}
	rt := newRuntime(settings, engine)
	rt.selfInspected = true
	rt.selfContainer = nil
	paths := map[string]string{"base": filepath.Join(settings.DataDir, "sandboxes", "sb_1234")}
	sandbox := store.Sandbox{
		ID: "sb_1234", URL: "https://example.org", Width: 1280, Height: 720,
		Locale: strPtr("zh-CN"), Timezone: strPtr("Asia/Shanghai"),
		HTTPProxy: strPtr("http://proxy:8080"), HTTPSProxy: strPtr("http://proxy:8443"), NoProxy: strPtr("localhost,.internal"),
	}
	container, err := rt.CreateRuntimeContainer(sandbox, paths)
	if err != nil {
		t.Fatal(err)
	}
	if container.ID != "runtime-created" {
		t.Fatalf("container = %+v", container)
	}
	if len(engine.createReqs) != 1 {
		t.Fatalf("create calls = %d", len(engine.createReqs))
	}
	req := engine.createReqs[0]
	if req.Image != *settings.RuntimeImage || req.Name != "docker-browser-sb-sb_1234" || req.Network != *settings.RuntimeNetwork {
		t.Fatalf("create req = %+v", req)
	}
	if len(req.Cmd) != 1 || req.Cmd[0] != "runtime" {
		t.Fatalf("cmd = %v", req.Cmd)
	}
	if req.Labels[ManagedLabel] != "true" || req.Labels[SandboxLabel] != "sb_1234" {
		t.Fatalf("labels = %v", req.Labels)
	}
	if req.ShmSize != 1024*1024*1024 || req.RestartPolicy != "unless-stopped" {
		t.Fatalf("shm=%d restart policy=%q", req.ShmSize, req.RestartPolicy)
	}
	if len(req.Mounts) != 1 || req.Mounts[0].Type != "bind" || req.Mounts[0].Source != filepath.Clean(settings.DataDir) || req.Mounts[0].Target != settings.DataDir {
		t.Fatalf("mounts = %+v", req.Mounts)
	}
	env := req.Env
	if env["BROWSER_ROLE"] != "runtime" || env["BROWSER_SANDBOX_ID"] != "sb_1234" ||
		env["BROWSER_SANDBOX_DIR"] != paths["base"] || env["BROWSER_DEFAULT_URL"] != "https://example.org" ||
		env["BROWSER_WINDOW_WIDTH"] != "1280" || env["BROWSER_WINDOW_HEIGHT"] != "720" ||
		env["BROWSER_LOCALE"] != "zh-CN" || env["BROWSER_DISPLAY"] != ":99" || env["BROWSER_DARK_MODE"] != "true" ||
		env["TZ"] != "Asia/Shanghai" || env["HTTP_PROXY"] != "http://proxy:8080" || env["http_proxy"] != "http://proxy:8080" ||
		env["HTTPS_PROXY"] != "http://proxy:8443" || env["https_proxy"] != "http://proxy:8443" ||
		env["NO_PROXY"] != "localhost,.internal" || env["no_proxy"] != "localhost,.internal" {
		t.Fatalf("env = %#v", env)
	}
	if _, ok := env["BROWSER_GPU"]; ok {
		t.Fatal("GPU should not be set by default")
	}
	if _, ok := env["BROWSER_EXTENSION_POLICY_JSON"]; ok {
		t.Fatal("extension policy should not be set by default")
	}
	if len(engine.removeCalls) == 0 || engine.removeCalls[0] != "stale" {
		t.Fatalf("expected stale cleanup, remove calls = %v", engine.removeCalls)
	}
}

func TestCreateRuntimeContainerDefaultsGPUAndProxy(t *testing.T) {
	settings := testSettings(t, nil)
	settings.DataDir = t.TempDir()
	engine := &fakeEngine{}
	rt := newRuntime(settings, engine)
	rt.selfInspected = true
	rt.selfContainer = nil
	paths := map[string]string{"base": filepath.Join(settings.DataDir, "sandboxes", "sb_1")}
	if _, err := rt.CreateRuntimeContainer(store.Sandbox{ID: "sb_1", URL: "", Width: 1440, Height: 900}, paths); err != nil {
		t.Fatal(err)
	}
	env := engine.createReqs[len(engine.createReqs)-1].Env
	if env["BROWSER_DEFAULT_URL"] != settings.DefaultURL || env["BROWSER_LOCALE"] != settings.DefaultLocale ||
		env["BROWSER_DARK_MODE"] != "true" {
		t.Fatalf("env = %#v", env)
	}
	if _, ok := env["TZ"]; ok {
		t.Fatal("TZ should not be set")
	}
	if _, ok := env["HTTP_PROXY"]; ok {
		t.Fatal("HTTP_PROXY should not be set")
	}
	if _, ok := env["NO_PROXY"]; ok {
		t.Fatal("NO_PROXY should not be set")
	}

	gpuSettings := settings
	gpuSettings.RuntimeGPU = true
	gpuEngine := &fakeEngine{}
	rtGPU := newRuntime(gpuSettings, gpuEngine)
	rtGPU.selfInspected = true
	rtGPU.selfContainer = nil
	if _, err := rtGPU.CreateRuntimeContainer(store.Sandbox{
		ID: "sb_2", URL: "https://example.org", Width: 800, Height: 600, HTTPProxy: strPtr("http://proxy:8080"),
	}, map[string]string{"base": "/data/sb_2"}); err != nil {
		t.Fatal(err)
	}
	env2 := gpuEngine.createReqs[0].Env
	if env2["BROWSER_GPU"] != "true" || env2["BROWSER_DARK_MODE"] != "true" ||
		env2["HTTP_PROXY"] != "http://proxy:8080" || env2["NO_PROXY"] != "localhost,127.0.0.1" {
		t.Fatalf("env2 = %#v", env2)
	}

	lightSettings := settings
	lightSettings.DarkMode = false
	lightEngine := &fakeEngine{}
	rtLight := newRuntime(lightSettings, lightEngine)
	rtLight.selfInspected = true
	rtLight.selfContainer = nil
	if _, err := rtLight.CreateRuntimeContainer(store.Sandbox{ID: "sb_1", Width: 1440, Height: 900}, paths); err != nil {
		t.Fatal(err)
	}
	if got := lightEngine.createReqs[0].Env["BROWSER_DARK_MODE"]; got != "false" {
		t.Fatalf("dark mode env = %q", got)
	}
}

func TestCreateRuntimeContainerInjectsExtensionPolicy(t *testing.T) {
	settings := testSettings(t, nil)
	settings.DataDir = t.TempDir()
	settings.ExtensionIDs = []string{"ddkjiahejlhfcafbddmgiahcphecmpfh", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	engine := &fakeEngine{}
	rt := newRuntime(settings, engine)
	rt.selfInspected = true
	rt.selfContainer = nil
	paths := map[string]string{"base": filepath.Join(settings.DataDir, "sandboxes", "sb_ext")}
	if _, err := rt.CreateRuntimeContainer(store.Sandbox{ID: "sb_ext", Width: 1280, Height: 720}, paths); err != nil {
		t.Fatal(err)
	}
	env := engine.createReqs[0].Env
	if env["BROWSER_EXTENSION_IDS"] != "ddkjiahejlhfcafbddmgiahcphecmpfh,aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("extension ids env = %q", env["BROWSER_EXTENSION_IDS"])
	}
	var policy struct {
		ExtensionInstallForcelist []string `json:"ExtensionInstallForcelist"`
	}
	if err := json.Unmarshal([]byte(env["BROWSER_EXTENSION_POLICY_JSON"]), &policy); err != nil {
		t.Fatalf("policy json %q: %v", env["BROWSER_EXTENSION_POLICY_JSON"], err)
	}
	want := []string{
		"ddkjiahejlhfcafbddmgiahcphecmpfh;https://clients2.google.com/service/update2/crx",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa;https://clients2.google.com/service/update2/crx",
	}
	if len(policy.ExtensionInstallForcelist) != len(want) || policy.ExtensionInstallForcelist[0] != want[0] || policy.ExtensionInstallForcelist[1] != want[1] {
		t.Fatalf("policy = %+v", policy)
	}
}

func TestCreateRuntimeContainerFailureCleansUp(t *testing.T) {
	settings := testSettings(t, nil)
	engine := &fakeEngine{
		createErr: errors.New("cannot create"),
		listItems: []dockerclient.ContainerSummary{{ID: "old-runtime", Labels: map[string]string{SandboxLabel: "sb_1"}}},
	}
	engine.inspectMap = map[string]dockerclient.ContainerInfo{"old-runtime": {ID: "old-runtime", State: dockerclient.ContainerState{Status: "running"}}}
	rt := newRuntime(settings, engine)
	rt.selfInspected = true
	rt.selfContainer = nil
	_, err := rt.CreateRuntimeContainer(store.Sandbox{ID: "sb_1", URL: "about:blank", Width: 800, Height: 600}, map[string]string{"base": filepath.Join(settings.DataDir, "sb_1")})
	if err == nil || !strings.Contains(err.Error(), "Unable to create runtime container") {
		t.Fatalf("expected create failure, got %v", err)
	}
	if len(engine.removeCalls) == 0 || engine.removeCalls[0] != "old-runtime" {
		t.Fatalf("expected stale cleanup, got %v", engine.removeCalls)
	}
}

func TestContainerHostPreferredAndFallback(t *testing.T) {
	info := dockerclient.ContainerInfo{
		ID: "c1",
		NetworkSettings: dockerclient.NetworkSettings{Networks: map[string]dockerclient.NetworkEndpoint{
			"test-net":  {IPAddress: "172.18.0.5"},
			"other-net": {IPAddress: "172.19.0.5"},
		}},
	}
	engine := &fakeEngine{inspectMap: map[string]dockerclient.ContainerInfo{"c1": info}}
	rt := newRuntime(testSettings(t, nil), engine)
	container := &Container{ID: "c1"}
	if got := rt.ContainerHost(container, "test-net"); got != "172.18.0.5" {
		t.Fatalf("host = %q", got)
	}
	container2 := &Container{ID: "c1"}
	if got := rt.ContainerHost(container2, "missing-net"); got != "172.18.0.5" && got != "172.19.0.5" {
		t.Fatalf("fallback host = %q", got)
	}
	noNetworks := dockerclient.ContainerInfo{ID: "c2", NetworkSettings: dockerclient.NetworkSettings{IPAddress: "172.17.0.9"}}
	engine.inspectMap["c2"] = noNetworks
	container3 := &Container{ID: "c2"}
	if got := rt.ContainerHost(container3, ""); got != "172.17.0.9" {
		t.Fatalf("fallback IP = %q", got)
	}
	noNetworks.NetworkSettings.IPAddress = ""
	engine.inspectMap["c2"] = noNetworks
	container4 := &Container{ID: "c2"}
	if got := rt.ContainerHost(container4, ""); got != "" {
		t.Fatalf("empty IP = %q", got)
	}
}

func TestWaitForCDPSuccessRetryAndTimeout(t *testing.T) {
	var mu sync.Mutex
	count := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		count++
		n := count
		mu.Unlock()
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/120"})
	}))
	defer server.Close()
	hostPort := strings.TrimPrefix(server.URL, "http://")
	host, portString, _ := strings.Cut(hostPort, ":")
	port := 0
	for _, ch := range portString {
		port = port*10 + int(ch-'0')
	}
	rt := newRuntime(testSettings(t, nil), &fakeEngine{})
	result, err := rt.WaitForCDP(host, port, 5)
	if err != nil {
		t.Fatal(err)
	}
	if result["Browser"] != "Chrome/120" {
		t.Fatalf("result = %#v", result)
	}
	start := time.Now()
	_, err = rt.WaitForCDP("127.0.0.1", 1, 0)
	if err == nil || !strings.Contains(err.Error(), "did not become ready") {
		t.Fatalf("expected readiness error, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("zero timeout should return immediately")
	}
}

func TestContainerLogsDecodesAndHandlesErrors(t *testing.T) {
	engine := &fakeEngine{logsValue: "hello \uFFFD"}
	rt := newRuntime(testSettings(t, nil), engine)
	container := &Container{ID: "c1"}
	if got := rt.ContainerLogs(container, 7); got != "hello \uFFFD" || engine.logsTail != 7 {
		t.Fatalf("logs=%q tail=%d", got, engine.logsTail)
	}
	if got := rt.ContainerLogs(nil, 7); got != "" {
		t.Fatalf("nil container logs = %q", got)
	}
	engine.logsErr = errors.New("logs failed")
	if got := rt.ContainerLogs(container, 7); got != "" {
		t.Fatalf("error logs = %q", got)
	}
}

func makeTar(t *testing.T, name string, data []byte, empty bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := tar.NewWriter(&buf)
	if !empty {
		header := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(data))}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	_ = writer.Close()
	return buf.Bytes()
}

func TestWindowScreenshotSuccessFailureAndCleanup(t *testing.T) {
	settings := testSettings(t, nil)
	engine := &fakeEngine{
		inspectMap:  map[string]dockerclient.ContainerInfo{"c1": {ID: "c1"}},
		execResults: []execResult{{code: 0}, {code: 0}},
		archiveData: makeTar(t, "window.png", []byte("\x89PNGfake"), false),
	}
	rt := newRuntime(settings, engine)
	data, err := rt.WindowScreenshot("c1")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "\x89PNGfake" {
		t.Fatalf("data = %q", data)
	}
	if len(engine.execCalls) != 2 {
		t.Fatalf("exec calls = %+v", engine.execCalls)
	}
	if strings.Join(engine.execCalls[0].cmd, " ") != "scrot -o /tmp/docker-browser-window.png" ||
		strings.Join(engine.execCalls[0].env, ",") != "DISPLAY=:99" {
		t.Fatalf("scrot call = %+v", engine.execCalls[0])
	}
	if strings.Join(engine.execCalls[1].cmd, " ") != "rm -f /tmp/docker-browser-window.png" {
		t.Fatalf("cleanup call = %+v", engine.execCalls[1])
	}

	engine2 := &fakeEngine{inspectMap: map[string]dockerclient.ContainerInfo{"c1": {ID: "c1"}}, execResults: []execResult{{code: 1, output: []byte("scrot failed")}}}
	rt2 := newRuntime(settings, engine2)
	if _, err := rt2.WindowScreenshot("c1"); err == nil || !strings.Contains(err.Error(), "scrot failed") {
		t.Fatalf("scrot error = %v", err)
	}

	engine3 := &fakeEngine{
		inspectMap:  map[string]dockerclient.ContainerInfo{"c1": {ID: "c1"}},
		execResults: []execResult{{code: 0}, {code: 0}},
		archiveErr:  errors.New("archive failed"),
	}
	rt3 := newRuntime(settings, engine3)
	if _, err := rt3.WindowScreenshot("c1"); err == nil || !strings.Contains(err.Error(), "unable to read window screenshot") {
		t.Fatalf("archive error = %v", err)
	}
	if len(engine3.execCalls) != 2 || engine3.execCalls[1].cmd[0] != "rm" {
		t.Fatalf("cleanup missing after archive error: %+v", engine3.execCalls)
	}

	engine4 := &fakeEngine{inspectMap: map[string]dockerclient.ContainerInfo{"c1": {ID: "c1"}}}
	rt4 := newRuntime(settings, engine4)
	if _, err := rt4.WindowScreenshot("missing"); err == nil || !strings.Contains(err.Error(), "runtime container not found") {
		t.Fatalf("missing container error = %v", err)
	}
}

func TestWindowScreenshotEmptyArchive(t *testing.T) {
	settings := testSettings(t, nil)
	engine := &fakeEngine{
		inspectMap:  map[string]dockerclient.ContainerInfo{"c1": {ID: "c1"}},
		execResults: []execResult{{code: 0}, {code: 0}},
		archiveData: makeTar(t, "", nil, true),
	}
	rt := newRuntime(settings, engine)
	if _, err := rt.WindowScreenshot("c1"); err == nil || !strings.Contains(err.Error(), "archive is empty") {
		t.Fatalf("empty archive error = %v", err)
	}
	if len(engine.execCalls) != 2 || engine.execCalls[len(engine.execCalls)-1].cmd[0] != "rm" {
		t.Fatalf("cleanup missing: %+v", engine.execCalls)
	}
}
