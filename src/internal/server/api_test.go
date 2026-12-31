package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cainiaocome/docker-browser/src/internal/config"
	"github.com/cainiaocome/docker-browser/src/internal/runtime"
	"github.com/cainiaocome/docker-browser/src/internal/store"
	"github.com/cainiaocome/docker-browser/src/internal/tickets"
)

func noRedirect(client *http.Client) *http.Client {
	copied := *client
	copied.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &copied
}

func TestHealthStaticDocsAndAdminPathTraversal(t *testing.T) {
	stack := newTestStack(t, nil)
	resp, data := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/healthz", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("health status = %d", resp.StatusCode)
	}
	var health map[string]interface{}
	decodeBody(t, data, &health)
	if health["status"] != "ok" || health["service"] != "docker-browser" {
		t.Fatalf("health = %v", health)
	}
	redirectClient := noRedirect(stack.client)
	resp, _ = requestBytes(t, redirectClient, http.MethodGet, stack.http.URL+"/", nil, nil)
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/admin" {
		t.Fatalf("root status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/favicon.ico", nil, nil); resp.StatusCode != 204 {
		t.Fatalf("favicon status = %d", resp.StatusCode)
	}
	resp, admin := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/admin", nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(string(admin), "docker-browser") || !strings.Contains(strings.ToLower(string(admin)), "live") {
		t.Fatalf("admin status=%d", resp.StatusCode)
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/admin/index.html", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("admin index status = %d", resp.StatusCode)
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/admin/missing.js", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("admin missing status = %d", resp.StatusCode)
	}
	resp, openapiData := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/openapi.json", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("openapi status = %d", resp.StatusCode)
	}
	var openapi map[string]interface{}
	decodeBody(t, openapiData, &openapi)
	paths := openapi["paths"].(map[string]interface{})
	if _, ok := paths["/api/sandboxes"]; !ok {
		t.Fatal("missing /api/sandboxes in OpenAPI")
	}
	if _, ok := paths["/api/sandboxes/{ref}/session/ticket"]; !ok {
		t.Fatal("missing session ticket path in OpenAPI")
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/docs", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("docs status = %d", resp.StatusCode)
	}
	for _, traversal := range []string{
		"/admin/%2e%2e/%2e%2e/app/main.py",
		"/admin/..%2f..%2fapp%2fmain.py",
		"/admin/%2e%2e%2fapp%2fmain.py",
	} {
		resp, body := requestBytes(t, redirectClient, http.MethodGet, stack.http.URL+traversal, nil, nil)
		if resp.StatusCode == 200 {
			t.Fatalf("traversal %s unexpectedly returned 200", traversal)
		}
		if strings.Contains(string(body), "def ") || strings.Contains(string(body), "package main") {
			t.Fatalf("traversal leaked source: %s", traversal)
		}
	}
}

func TestAPIRequiresBearerToken(t *testing.T) {
	stack := newTestStack(t, nil)
	for _, headers := range []map[string]string{
		nil,
		{"Authorization": "Bearer wrong"},
		{"Authorization": "Basic abc"},
	} {
		resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/info", headers, nil)
		if resp.StatusCode != 401 {
			t.Fatalf("headers %v: status = %d", headers, resp.StatusCode)
		}
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/info", authHeaders, nil); resp.StatusCode != 200 {
		t.Fatalf("valid auth status = %d", resp.StatusCode)
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/info", map[string]string{"Authorization": "bearer " + testAdminToken}, nil); resp.StatusCode != 200 {
		t.Fatalf("lowercase bearer status = %d", resp.StatusCode)
	}
}

func TestAPIInfoReportsSettingsAndRuntime(t *testing.T) {
	stack := newTestStack(t, nil)
	resp, data := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/info", authHeaders, nil)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var info map[string]interface{}
	decodeBody(t, data, &info)
	if info["name"] != stack.settings.AppName || info["version"] != Version {
		t.Fatalf("info = %v", info)
	}
	if info["docker_available"] != true || info["docker_error"] != nil {
		t.Fatalf("docker info = %v", info)
	}
	if info["runtime_image"] != *stack.settings.RuntimeImage || info["runtime_network"] != "test-net" || info["data_dir"] != stack.settings.DataDir {
		t.Fatalf("runtime info = %v", info)
	}
	defaults := info["defaults"].(map[string]interface{})
	if defaults["url"] != stack.settings.DefaultURL || defaults["width"].(float64) != 1920 || defaults["height"].(float64) != 1080 ||
		defaults["locale"] != "en-US" || defaults["timezone"] != nil {
		t.Fatalf("defaults = %v", defaults)
	}
	settingsMap := info["settings"].(map[string]interface{})
	if settingsMap["default_width"].(float64) != 1920 || settingsMap["dark_mode"] != true {
		t.Fatalf("settings = %v", settingsMap)
	}
	stack.runtime.availableResult = false
	stack.runtime.availableError = "daemon unreachable"
	_, data = requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/info", authHeaders, nil)
	decodeBody(t, data, &info)
	if info["docker_available"] != false || info["docker_error"] != "daemon unreachable" {
		t.Fatalf("failed info = %v", info)
	}
}

func TestSandboxCreateListGetUpdateDelete(t *testing.T) {
	stack := newTestStack(t, nil)
	created := createSandboxHTTP(t, stack, map[string]interface{}{
		"name": "Demo", "url": "https://example.org", "width": 1280, "height": 720,
		"locale": "zh-CN", "timezone": "Asia/Shanghai", "http_proxy": "http://proxy:8080",
	})
	if created.Status != "running" || created.Name != "Demo" || created.URL != "https://example.org" ||
		created.Width != 1280 || created.Height != 720 || created.Locale == nil || *created.Locale != "zh-CN" ||
		created.Timezone == nil || *created.Timezone != "Asia/Shanghai" || created.HTTPProxy == nil || *created.HTTPProxy != "http://proxy:8080" {
		t.Fatalf("created = %+v", created)
	}
	if len(stack.runtime.createCalls) != 1 {
		t.Fatalf("create calls = %d", len(stack.runtime.createCalls))
	}
	resp, data := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes", authHeaders, nil)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var list struct {
		Sandboxes []store.Sandbox `json:"sandboxes"`
	}
	decodeBody(t, data, &list)
	if len(list.Sandboxes) != 1 || list.Sandboxes[0].ID != created.ID {
		t.Fatalf("list = %+v", list)
	}
	resp, data = requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/demo", authHeaders, nil)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var byName store.Sandbox
	decodeBody(t, data, &byName)
	if byName.ID != created.ID {
		t.Fatalf("by name = %+v", byName)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/missing", authHeaders, nil); resp.StatusCode != 404 {
		t.Fatalf("missing status = %d", resp.StatusCode)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/sandboxes/"+created.ID, authHeaders, map[string]interface{}{
		"name": "Renamed", "url": "https://two.example", "locale": "en-GB", "timezone": "",
		"http_proxy": "http://proxy2:8080", "https_proxy": "", "no_proxy": "",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("patch status=%d body=%s", resp.StatusCode, data)
	}
	var updated store.Sandbox
	decodeBody(t, data, &updated)
	if updated.Name != "Renamed" || updated.URL != "https://two.example" || updated.Locale == nil || *updated.Locale != "en-GB" ||
		updated.Timezone != nil || updated.HTTPProxy == nil || *updated.HTTPProxy != "http://proxy2:8080" || updated.HTTPSProxy != nil || updated.NoProxy != nil {
		t.Fatalf("updated = %+v", updated)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/sandboxes/"+created.ID, authHeaders, map[string]interface{}{"name": "  "})
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	decodeBody(t, data, &updated)
	if updated.Name != "Renamed" {
		t.Fatalf("blank patch changed name: %+v", updated)
	}
	createSandboxHTTP(t, stack, map[string]interface{}{"name": "Other"})
	resp, _ = requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/sandboxes/"+created.ID, authHeaders, map[string]interface{}{"name": "OTHER"})
	if resp.StatusCode != 409 {
		t.Fatalf("conflict status = %d", resp.StatusCode)
	}
	resp, _ = requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/sandboxes/"+created.ID, authHeaders, map[string]interface{}{"name": "bad name"})
	if resp.StatusCode != 400 {
		t.Fatalf("invalid name status = %d", resp.StatusCode)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/sandboxes/missing", authHeaders, map[string]interface{}{"name": "x"}); resp.StatusCode != 404 {
		t.Fatalf("missing patch status = %d", resp.StatusCode)
	}
	resp, data = requestBytes(t, stack.client, http.MethodDelete, stack.http.URL+"/api/sandboxes/"+created.ID, authHeaders, nil)
	if resp.StatusCode != 204 || len(data) != 0 {
		t.Fatalf("delete status=%d body=%q", resp.StatusCode, data)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+created.ID, authHeaders, nil); resp.StatusCode != 404 {
		t.Fatalf("deleted get status = %d", resp.StatusCode)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodDelete, stack.http.URL+"/api/sandboxes/"+created.ID, authHeaders, nil); resp.StatusCode != 404 {
		t.Fatalf("deleted delete status = %d", resp.StatusCode)
	}
}

func TestSandboxValidationAndDefaults(t *testing.T) {
	stack := newTestStack(t, nil)
	def := createSandboxHTTP(t, stack, map[string]interface{}{})
	if def.Name != "sandbox-"+strings.TrimPrefix(def.ID, "sb_") || def.URL != stack.settings.DefaultURL ||
		def.Width != stack.settings.DefaultWidth || def.Height != stack.settings.DefaultHeight ||
		def.Locale == nil || *def.Locale != stack.settings.DefaultLocale {
		t.Fatalf("defaults = %+v", def)
	}
	blank := createSandboxHTTP(t, stack, map[string]interface{}{"name": ""})
	if !strings.HasPrefix(blank.Name, "sandbox-") {
		t.Fatalf("blank name = %q", blank.Name)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes", authHeaders, map[string]interface{}{"name": def.Name}); resp.StatusCode != 409 {
		t.Fatalf("duplicate status = %d", resp.StatusCode)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes", authHeaders, map[string]interface{}{"name": "bad name"}); resp.StatusCode != 400 {
		t.Fatalf("bad name status = %d", resp.StatusCode)
	}
	for _, bad := range []map[string]interface{}{
		{"width": 100}, {"height": 100}, {"name": strings.Repeat("x", 64)},
	} {
		if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes", authHeaders, bad); resp.StatusCode != 422 {
			t.Errorf("payload %v status = %d", bad, resp.StatusCode)
		}
	}
}

func TestSandboxStartStopRestartAndErrorHandling(t *testing.T) {
	stack := newTestStack(t, nil)
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "lifecycle"})
	workspace := stack.settings.SandboxWorkspaceDir(created.ID)
	if err := os.WriteFile(filepath.Join(workspace, "uploads", "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	resp, data := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+created.ID+"/stop", authHeaders, nil)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var stopped store.Sandbox
	decodeBody(t, data, &stopped)
	if stopped.Status != "stopped" || stopped.Host != nil || stopped.ContainerID != nil {
		t.Fatalf("stopped = %+v", stopped)
	}
	if content, _ := os.ReadFile(filepath.Join(workspace, "uploads", "keep.txt")); string(content) != "keep" {
		t.Fatal("workspace not preserved")
	}
	resp, _ = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+created.ID+"/stop", authHeaders, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("repeat stop status = %d", resp.StatusCode)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+created.ID+"/start", authHeaders, nil)
	var started store.Sandbox
	decodeBody(t, data, &started)
	if resp.StatusCode != 200 || started.Status != "running" || started.ContainerID == nil || created.ContainerID == nil || *started.ContainerID == *created.ContainerID {
		t.Fatalf("started = %+v status=%d", started, resp.StatusCode)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+created.ID+"/start", authHeaders, nil)
	var again store.Sandbox
	decodeBody(t, data, &again)
	if *again.ContainerID != *started.ContainerID {
		t.Fatalf("running start changed container: %+v", again)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+created.ID+"/restart", authHeaders, nil)
	var restarted store.Sandbox
	decodeBody(t, data, &restarted)
	if resp.StatusCode != 200 || restarted.Status != "running" || *restarted.ContainerID == *started.ContainerID {
		t.Fatalf("restarted = %+v", restarted)
	}
	stack.runtime.waitError = &runtime.ErrorWithLogs{Message: "CDP timeout"}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes", authHeaders, map[string]interface{}{"name": "broken"})
	if resp.StatusCode != 502 || errorDetail(t, data) != "failed to start sandbox: CDP timeout" {
		t.Fatalf("broken status=%d body=%s", resp.StatusCode, data)
	}
	resp, data = requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/broken", authHeaders, nil)
	var record store.Sandbox
	decodeBody(t, data, &record)
	if record.Status != "error" || record.Error == nil || !strings.Contains(*record.Error, "CDP timeout") {
		t.Fatalf("record = %+v", record)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/broken/start", authHeaders, nil); resp.StatusCode != 502 {
		t.Fatalf("broken start status = %d", resp.StatusCode)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/broken/restart", authHeaders, nil); resp.StatusCode != 502 {
		t.Fatalf("broken restart status = %d", resp.StatusCode)
	}
	for _, action := range []string{"stop", "start", "restart"} {
		if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/missing/"+action, authHeaders, nil); resp.StatusCode != 404 {
			t.Errorf("missing %s status = %d", action, resp.StatusCode)
		}
	}
}

func TestLogsEndpoint(t *testing.T) {
	stack := newTestStack(t, nil)
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "logs"})
	resp, data := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+created.ID+"/logs?tail=7", authHeaders, nil)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var payload map[string]string
	decodeBody(t, data, &payload)
	if payload["logs"] != "runtime logs" || stack.runtime.logsTail != 7 {
		t.Fatalf("logs=%v tail=%d", payload, stack.runtime.logsTail)
	}
	for _, badTail := range []string{"0", "2001", "abc"} {
		if resp, _ := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+created.ID+"/logs?tail="+badTail, authHeaders, nil); resp.StatusCode != 422 {
			t.Errorf("tail %s status = %d", badTail, resp.StatusCode)
		}
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/missing/logs", authHeaders, nil); resp.StatusCode != 404 {
		t.Fatalf("missing logs status = %d", resp.StatusCode)
	}
}

func TestBrowserInfoEndpoint(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"Browser": "Chrome/120", "Protocol-Version": "1.3"})
		case "/json/list":
			_ = json.NewEncoder(w).Encode([]interface{}{map[string]interface{}{"id": "p1", "title": "First", "url": "https://one.example", "type": "page"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	parsed, _ := url.Parse(upstream.URL)
	port, _ := strconv.Atoi(parsed.Port())
	stack := newTestStack(t, func(s *config.Settings) {
		s.CDPPort = port
	})
	stack.runtime.host = "127.0.0.1"
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "info"})
	if resp, _ := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/missing/browser/info", authHeaders, nil); resp.StatusCode != 404 {
		t.Fatalf("missing info status = %d", resp.StatusCode)
	}
	resp, data := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+created.ID+"/browser/info", authHeaders, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("info status=%d body=%s", resp.StatusCode, data)
	}
	var info map[string]interface{}
	decodeBody(t, data, &info)
	if info["sandbox_id"] != created.ID || info["browser_version"] != "Chrome/120" || info["protocol_version"] != "1.3" {
		t.Fatalf("info = %v", info)
	}
	pages := info["pages"].([]interface{})
	if len(pages) != 1 || pages[0].(map[string]interface{})["id"] != "p1" {
		t.Fatalf("pages = %v", pages)
	}
}

func TestBrowserControlEndpointsAndErrorMapping(t *testing.T) {
	stack := newTestStack(t, nil)
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "browser"})
	id := created.ID
	resp, data := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/browser/navigate", authHeaders, map[string]interface{}{"url": "https://example.org"})
	if resp.StatusCode != 200 {
		t.Fatalf("navigate status=%d body=%s", resp.StatusCode, data)
	}
	var nav map[string]interface{}
	decodeBody(t, data, &nav)
	if nav["ok"] != true || nav["result"].(map[string]interface{})["frameId"] != "frame-1" {
		t.Fatalf("navigate = %v", nav)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/browser/actions", authHeaders, map[string]interface{}{
		"actions":           []interface{}{map[string]interface{}{"type": "reload"}, map[string]interface{}{"type": "wait", "ms": 10}},
		"continue_on_error": true,
	}); resp.StatusCode != 200 {
		t.Fatalf("actions status = %d", resp.StatusCode)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/browser/command", authHeaders, map[string]interface{}{
		"method": "Runtime.evaluate", "params": map[string]interface{}{"expression": "1"},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("command status=%d body=%s", resp.StatusCode, data)
	}
	var cmd map[string]interface{}
	decodeBody(t, data, &cmd)
	if cmd["result"].(map[string]interface{})["value"] != "Runtime.evaluate" {
		t.Fatalf("command = %v", cmd)
	}
	if len(stack.cdp.calls) < 3 {
		t.Fatalf("cdp calls = %+v", stack.cdp.calls)
	}
	actionCall := stack.cdp.calls[1]
	if actionCall.method != "actions" || len(actionCall.actions) != 2 || actionCall.actions[0].Type != "reload" || !actionCall.cont {
		t.Fatalf("action call = %+v", actionCall)
	}
	stack.cdp.navigateErr = errors.New("browser down")
	stack.cdp.actionsErr = &runtime.ErrorWithLogs{Message: "actions failed"}
	stack.cdp.commandErr = errors.New("command failed")
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/browser/navigate", authHeaders, map[string]interface{}{"url": "https://example.org"})
	if resp.StatusCode != 502 || !strings.Contains(errorDetail(t, data), "navigate failed: browser down") {
		t.Fatalf("navigate error status=%d body=%s", resp.StatusCode, data)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/browser/actions", authHeaders, map[string]interface{}{"actions": []interface{}{map[string]interface{}{"type": "reload"}}})
	if resp.StatusCode != 502 || !strings.Contains(errorDetail(t, data), "browser actions failed: actions failed") {
		t.Fatalf("actions error status=%d body=%s", resp.StatusCode, data)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/browser/command", authHeaders, map[string]interface{}{"method": "Page.enable"})
	if resp.StatusCode != 502 || !strings.Contains(errorDetail(t, data), "browser command failed: command failed") {
		t.Fatalf("command error status=%d body=%s", resp.StatusCode, data)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/stop", authHeaders, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/browser/navigate", authHeaders, map[string]interface{}{"url": "https://example.org"}); resp.StatusCode != 409 {
		t.Fatalf("stopped navigate status = %d", resp.StatusCode)
	}
}

func TestBrowserScreenshotEndpoints(t *testing.T) {
	stack := newTestStack(t, nil)
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "screenshots"})
	id := created.ID
	resp, data := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/browser/screenshot?type=page&format=png", authHeaders, nil)
	if resp.StatusCode != 200 || string(data) != "page-png" || resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("page screenshot status=%d type=%q data=%q", resp.StatusCode, resp.Header.Get("Content-Type"), data)
	}
	resp, _ = requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/browser/screenshot?type=page&format=jpeg&quality=35", authHeaders, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/jpeg" {
		t.Fatalf("jpeg screenshot status=%d type=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if stack.cdp.calls[len(stack.cdp.calls)-1].format != "jpeg" || stack.cdp.calls[len(stack.cdp.calls)-1].quality != 35 {
		t.Fatalf("jpeg call = %+v", stack.cdp.calls[len(stack.cdp.calls)-1])
	}
	resp, data = requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/browser/screenshot?type=window&format=png", authHeaders, nil)
	if resp.StatusCode != 200 || string(data) != string(stack.runtime.windowBytes) || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("window screenshot status=%d data=%q", resp.StatusCode, data)
	}
	resp, _ = requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/browser/screenshot?type=window&format=jpeg", authHeaders, nil)
	if resp.StatusCode != 422 {
		t.Fatalf("bad window status = %d", resp.StatusCode)
	}
	stack.runtime.windowError = &runtime.ErrorWithLogs{Message: "scrot failed"}
	resp, data = requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/browser/screenshot?type=window", authHeaders, nil)
	if resp.StatusCode != 502 || !strings.Contains(errorDetail(t, data), "screenshot failed: scrot failed") {
		t.Fatalf("window error status=%d body=%s", resp.StatusCode, data)
	}
	stack.cdp.screenshotErr = errors.New("cdp screenshot failed")
	resp, data = requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/browser/screenshot?type=page", authHeaders, nil)
	if resp.StatusCode != 502 || !strings.Contains(errorDetail(t, data), "screenshot failed: cdp screenshot failed") {
		t.Fatalf("page error status=%d body=%s", resp.StatusCode, data)
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/missing/browser/screenshot", authHeaders, nil); resp.StatusCode != 404 {
		t.Fatalf("missing screenshot status = %d", resp.StatusCode)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/stop", authHeaders, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/browser/screenshot", authHeaders, nil); resp.StatusCode != 409 {
		t.Fatalf("stopped screenshot status = %d", resp.StatusCode)
	}
}

func TestFilesEndpointsAndUploadLimit(t *testing.T) {
	stack := newTestStack(t, nil)
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "files"})
	id := created.ID
	workspace := stack.settings.SandboxWorkspaceDir(id)
	resp, data := requestBytes(t, stack.client, http.MethodPut, stack.http.URL+"/api/sandboxes/"+id+"/files/uploads/hello.txt", authHeaders, []byte("hello world"))
	if resp.StatusCode != 200 {
		t.Fatalf("upload status=%d body=%s", resp.StatusCode, data)
	}
	var uploaded map[string]interface{}
	decodeBody(t, data, &uploaded)
	if uploaded["path"] != "uploads/hello.txt" || uploaded["size"].(float64) != 11 {
		t.Fatalf("upload = %v", uploaded)
	}
	if content, _ := os.ReadFile(filepath.Join(workspace, "uploads", "hello.txt")); string(content) != "hello world" {
		t.Fatal("upload content mismatch")
	}
	resp, data = requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/files", authHeaders, nil)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var listingMap struct {
		Path    string                   `json:"path"`
		Entries []map[string]interface{} `json:"entries"`
	}
	decodeBody(t, data, &listingMap)
	if listingMap.Path != "" || len(listingMap.Entries) != 2 || listingMap.Entries[0]["name"] != "downloads" || listingMap.Entries[1]["name"] != "uploads" {
		t.Fatalf("root listing = %+v", listingMap)
	}
	resp, data = requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/files?path=uploads", authHeaders, nil)
	decodeBody(t, data, &listingMap)
	if resp.StatusCode != 200 || listingMap.Path != "uploads" || listingMap.Entries[0]["name"] != "hello.txt" {
		t.Fatalf("uploads listing = %+v", listingMap)
	}
	resp, data = requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/api/sandboxes/"+id+"/files/uploads/hello.txt", authHeaders, nil)
	if resp.StatusCode != 200 || string(data) != "hello world" || !strings.Contains(resp.Header.Get("Content-Disposition"), "hello.txt") {
		t.Fatalf("download status=%d disposition=%q data=%q", resp.StatusCode, resp.Header.Get("Content-Disposition"), data)
	}
	resp, data = requestBytes(t, stack.client, http.MethodPut, stack.http.URL+"/api/sandboxes/"+id+"/files/uploads/big.bin", authHeaders, bytes.Repeat([]byte("x"), stack.settings.MaxUploadBytes+1))
	if resp.StatusCode != 413 || !strings.Contains(errorDetail(t, data), "upload limit") {
		t.Fatalf("upload limit status=%d body=%s", resp.StatusCode, data)
	}
	checks := []struct {
		method string
		path   string
		status int
	}{
		{http.MethodGet, "/api/sandboxes/" + id + "/files?path=missing", 404},
		{http.MethodGet, "/api/sandboxes/" + id + "/files?path=uploads/hello.txt", 400},
		{http.MethodGet, "/api/sandboxes/" + id + "/files/uploads/missing.txt", 404},
		{http.MethodGet, "/api/sandboxes/" + id + "/files/uploads", 400},
	}
	for _, check := range checks {
		resp, _ := requestBytes(t, stack.client, check.method, stack.http.URL+check.path, authHeaders, nil)
		if resp.StatusCode != check.status {
			t.Errorf("%s %s status=%d want %d", check.method, check.path, resp.StatusCode, check.status)
		}
	}
	escape := filepath.Join(stack.settings.DataDir, "sandboxes", "escape.txt")
	resp, _ = requestBytes(t, stack.client, http.MethodPut, stack.http.URL+"/api/sandboxes/"+id+"/files/%2e%2e%2f%2e%2e%2fescape.txt", authHeaders, []byte("escape"))
	if resp.StatusCode != 400 && resp.StatusCode != 404 {
		t.Fatalf("traversal status = %d", resp.StatusCode)
	}
	if _, err := os.Stat(escape); !os.IsNotExist(err) {
		t.Fatal("traversal wrote outside workspace")
	}
	resp, data = requestBytes(t, stack.client, http.MethodDelete, stack.http.URL+"/api/sandboxes/"+id+"/files/uploads/hello.txt", authHeaders, nil)
	if resp.StatusCode != 204 || len(data) != 0 {
		t.Fatalf("delete file status=%d body=%q", resp.StatusCode, data)
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodDelete, stack.http.URL+"/api/sandboxes/"+id+"/files/uploads/hello.txt", authHeaders, nil); resp.StatusCode != 404 {
		t.Fatalf("repeat delete status = %d", resp.StatusCode)
	}
}

func TestCDPAndSessionTicketEndpoints(t *testing.T) {
	stack := newTestStack(t, nil)
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "tickets"})
	id := created.ID
	resp, data := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/cdp/ticket", authHeaders, map[string]interface{}{})
	if resp.StatusCode != 200 {
		t.Fatalf("cdp ticket status=%d body=%s", resp.StatusCode, data)
	}
	var cdpTicket map[string]interface{}
	_ = json.Unmarshal(data, &cdpTicket)
	if cdpTicket["sandbox_id"] != id {
		t.Fatalf("cdp ticket = %v", cdpTicket)
	}
	cdpURL := cdpTicket["cdp_url"].(string)
	if !strings.HasPrefix(cdpURL, "ws://"+strings.TrimPrefix(stack.http.URL, "http://")+"/api/sandboxes/"+id+"/cdp/browser?ticket=") {
		t.Fatalf("cdp_url = %q", cdpURL)
	}
	payload, err := tickets.VerifyTicket(testTicketSecret, cdpTicket["ticket"].(string), id, "cdp")
	if err != nil {
		t.Fatal(err)
	}
	if payload["kind"] != "cdp" || payload["exp"].(int64) != int64(cdpTicket["expires_at"].(float64)) {
		t.Fatalf("cdp payload = %v", payload)
	}
	delta := payload["exp"].(int64) - payload["iat"].(int64)
	if delta < 31535990 || delta > 31536000 {
		t.Fatalf("default ttl delta = %d", delta)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/cdp/ticket", authHeaders, map[string]interface{}{"ttl_sec": 60})
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var custom map[string]interface{}
	_ = json.Unmarshal(data, &custom)
	customPayload, _ := tickets.VerifyTicket(testTicketSecret, custom["ticket"].(string), id, "cdp")
	if got := customPayload["exp"].(int64) - customPayload["iat"].(int64); got < 55 || got > 60 {
		t.Fatalf("custom ttl delta = %d", got)
	}
	for _, badTTL := range []int{29, 31536001} {
		if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/cdp/ticket", authHeaders, map[string]interface{}{"ttl_sec": badTTL}); resp.StatusCode != 422 {
			t.Errorf("bad cdp ttl %d status = %d", badTTL, resp.StatusCode)
		}
	}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/session/ticket", authHeaders, map[string]interface{}{})
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var sessionTicket map[string]interface{}
	_ = json.Unmarshal(data, &sessionTicket)
	if sessionTicket["sandbox_id"] != id || !strings.HasPrefix(sessionTicket["session_url"].(string), stack.http.URL+"/session/"+id+"?ticket=") {
		t.Fatalf("session ticket = %v", sessionTicket)
	}
	sessionPayload, err := tickets.VerifyTicket(testTicketSecret, sessionTicket["ticket"].(string), id, "session")
	if err != nil || sessionPayload["kind"] != "session" {
		t.Fatalf("session payload err=%v payload=%v", err, sessionPayload)
	}
	if got := sessionPayload["exp"].(int64) - sessionPayload["iat"].(int64); got < 115 || got > 120 {
		t.Fatalf("session ttl delta = %d", got)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/session/ticket", authHeaders, map[string]interface{}{"ttl_sec": 30}); resp.StatusCode != 200 {
		t.Fatalf("custom session ttl status = %d", resp.StatusCode)
	}
	for _, badTTL := range []int{29, 3601} {
		if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/session/ticket", authHeaders, map[string]interface{}{"ttl_sec": badTTL}); resp.StatusCode != 422 {
			t.Errorf("bad session ttl %d status = %d", badTTL, resp.StatusCode)
		}
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/stop", authHeaders, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	for _, endpoint := range []string{"cdp", "session"} {
		if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/"+endpoint+"/ticket", authHeaders, map[string]interface{}{}); resp.StatusCode != 409 {
			t.Errorf("stopped %s ticket status = %d", endpoint, resp.StatusCode)
		}
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/missing/cdp/ticket", authHeaders, map[string]interface{}{}); resp.StatusCode != 404 {
		t.Fatalf("missing ticket status = %d", resp.StatusCode)
	}
}

func TestSessionEntryRedirectsWithCorrectNoVNCWebSocketPath(t *testing.T) {
	stack := newTestStack(t, nil)
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "novnc"})
	id := created.ID
	resp, data := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/session/ticket", authHeaders, map[string]interface{}{})
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var ticketPayload map[string]interface{}
	decodeBody(t, data, &ticketPayload)
	ticket := ticketPayload["ticket"].(string)
	resp, _ = requestBytes(t, noRedirect(stack.client), http.MethodGet, stack.http.URL+"/session/"+id+"?ticket="+url.QueryEscape(ticket), nil, nil)
	if resp.StatusCode != 302 {
		t.Fatalf("session entry status=%d", resp.StatusCode)
	}
	location := resp.Header.Get("Location")
	want := "/session/" + id + "/vnc.html?autoconnect=true&resize=scale&reconnect=true&reconnect_delay=1500&path=session/" + id + "/websockify&bell=off"
	if location != want {
		t.Fatalf("location = %q, want %q", location, want)
	}
	if strings.Contains(location, "path=websockify") {
		t.Fatal("bad noVNC websocket path")
	}
	var sessionCookie *http.Cookie
	for _, cookie := range resp.Cookies() {
		if cookie.Name == SessionCookie {
			sessionCookie = cookie
		}
	}
	if sessionCookie == nil {
		t.Fatal("missing session cookie")
	}
	if sessionCookie.Path != "/session/"+id || sessionCookie.SameSite != http.SameSiteLaxMode || !sessionCookie.HttpOnly || sessionCookie.Secure {
		t.Fatalf("cookie = %+v", sessionCookie)
	}
	payload, err := tickets.VerifyTicket(testTicketSecret, sessionCookie.Value, id, "session_cookie")
	if err != nil || payload["kind"] != "session_cookie" {
		t.Fatalf("cookie ticket err=%v payload=%v", err, payload)
	}
	if resp, _ := requestBytes(t, noRedirect(stack.client), http.MethodGet, stack.http.URL+"/session/"+id+"/", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("trailing slash no ticket status=%d", resp.StatusCode)
	}
	if resp, _ := requestBytes(t, noRedirect(stack.client), http.MethodGet, stack.http.URL+"/session/"+id+"?ticket=bad", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("bad ticket status=%d", resp.StatusCode)
	}
	if resp, _ := requestBytes(t, noRedirect(stack.client), http.MethodGet, stack.http.URL+"/session/missing?ticket=bad", nil, nil); resp.StatusCode != 404 {
		t.Fatalf("missing session status=%d", resp.StatusCode)
	}
}

func TestSessionEntryUsesPublicURLAndSecureCookie(t *testing.T) {
	publicURL := "https://browser.example.com/"
	stack := newTestStack(t, func(s *config.Settings) {
		s.PublicURL = &publicURL
	})
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "https"})
	id := created.ID
	_, data := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/cdp/ticket", authHeaders, map[string]interface{}{})
	var cdpTicket map[string]interface{}
	decodeBody(t, data, &cdpTicket)
	if !strings.HasPrefix(cdpTicket["cdp_url"].(string), "wss://browser.example.com/api/sandboxes/"+id+"/cdp/browser?ticket=") {
		t.Fatalf("cdp_url = %v", cdpTicket["cdp_url"])
	}
	_, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/session/ticket", authHeaders, map[string]interface{}{})
	var sessionTicket map[string]interface{}
	decodeBody(t, data, &sessionTicket)
	if !strings.HasPrefix(sessionTicket["session_url"].(string), "https://browser.example.com/session/"+id+"?ticket=") {
		t.Fatalf("session_url = %v", sessionTicket["session_url"])
	}
	resp, _ := requestBytes(t, noRedirect(stack.client), http.MethodGet, stack.http.URL+"/session/"+id+"?ticket="+url.QueryEscape(sessionTicket["ticket"].(string)), nil, nil)
	if resp.StatusCode != 302 {
		t.Fatalf("entry status=%d", resp.StatusCode)
	}
	header := resp.Header.Get("Set-Cookie")
	if !strings.Contains(strings.ToLower(header), "secure") || !strings.Contains(strings.ToLower(header), "path=/session/"+id) {
		t.Fatalf("set-cookie = %q", header)
	}
	if !strings.Contains(resp.Header.Get("Location"), "path=session/"+id+"/websockify&bell=off") {
		t.Fatalf("location = %q", resp.Header.Get("Location"))
	}
}

func TestSessionAssetProxy(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vnc.html" {
			if r.URL.Query().Get("autoconnect") != "true" || !strings.HasSuffix(r.URL.Query().Get("path"), "/websockify") {
				http.Error(w, "bad query", 400)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html>vnc</html>"))
			return
		}
		if r.URL.Path == "/app/ui.js" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte("missing"))
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	parsed, _ := url.Parse(upstream.URL)
	port, _ := strconv.Atoi(parsed.Port())
	stack := newTestStack(t, func(s *config.Settings) {
		s.SessionPort = port
	})
	stack.runtime.host = "127.0.0.1"
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "assets"})
	id := created.ID
	cookieToken, _ := tickets.IssueTicket(testTicketSecret, id, "session_cookie", 60, "admin")
	headers := map[string]string{"Cookie": SessionCookie + "=" + cookieToken}
	resp, data := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/session/"+id+"/vnc.html?autoconnect=true&path=session/"+id+"/websockify", headers, nil)
	if resp.StatusCode != 200 || string(data) != "<html>vnc</html>" || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("asset status=%d type=%q cache=%q data=%q", resp.StatusCode, resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"), data)
	}
	resp, data = requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/session/"+id+"/app/ui.js", headers, nil)
	if resp.StatusCode != 404 || string(data) != "missing" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("404 asset status=%d data=%q", resp.StatusCode, data)
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/session/"+id+"/vnc.html", nil, nil); resp.StatusCode != 401 {
		t.Fatalf("no cookie status=%d", resp.StatusCode)
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/session/"+id+"/vnc.html", map[string]string{"Cookie": SessionCookie + "=bad"}, nil); resp.StatusCode != 401 {
		t.Fatalf("bad cookie status=%d", resp.StatusCode)
	}
	upstream.Close()
	resp, data = requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/session/"+id+"/vnc.html", headers, nil)
	if resp.StatusCode != 502 || errorDetail(t, data) != "session proxy unavailable" {
		t.Fatalf("upstream error status=%d body=%s", resp.StatusCode, data)
	}
	if resp, _ := requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+id+"/stop", authHeaders, nil); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := requestBytes(t, stack.client, http.MethodGet, stack.http.URL+"/session/"+id+"/vnc.html", headers, nil); resp.StatusCode != 409 {
		t.Fatalf("stopped asset status=%d", resp.StatusCode)
	}
}

func TestSettingsEndpointsPersistenceAndReset(t *testing.T) {
	stack := newTestStack(t, nil)
	resp, data := requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/settings", authHeaders, nil)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var current struct {
		Settings map[string]interface{} `json:"settings"`
	}
	decodeBody(t, data, &current)
	if current.Settings["default_width"].(float64) != 1920 || current.Settings["dark_mode"] != true {
		t.Fatalf("settings = %v", current.Settings)
	}
	if extensions, ok := current.Settings["extension_ids"].([]interface{}); !ok || len(extensions) != 0 {
		t.Fatalf("default extension_ids = %#v", current.Settings["extension_ids"])
	}
	if current.Settings["public_url"] != nil {
		t.Fatalf("default public_url = %#v", current.Settings["public_url"])
	}
	for _, secretKey := range []string{"admin_token", "ticket_secret"} {
		if _, ok := current.Settings[secretKey]; ok {
			t.Fatalf("secret leaked: %s", secretKey)
		}
	}
	if current.Settings["admin_token_default"] != false || current.Settings["ticket_secret_is_generated"] != false {
		t.Fatalf("flags = %v", current.Settings)
	}
	update := map[string]interface{}{
		"public_url":  " https://public.example.com/ ",
		"default_url": "https://dark.example", "default_width": 1600, "default_height": 900,
		"default_locale": "fr-FR", "default_timezone": " Europe/Paris ", "dark_mode": false,
		"runtime_gpu": true, "extension_ids": []string{"DDKJIAHEJLHFCAFBDDMGIAHCPHECMPFH", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}, "ticket_ttl_sec": 7200, "session_cookie_ttl_sec": 600,
		"max_upload_bytes": 2048, "start_timeout_sec": 12, "reconcile_interval_sec": 30,
	}
	resp, data = requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/settings", authHeaders, update)
	if resp.StatusCode != 200 {
		t.Fatalf("patch settings status=%d body=%s", resp.StatusCode, data)
	}
	decodeBody(t, data, &current)
	if current.Settings["default_url"] != "https://dark.example" || current.Settings["default_timezone"] != "Europe/Paris" ||
		current.Settings["dark_mode"] != false || current.Settings["runtime_gpu"] != true || current.Settings["max_upload_bytes"].(float64) != 2048 {
		t.Fatalf("updated settings = %v", current.Settings)
	}
	extensions, ok := current.Settings["extension_ids"].([]interface{})
	if !ok || len(extensions) != 2 || extensions[0] != "ddkjiahejlhfcafbddmgiahcphecmpfh" || extensions[1] != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("updated extensions = %#v", current.Settings["extension_ids"])
	}
	if current.Settings["public_url"] != "https://public.example.com" {
		t.Fatalf("updated public_url = %#v", current.Settings["public_url"])
	}
	effectiveSettings := stack.server.Settings()
	if effectiveSettings.DefaultWidth != 1600 || stack.server.Manager().Settings().MaxUploadBytes != 2048 ||
		effectiveSettings.PublicURL == nil || *effectiveSettings.PublicURL != "https://public.example.com" {
		t.Fatalf("holder not updated: %+v", effectiveSettings)
	}
	settingsFile := stack.settings.DataDir + "/settings.json"
	fileData, err := os.ReadFile(settingsFile)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]interface{}
	decodeBody(t, fileData, &stored)
	storedSettings := stored["settings"].(map[string]interface{})
	if stored["version"].(float64) != 1 || storedSettings["default_url"] != "https://dark.example" || storedSettings["default_timezone"] != "Europe/Paris" ||
		storedSettings["public_url"] != "https://public.example.com" {
		t.Fatalf("stored = %v", stored)
	}
	created := createSandboxHTTP(t, stack, map[string]interface{}{"name": "configured"})
	if created.URL != "https://dark.example" || created.Width != 1600 || created.Height != 900 || created.Locale == nil || *created.Locale != "fr-FR" ||
		created.Timezone == nil || *created.Timezone != "Europe/Paris" {
		t.Fatalf("created with overrides = %+v", created)
	}
	_, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/sandboxes/"+created.ID+"/cdp/ticket", authHeaders, map[string]interface{}{})
	var ticketPayload map[string]interface{}
	decodeBody(t, data, &ticketPayload)
	payload, err := tickets.VerifyTicket(testTicketSecret, ticketPayload["ticket"].(string), created.ID, "cdp")
	if err != nil {
		t.Fatal(err)
	}
	delta := payload["exp"].(int64) - payload["iat"].(int64)
	if delta < 7190 || delta > 7200 {
		t.Fatalf("ticket ttl delta = %d", delta)
	}
	if !strings.HasPrefix(ticketPayload["cdp_url"].(string), "wss://public.example.com/api/sandboxes/"+created.ID+"/cdp/browser?ticket=") {
		t.Fatalf("cdp_url = %v", ticketPayload["cdp_url"])
	}
	resp, _ = requestBytes(t, stack.client, http.MethodPut, stack.http.URL+"/api/sandboxes/"+created.ID+"/files/uploads/ok.txt", authHeaders, bytes.Repeat([]byte("x"), 100))
	if resp.StatusCode != 200 {
		t.Fatalf("small upload status = %d", resp.StatusCode)
	}
	resp, _ = requestBytes(t, stack.client, http.MethodPut, stack.http.URL+"/api/sandboxes/"+created.ID+"/files/uploads/big.txt", authHeaders, bytes.Repeat([]byte("x"), 3000))
	if resp.StatusCode != 413 {
		t.Fatalf("large upload status = %d", resp.StatusCode)
	}
	_, data = requestJSON(t, stack.client, http.MethodGet, stack.http.URL+"/api/info", authHeaders, nil)
	var info map[string]interface{}
	decodeBody(t, data, &info)
	if info["defaults"].(map[string]interface{})["width"].(float64) != 1600 || info["settings"].(map[string]interface{})["dark_mode"] != false {
		t.Fatalf("info = %v", info)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPost, stack.http.URL+"/api/settings/reset", authHeaders, map[string]interface{}{})
	if resp.StatusCode != 200 {
		t.Fatalf("reset status=%d body=%s", resp.StatusCode, data)
	}
	decodeBody(t, data, &current)
	if current.Settings["default_url"] != stack.settings.DefaultURL || current.Settings["default_width"].(float64) != 1920 || current.Settings["dark_mode"] != true {
		t.Fatalf("restored settings = %v", current.Settings)
	}
	if extensions, ok := current.Settings["extension_ids"].([]interface{}); !ok || len(extensions) != 0 {
		t.Fatalf("restored extension_ids = %#v", current.Settings["extension_ids"])
	}
	if current.Settings["public_url"] != nil {
		t.Fatalf("restored public_url = %#v", current.Settings["public_url"])
	}
	if stack.server.Settings().DataDir != stack.settings.DataDir {
		t.Fatalf("data dir changed on reset")
	}
	if _, err := os.Stat(settingsFile); !os.IsNotExist(err) {
		t.Fatalf("settings file should be removed: %v", err)
	}
}

func TestSettingsPartialUpdateAndValidation(t *testing.T) {
	stack := newTestStack(t, nil)
	resp, data := requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/settings", authHeaders, map[string]interface{}{
		"dark_mode": false, "default_timezone": "   ",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, data)
	}
	var current struct {
		Settings map[string]interface{} `json:"settings"`
	}
	decodeBody(t, data, &current)
	if current.Settings["dark_mode"] != false || current.Settings["default_timezone"] != nil ||
		current.Settings["default_url"] != stack.settings.DefaultURL || current.Settings["default_width"].(float64) != 1920 {
		t.Fatalf("settings = %v", current.Settings)
	}
	badPayloads := []map[string]interface{}{
		{"default_width": 319}, {"default_height": 2400}, {"default_locale": "x"},
		{"default_url": "   "}, {"max_upload_bytes": 0}, {"unknown_field": true},
		{"default_url": nil}, {"ticket_ttl_sec": 29}, {"dark_mode": nil},
		{"extension_ids": nil}, {"extension_ids": "ddkjiahejlhfcafbddmgiahcphecmpfh"}, {"extension_ids": []string{"bad-id"}},
		{"public_url": 123}, {"public_url": "ftp://browser.example.com"}, {"public_url": "not a url"},
	}
	for _, bad := range badPayloads {
		resp, _ := requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/settings", authHeaders, bad)
		if resp.StatusCode != 422 {
			t.Errorf("payload %v status = %d", bad, resp.StatusCode)
		}
	}
	resp, data = requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/settings", authHeaders, map[string]interface{}{
		"public_url": "https://ui.example.com/",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("public url patch status=%d body=%s", resp.StatusCode, data)
	}
	decodeBody(t, data, &current)
	if current.Settings["public_url"] != "https://ui.example.com" || current.Settings["dark_mode"] != false {
		t.Fatalf("public url settings = %v", current.Settings)
	}
	resp, data = requestJSON(t, stack.client, http.MethodPatch, stack.http.URL+"/api/settings", authHeaders, map[string]interface{}{
		"public_url": "   ",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("clear public url status=%d body=%s", resp.StatusCode, data)
	}
	decodeBody(t, data, &current)
	if current.Settings["public_url"] != nil || stack.server.Settings().PublicURL != nil {
		t.Fatalf("cleared public_url = %#v / %+v", current.Settings["public_url"], stack.server.Settings().PublicURL)
	}
}

func TestStartupAppliesPersistedOverridesAndWarns(t *testing.T) {
	settings := testSettings(t)
	path := filepath.Join(settings.DataDir, "settings.json")
	data, _ := json.Marshal(map[string]interface{}{
		"version": 1,
		"settings": map[string]interface{}{
			"public_url": "https://startup.example.com/", "default_url": "https://startup.example", "default_width": 1440, "default_height": 900, "dark_mode": false,
			"extension_ids": []string{"ddkjiahejlhfcafbddmgiahcphecmpfh"},
		},
	})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	app := New(settings, Options{Runtime: newFakeRuntime(settings), CDP: &fakeCDP{}})
	effective := app.Settings()
	if effective.PublicURL == nil || *effective.PublicURL != "https://startup.example.com" ||
		effective.DefaultURL != "https://startup.example" || effective.DefaultWidth != 1440 || effective.DarkMode ||
		len(effective.ExtensionIDs) != 1 || effective.ExtensionIDs[0] != "ddkjiahejlhfcafbddmgiahcphecmpfh" {
		t.Fatalf("effective settings = %+v", effective)
	}

	// Corrupt files are ignored.
	if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	app2 := New(settings, Options{Runtime: newFakeRuntime(settings), CDP: &fakeCDP{}})
	if app2.Settings().DefaultURL != settings.DefaultURL {
		t.Fatalf("corrupt file was not ignored: %+v", app2.Settings())
	}

	// Startup warnings for insecure defaults.
	hidden := testSettings(t)
	hidden.AdminToken = "dev-admin-token"
	hidden.TicketSecretIsGenerated = true
	warnApp := New(hidden, Options{Runtime: newFakeRuntime(hidden), CDP: &fakeCDP{}})
	var buffer bytes.Buffer
	oldWriter := log.Writer()
	log.SetOutput(&buffer)
	defer log.SetOutput(oldWriter)
	warnApp.Startup()
	logs := buffer.String()
	if !strings.Contains(logs, "insecure default") || !strings.Contains(logs, "BROWSER_TICKET_SECRET is not set") {
		t.Fatalf("missing warnings: %s", logs)
	}
}

func TestPublicBaseURLForwardedHeadersTrust(t *testing.T) {
	stack := newTestStack(t, nil)
	// RemoteAddr from httptest is 127.0.0.1, and trusted proxies is "*".
	// Directly exercise helper with a synthetic request.
	req := httptest.NewRequest(http.MethodGet, "http://internal:8000/api/info", nil)
	req.Host = "internal:8000"
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "proxy.example.com")
	req.RemoteAddr = "127.0.0.1:1234"
	if got := stack.server.publicBaseURL(req); got != "https://proxy.example.com" {
		t.Fatalf("publicBaseURL = %q", got)
	}
	if got := stack.server.wsBaseURL(req); got != "wss://proxy.example.com" {
		t.Fatalf("wsBaseURL = %q", got)
	}
	// Untrusted remote ignores forwarded headers.
	untrusted := newTestStack(t, func(s *config.Settings) { s.ForwardedAllowIPs = "10.0.0.1" })
	req.RemoteAddr = "192.0.2.10:1234"
	if got := untrusted.server.publicBaseURL(req); got != "http://internal:8000" {
		t.Fatalf("untrusted publicBaseURL = %q", got)
	}
}
