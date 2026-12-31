package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/cainiaocome/docker-browser/src/internal/cdp"
	"github.com/cainiaocome/docker-browser/src/internal/config"
	"github.com/cainiaocome/docker-browser/src/internal/runtime"
	"github.com/cainiaocome/docker-browser/src/internal/store"
)

const testAdminToken = "test-admin-token"
const testTicketSecret = "test-ticket-secret-0123456789"

var authHeaders = map[string]string{"Authorization": "Bearer " + testAdminToken}

func stringPtr(v string) *string { return &v }

func testSettings(t *testing.T) config.Settings {
	t.Helper()
	settings := config.Settings{
		AppName:                 "docker-browser",
		AdminToken:              testAdminToken,
		TicketSecret:            testTicketSecret,
		TicketSecretIsGenerated: false,
		DataDir:                 t.TempDir(),
		RuntimeImage:            stringPtr("ghcr.io/cainiaocome/docker-browser:test"),
		RuntimeNetwork:          stringPtr("test-net"),
		ForwardedAllowIPs:       "*",
		DefaultURL:              "https://example.com",
		DefaultWidth:            1920,
		DefaultHeight:           1080,
		DefaultLocale:           "en-US",
		TicketTTLSec:            31536000,
		SessionCookieTTLSec:     43200,
		MaxUploadBytes:          1024,
		StartTimeoutSec:         1,
		ReconcileIntervalSec:    15,
		RuntimeGPU:              false,
		DarkMode:                true,
		CDPPort:                 9223,
		SessionPort:             6080,
		VNCPort:                 5900,
		Display:                 ":99",
	}
	return settings
}

type fakeRuntime struct {
	mu sync.Mutex

	image   string
	network string
	host    string

	availableResult bool
	availableError  string

	createError error
	waitError   error
	windowError error
	logsValue   string
	logsTail    int

	windowBytes []byte
	nextID      int
	containers  map[string]*runtime.Container
	removed     []string

	createCalls []store.Sandbox
	waitCalls   []struct {
		host    string
		port    int
		timeout int
	}
}

func newFakeRuntime(settings config.Settings) *fakeRuntime {
	return &fakeRuntime{
		image:           "ghcr.io/cainiaocome/docker-browser:test",
		network:         "test-net",
		host:            "172.18.0.3",
		availableResult: true,
		containers:      map[string]*runtime.Container{},
		nextID:          1,
		windowBytes:     []byte("\x89PNG\r\n\x1a\nwindow"),
		logsValue:       "runtime logs",
	}
}

func (f *fakeRuntime) Available() (bool, string) {
	return f.availableResult, f.availableError
}

func (f *fakeRuntime) ResolveImage() string   { return f.image }
func (f *fakeRuntime) ResolveNetwork() string { return f.network }
func (f *fakeRuntime) ResolveDataMount() (runtime.DataMount, error) {
	return runtime.DataMount{MountType: "bind", Source: "/data"}, nil
}

func (f *fakeRuntime) FindContainer(sandboxID string) *runtime.Container {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[sandboxID]
}

func (f *fakeRuntime) ListManagedSandboxIDs() []runtime.ManagedContainer {
	f.mu.Lock()
	defer f.mu.Unlock()
	result := make([]runtime.ManagedContainer, 0, len(f.containers))
	for id, container := range f.containers {
		result = append(result, runtime.ManagedContainer{SandboxID: id, Container: container})
	}
	return result
}

func (f *fakeRuntime) ReloadContainer(container *runtime.Container) error { return nil }

func (f *fakeRuntime) RemoveContainer(container *runtime.Container) {
	if container == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, container.ID)
	for id, existing := range f.containers {
		if existing == container || existing.ID == container.ID {
			delete(f.containers, id)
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
	f.createCalls = append(f.createCalls, sandbox)
	if f.createError != nil {
		return nil, f.createError
	}
	container := &runtime.Container{ID: "runtime-" + strconv.Itoa(f.nextID), Status: "running"}
	f.nextID++
	f.containers[sandbox.ID] = container
	return container, nil
}

func (f *fakeRuntime) ContainerHost(container *runtime.Container, preferredNetwork string) string {
	return f.host
}

func (f *fakeRuntime) WaitForCDP(host string, port int, timeoutSec int) (map[string]interface{}, error) {
	f.mu.Lock()
	f.waitCalls = append(f.waitCalls, struct {
		host    string
		port    int
		timeout int
	}{host, port, timeoutSec})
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
	if f.windowError != nil {
		return nil, f.windowError
	}
	return f.windowBytes, nil
}

type cdpCall struct {
	method  string
	url     string
	actions []cdp.Action
	params  map[string]interface{}
	format  string
	quality int
	cont    bool
}

type fakeCDP struct {
	mu sync.Mutex

	calls []cdpCall

	navigateResult map[string]interface{}
	navigateErr    error

	screenshotBytes []byte
	screenshotErr   error

	actionsResult cdp.ActionsResult
	actionsErr    error

	commandResult map[string]interface{}
	commandErr    error

	browserWSURL    string
	browserWSURLErr error
}

func (f *fakeCDP) Navigate(ctx context.Context, sandbox store.Sandbox, cdpPort int, url string) (map[string]interface{}, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cdpCall{method: "navigate", url: url})
	f.mu.Unlock()
	if f.navigateErr != nil {
		return nil, f.navigateErr
	}
	if f.navigateResult == nil {
		return map[string]interface{}{"frameId": "frame-1"}, nil
	}
	return f.navigateResult, nil
}

func (f *fakeCDP) PageScreenshot(ctx context.Context, sandbox store.Sandbox, cdpPort int, imageFormat string, quality int) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cdpCall{method: "screenshot", format: imageFormat, quality: quality})
	f.mu.Unlock()
	if f.screenshotErr != nil {
		return nil, f.screenshotErr
	}
	if f.screenshotBytes == nil {
		return []byte("page-png"), nil
	}
	return f.screenshotBytes, nil
}

func (f *fakeCDP) ExecuteActions(ctx context.Context, sandbox store.Sandbox, cdpPort int, actions []cdp.Action, continueOnError bool) (cdp.ActionsResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cdpCall{method: "actions", actions: append([]cdp.Action(nil), actions...), cont: continueOnError})
	f.mu.Unlock()
	if f.actionsErr != nil {
		return cdp.ActionsResult{}, f.actionsErr
	}
	if !f.actionsResult.OK && f.actionsResult.Executed == 0 && len(f.actionsResult.Errors) == 0 {
		return cdp.ActionsResult{OK: true, Executed: len(actions), Errors: []string{}}, nil
	}
	return f.actionsResult, nil
}

func (f *fakeCDP) RawCommand(ctx context.Context, sandbox store.Sandbox, cdpPort int, method string, params map[string]interface{}) (map[string]interface{}, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cdpCall{method: "command", url: method, params: params})
	f.mu.Unlock()
	if f.commandErr != nil {
		return nil, f.commandErr
	}
	if f.commandResult == nil {
		return map[string]interface{}{"value": method}, nil
	}
	return f.commandResult, nil
}

func (f *fakeCDP) BrowserWSURL(ctx context.Context, sandbox store.Sandbox, cdpPort int) (string, error) {
	f.mu.Lock()
	f.calls = append(f.calls, cdpCall{method: "cdp_ws_url"})
	f.mu.Unlock()
	if f.browserWSURLErr != nil {
		return "", f.browserWSURLErr
	}
	if f.browserWSURL == "" {
		return "", errors.New("browser available")
	}
	return f.browserWSURL, nil
}

type testStack struct {
	server   *Server
	runtime  *fakeRuntime
	cdp      *fakeCDP
	settings config.Settings
	http     *httptest.Server
	client   *http.Client
}

func newTestStack(t *testing.T, mutate func(*config.Settings)) *testStack {
	t.Helper()
	settings := testSettings(t)
	if mutate != nil {
		mutate(&settings)
	}
	rt := newFakeRuntime(settings)
	client := &fakeCDP{}
	app := New(settings, Options{Runtime: rt, CDP: client})
	httpServer := httptest.NewServer(app.Handler())
	t.Cleanup(httpServer.Close)
	return &testStack{
		server: app, runtime: rt, cdp: client, settings: settings,
		http: httpServer, client: httpServer.Client(),
	}
}

func requestBytes(t *testing.T, client *http.Client, method, target string, headers map[string]string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func requestJSON(t *testing.T, client *http.Client, method, target string, headers map[string]string, body interface{}) (*http.Response, []byte) {
	t.Helper()
	var raw []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		raw = encoded
	}
	merged := map[string]string{}
	for key, value := range headers {
		merged[key] = value
	}
	if body != nil {
		merged["Content-Type"] = "application/json"
	}
	return requestBytes(t, client, method, target, merged, raw)
}

func decodeBody(t *testing.T, data []byte, target interface{}) {
	t.Helper()
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatalf("decode %q: %v", string(data), err)
	}
}

func errorDetail(t *testing.T, data []byte) string {
	t.Helper()
	var payload map[string]interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		return ""
	}
	detail, _ := payload["detail"].(string)
	return detail
}

func createSandboxHTTP(t *testing.T, stack *testStack, body map[string]interface{}) store.Sandbox {
	t.Helper()
	resp, data := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes", authHeaders, body)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create sandbox: status=%d body=%s", resp.StatusCode, data)
	}
	var sandbox store.Sandbox
	decodeBody(t, data, &sandbox)
	return sandbox
}
