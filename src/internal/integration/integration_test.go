package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const defaultImage = "ghcr.io/cainiaocome/docker-browser:latest"

func runDocker(t *testing.T, args ...string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker %s: %v: %s", strings.Join(args, " "), err, output)
	}
	return nil
}

func containerLogs(t *testing.T, name string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	output, _ := exec.CommandContext(ctx, "docker", "logs", name).CombinedOutput()
	if len(output) > 4000 {
		output = output[len(output)-4000:]
	}
	return string(output)
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func requestBytes(client *http.Client, method, target string, headers map[string]string, body []byte, timeout time.Duration) (int, []byte, http.Header) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return 0, []byte(err.Error()), nil
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, []byte(err.Error()), nil
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, []byte(err.Error()), resp.Header
	}
	return resp.StatusCode, data, resp.Header
}

func requestJSON(client *http.Client, method, target string, headers map[string]string, body interface{}, timeout time.Duration) (interface{}, error) {
	var raw []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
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
	status, data, _ := requestBytes(client, method, target, merged, raw, timeout)
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("status %d: %s", status, data)
	}
	var payload interface{}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("decode %s: %w", data, err)
	}
	return payload, nil
}

func pngDimensions(content []byte) (int, int) {
	if len(content) < 24 || !bytes.HasPrefix(content, []byte("\x89PNG\r\n\x1a\n")) {
		return 0, 0
	}
	width := int(content[16])<<24 | int(content[17])<<16 | int(content[18])<<8 | int(content[19])
	height := int(content[20])<<24 | int(content[21])<<16 | int(content[22])<<8 | int(content[23])
	return width, height
}

func pixel(img image.Image, x, y int) [3]uint8 {
	r, g, b, _ := img.At(x, y).RGBA()
	return [3]uint8{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8)}
}

func cdpCall(conn *websocket.Conn, id int, method string, params map[string]interface{}) map[string]interface{} {
	if params == nil {
		params = map[string]interface{}{}
	}
	payload, _ := json.Marshal(map[string]interface{}{"id": id, "method": method, "params": params})
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		return map[string]interface{}{"error": err.Error()}
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return map[string]interface{}{"error": err.Error()}
		}
		var message map[string]interface{}
		if err := json.Unmarshal(data, &message); err != nil {
			continue
		}
		if responseID, ok := message["id"].(float64); ok && int(responseID) == id {
			return message
		}
	}
}

func TestEndToEndLifecycleNoVNCAndCDPWebSocket(t *testing.T) {
	if os.Getenv("RUN_INTEGRATION_TESTS") != "1" {
		t.Skip("set RUN_INTEGRATION_TESTS=1 to run Docker end-to-end tests")
	}
	image := os.Getenv("BROWSER_TEST_IMAGE")
	if image == "" {
		image = defaultImage
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	if err := runDocker(t, "image", "inspect", image); err != nil {
		t.Skipf("test image %q is not available; build it or set BROWSER_TEST_IMAGE", image)
	}

	port := freePort(t)
	unique := fmt.Sprintf("%d-%d", os.Getpid(), port)
	containerName := "db-e2e-" + unique
	networkName := "db-e2e-net-" + unique
	volumeName := "db-e2e-data-" + unique
	sandboxID := ""
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 120 * time.Second, Transport: &http.Transport{Proxy: nil}}
	auth := map[string]string{"Authorization": "Bearer test-admin-token"}

	defer func() {
		if sandboxID != "" {
			requestBytes(client, http.MethodDelete, baseURL+"/api/sandboxes/"+sandboxID, auth, nil, 30*time.Second)
		}
		_ = runDocker(t, "rm", "-f", containerName)
		_ = runDocker(t, "network", "rm", networkName)
		for i := 0; i < 10; i++ {
			if runDocker(t, "volume", "rm", volumeName) == nil {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()

	if err := runDocker(t, "network", "create", networkName); err != nil {
		t.Fatalf("create network: %v", err)
	}
	if err := runDocker(t, "volume", "create", volumeName); err != nil {
		t.Fatalf("create volume: %v", err)
	}
	if err := runDocker(t, "run", "-d", "--name", containerName, "--network", networkName,
		"-p", fmt.Sprintf("127.0.0.1:%d:8000", port),
		"-e", "BROWSER_ADMIN_TOKEN=test-admin-token",
		"-e", "BROWSER_TICKET_SECRET=test-ticket-secret-0123456789",
		"-e", "BROWSER_RUNTIME_IMAGE="+image,
		"-v", volumeName+":/data",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		image); err != nil {
		t.Fatalf("start controller: %v", err)
	}

	deadline := time.Now().Add(30 * time.Second)
	healthy := false
	for time.Now().Before(deadline) {
		resp, err := client.Get(baseURL + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				healthy = true
				break
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !healthy {
		t.Fatalf("controller did not become healthy; logs:\n%s", containerLogs(t, containerName))
	}

	createdPayload, err := requestJSON(client, http.MethodPost, baseURL+"/api/sandboxes", auth, map[string]interface{}{
		"name": "e2e", "url": "about:blank",
	}, 90*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	created := createdPayload.(map[string]interface{})
	sandboxID = created["id"].(string)
	if created["status"] != "running" {
		t.Fatalf("sandbox = %v", created)
	}

	// Window screenshot through Docker exec.
	status, screenshot, _ := requestBytes(client, http.MethodGet, baseURL+"/api/sandboxes/"+sandboxID+"/browser/screenshot?type=window&format=png", auth, nil, 60*time.Second)
	if status != 200 {
		t.Fatalf("window screenshot status=%d body=%s", status, screenshot)
	}
	if width, height := pngDimensions(screenshot); width != 1920 || height != 1080 {
		t.Fatalf("screenshot dimensions = %dx%d", width, height)
	}

	// Dark mode default via prefers-color-scheme.
	status, body, _ := requestBytes(client, http.MethodPost, baseURL+"/api/sandboxes/"+sandboxID+"/browser/command", auth, []byte(`{"method":"Runtime.evaluate","params":{"expression":"window.matchMedia('(prefers-color-scheme: dark)').matches","returnByValue":true}}`), 30*time.Second)
	if status != 200 {
		t.Fatalf("dark mode command status=%d body=%s", status, body)
	}
	var commandResult map[string]interface{}
	_ = json.Unmarshal(body, &commandResult)
	if commandResult["result"].(map[string]interface{})["result"].(map[string]interface{})["value"] != true {
		t.Fatalf("dark mode result = %v", commandResult)
	}

	// Typed CDP helpers (navigate, page screenshot, actions) against real Chromium.
	dataURL := "data:text/html,<html><body style='background:%23123456'><h1>typed CDP</h1></body></html>"
	status, body, _ = requestBytes(client, http.MethodPost, baseURL+"/api/sandboxes/"+sandboxID+"/browser/navigate", auth, []byte(`{"url":"`+dataURL+`"}`), 30*time.Second)
	if status != 200 {
		t.Fatalf("navigate status=%d body=%s", status, body)
	}
	status, body, _ = requestBytes(client, http.MethodGet, baseURL+"/api/sandboxes/"+sandboxID+"/browser/screenshot?type=page&format=png", auth, nil, 60*time.Second)
	if status != 200 {
		t.Fatalf("page screenshot status=%d body=%s", status, body)
	}
	if width, height := pngDimensions(body); width <= 0 || height <= 0 {
		t.Fatalf("page screenshot dimensions = %dx%d", width, height)
	}
	actionsBody := `{"actions":[{"type":"navigate","url":"` + dataURL + `"},{"type":"type","text":"abc"},{"type":"key","key":"Enter"},{"type":"click","x":10,"y":20},{"type":"scroll","delta_y":10}],"continue_on_error":false}`
	status, body, _ = requestBytes(client, http.MethodPost, baseURL+"/api/sandboxes/"+sandboxID+"/browser/actions", auth, []byte(actionsBody), 60*time.Second)
	if status != 200 {
		t.Fatalf("actions status=%d body=%s", status, body)
	}
	var actionsResult map[string]interface{}
	_ = json.Unmarshal(body, &actionsResult)
	if actionsResult["ok"] != true || actionsResult["executed"] != float64(5) {
		t.Fatalf("actions result = %v", actionsResult)
	}

	// Files API round-trip.
	status, body, _ = requestBytes(client, http.MethodPut, baseURL+"/api/sandboxes/"+sandboxID+"/files/uploads/e2e.txt", auth, []byte("integration"), 30*time.Second)
	if status != 200 {
		t.Fatalf("upload status=%d body=%s", status, body)
	}
	status, body, _ = requestBytes(client, http.MethodGet, baseURL+"/api/sandboxes/"+sandboxID+"/files/uploads/e2e.txt", auth, nil, 30*time.Second)
	if status != 200 || string(body) != "integration" {
		t.Fatalf("download status=%d body=%q", status, body)
	}

	// noVNC entry redirect and assets.
	status, body, _ = requestBytes(client, http.MethodPost, baseURL+"/api/sandboxes/"+sandboxID+"/session/ticket", auth, []byte(`{"ttl_sec":120}`), 30*time.Second)
	if status != 200 {
		t.Fatalf("session ticket status=%d body=%s", status, body)
	}
	var sessionTicket map[string]interface{}
	_ = json.Unmarshal(body, &sessionTicket)
	sessionURL := sessionTicket["session_url"].(string)
	noRedirect := *client
	noRedirect.CheckRedirect = func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }
	entryResp, err := noRedirect.Get(sessionURL)
	if err != nil {
		t.Fatal(err)
	}
	_ = entryResp.Body.Close()
	if entryResp.StatusCode != 302 {
		t.Fatalf("entry status = %d", entryResp.StatusCode)
	}
	location := entryResp.Header.Get("Location")
	expectedPath := "path=session/" + sandboxID + "/websockify"
	if !strings.Contains(location, expectedPath) || strings.Contains(location, "path=websockify") || !strings.Contains(location, "bell=off") {
		t.Fatalf("location = %q", location)
	}
	cookiePair := strings.SplitN(entryResp.Header.Get("Set-Cookie"), ";", 2)[0]
	status, html, _ := requestBytes(client, http.MethodGet, baseURL+location, map[string]string{"Cookie": cookiePair}, nil, 30*time.Second)
	if status != 200 || !strings.Contains(string(html), "noVNC") {
		t.Fatalf("noVNC HTML status=%d len=%d body=%s", status, len(html), html)
	}

	// noVNC websocket reaches x11vnc/websockify.
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: nil}
	noVNCConn, resp, err := dialer.Dial(fmt.Sprintf("ws://127.0.0.1:%d/session/%s/websockify", port, sandboxID), http.Header{"Cookie": []string{cookiePair}})
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		t.Fatalf("noVNC websocket: %v", err)
	}
	_ = noVNCConn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, banner, err := noVNCConn.ReadMessage()
	_ = noVNCConn.Close()
	if err != nil || !bytes.HasPrefix(banner, []byte("RFB ")) {
		t.Fatalf("noVNC banner=%q err=%v", banner, err)
	}

	// CDP websocket relay and minimize.
	status, body, _ = requestBytes(client, http.MethodPost, baseURL+"/api/sandboxes/"+sandboxID+"/cdp/ticket", auth, []byte(`{"ttl_sec":120}`), 30*time.Second)
	if status != 200 {
		t.Fatalf("cdp ticket status=%d body=%s", status, body)
	}
	var cdpTicket map[string]interface{}
	_ = json.Unmarshal(body, &cdpTicket)
	cdpURL := cdpTicket["cdp_url"].(string)
	if !strings.Contains(cdpURL, "/api/sandboxes/"+sandboxID+"/cdp/browser?ticket=") {
		t.Fatalf("cdp_url = %q", cdpURL)
	}
	cdpConn, _, err := dialer.Dial(cdpURL, nil)
	if err != nil {
		t.Fatalf("cdp websocket: %v", err)
	}
	version := cdpCall(cdpConn, 1, "Browser.getVersion", nil)
	if _, ok := version["result"].(map[string]interface{})["product"]; !ok {
		t.Fatalf("version response = %v", version)
	}
	targets := cdpCall(cdpConn, 2, "Target.getTargets", nil)
	infos := targets["result"].(map[string]interface{})["targetInfos"].([]interface{})
	var targetID string
	for _, raw := range infos {
		info := raw.(map[string]interface{})
		if info["type"] == "page" {
			targetID = info["targetId"].(string)
			break
		}
	}
	if targetID == "" {
		t.Fatalf("no page target: %v", targets)
	}
	window := cdpCall(cdpConn, 3, "Browser.getWindowForTarget", map[string]interface{}{"targetId": targetID})
	windowID := window["result"].(map[string]interface{})["windowId"]
	minimizedResult := cdpCall(cdpConn, 4, "Browser.setWindowBounds", map[string]interface{}{
		"windowId": windowID, "bounds": map[string]interface{}{"windowState": "minimized"},
	})
	if _, hasError := minimizedResult["error"]; hasError {
		t.Fatalf("minimize failed: %v", minimizedResult)
	}
	_ = cdpConn.Close()

	// Minimizing Chromium must show the background and tint2 taskbar.
	time.Sleep(500 * time.Millisecond)
	status, minimized, _ := requestBytes(client, http.MethodGet, baseURL+"/api/sandboxes/"+sandboxID+"/browser/screenshot?type=window&format=png", auth, nil, 60*time.Second)
	if status != 200 {
		t.Fatalf("minimized screenshot status=%d body=%s", status, minimized)
	}
	img, err := png.Decode(bytes.NewReader(minimized))
	if err != nil {
		t.Fatalf("decode minimized screenshot: %v", err)
	}
	if got := pixel(img, 960, 500); got != [3]uint8{11, 18, 32} {
		t.Fatalf("background pixel = %v", got)
	}
	if got := pixel(img, 1200, 1060); got != [3]uint8{15, 23, 36} {
		t.Fatalf("taskbar pixel = %v", got)
	}
}
