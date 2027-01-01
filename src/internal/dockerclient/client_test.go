package dockerclient

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

func multiplex(stream byte, data []byte) []byte {
	header := make([]byte, 8)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(data)))
	return append(header, data...)
}

type fakeDockerServer struct {
	mu       sync.Mutex
	requests []recordedRequest
	handler  func(method, path string, query url.Values, body []byte) (int, http.Header, []byte)
}

type recordedRequest struct {
	method string
	path   string
	query  url.Values
	body   []byte
}

func (f *fakeDockerServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, recordedRequest{method: r.Method, path: r.URL.Path, query: r.URL.Query(), body: body})
	handler := f.handler
	f.mu.Unlock()
	status, headers, responseBody := handler(r.Method, r.URL.Path, r.URL.Query(), body)
	if r.Header.Get("Upgrade") != "" {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijacking not supported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hijacker.Hijack()
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\n\r\n")
		_, _ = rw.Write(responseBody)
		_ = rw.Flush()
		_ = conn.Close()
		return
	}
	for key, values := range headers {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(responseBody)
}

func newTestClient(t *testing.T, handler func(method, path string, query url.Values, body []byte) (int, http.Header, []byte)) (*Client, *fakeDockerServer) {
	t.Helper()
	fake := &fakeDockerServer{handler: handler}
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)
	t.Setenv("DOCKER_HOST", ts.URL)
	client, err := NewFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	return client, fake
}

func pingHeader() http.Header {
	header := http.Header{}
	header.Set("API-Version", "1.45")
	return header
}

func TestPingNegotiatesAPIVersion(t *testing.T) {
	client, fake := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		if path == "/_ping" {
			return 200, pingHeader(), []byte("OK")
		}
		return 404, nil, nil
	})
	if err := client.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	version := client.version
	client.mu.Unlock()
	if version != "1.45" {
		t.Fatalf("version = %q", version)
	}
	if len(fake.requests) != 1 || fake.requests[0].path != "/_ping" {
		t.Fatalf("requests = %+v", fake.requests)
	}
}

func TestPingError(t *testing.T) {
	client, _ := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		return 500, nil, []byte("bad")
	})
	if err := client.Ping(context.Background()); err == nil {
		t.Fatal("expected ping error")
	}
}

func TestInspectAndPullImage(t *testing.T) {
	client, fake := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		if path == "/_ping" {
			return 200, pingHeader(), nil
		}
		if method == "GET" && path == "/v1.45/images/ghcr.io/example/runtime:latest/json" {
			return 404, nil, []byte(`{"message":"No such image"}`)
		}
		if method == "POST" && path == "/v1.45/images/create" {
			return 200, nil, []byte(`{"status":"Pulling"}
{"status":"Done"}` + "\n")
		}
		return 500, nil, []byte("unexpected " + method + " " + path)
	})
	err := client.InspectImage(context.Background(), "ghcr.io/example/runtime:latest")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if err := client.PullImage(context.Background(), "ghcr.io/example/runtime:latest"); err != nil {
		t.Fatal(err)
	}
	last := fake.requests[len(fake.requests)-1]
	if last.query.Get("fromImage") != "ghcr.io/example/runtime" || last.query.Get("tag") != "latest" {
		t.Fatalf("pull query = %v", last.query)
	}
}

func TestPullImageReportsStreamError(t *testing.T) {
	client, _ := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		if path == "/_ping" {
			return 200, pingHeader(), nil
		}
		return 200, nil, []byte(`{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}` + "\n")
	})
	err := client.PullImage(context.Background(), "example/missing:1")
	if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("expected pull error, got %v", err)
	}
}

func TestInspectImageSuccess(t *testing.T) {
	client, fake := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		if path == "/_ping" {
			return 200, pingHeader(), nil
		}
		return 200, nil, []byte(`{"Id":"sha256:abc"}`)
	})
	if err := client.InspectImage(context.Background(), "example/image:1"); err != nil {
		t.Fatal(err)
	}
	if fake.requests[len(fake.requests)-1].path != "/v1.45/images/example/image:1/json" {
		t.Fatalf("path = %q", fake.requests[len(fake.requests)-1].path)
	}
}

func TestListContainersSendsLabelFilters(t *testing.T) {
	client, fake := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		if path == "/_ping" {
			return 200, pingHeader(), nil
		}
		return 200, nil, []byte(`[{"Id":"c1","State":"running","Labels":{"docker-browser.managed":"true","docker-browser.sandbox.id":"sb_1"}}]`)
	})
	items, err := client.ListContainers(context.Background(), true, []string{"docker-browser.managed=true", "docker-browser.sandbox.id=sb_1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != "c1" || items[0].Labels["docker-browser.sandbox.id"] != "sb_1" {
		t.Fatalf("items = %+v", items)
	}
	request := fake.requests[len(fake.requests)-1]
	if request.query.Get("all") != "1" {
		t.Fatalf("all = %q", request.query.Get("all"))
	}
	var filters map[string]map[string]bool
	if err := json.Unmarshal([]byte(request.query.Get("filters")), &filters); err != nil {
		t.Fatal(err)
	}
	if len(filters["label"]) != 2 || !filters["label"]["docker-browser.managed=true"] || !filters["label"]["docker-browser.sandbox.id=sb_1"] {
		t.Fatalf("filters = %+v", filters)
	}
}

func TestInspectContainerAndCreateStartStopRemove(t *testing.T) {
	var createBody map[string]interface{}
	client, fake := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		switch {
		case path == "/_ping":
			return 200, pingHeader(), nil
		case method == "GET" && path == "/v1.45/containers/abc/json":
			return 200, nil, []byte(`{"Id":"abc","State":{"Status":"running","Running":true},"Config":{"Image":"img","Labels":{"a":"b"}},"NetworkSettings":{"Networks":{"net":{"IPAddress":"172.18.0.5"}},"IPAddress":""},"Mounts":[{"Type":"volume","Name":"data","Destination":"/data"}]}`)
		case method == "POST" && path == "/v1.45/containers/create":
			_ = json.Unmarshal(body, &createBody)
			return 201, nil, []byte(`{"Id":"new-id"}`)
		case method == "POST" && path == "/v1.45/containers/new-id/start":
			return 204, nil, nil
		case method == "POST" && path == "/v1.45/containers/new-id/stop":
			return 204, nil, nil
		case method == "DELETE" && path == "/v1.45/containers/new-id":
			return 204, nil, nil
		}
		return 500, nil, []byte("unexpected " + method + " " + path)
	})
	info, err := client.InspectContainer(context.Background(), "abc")
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "abc" || info.State.Status != "running" || info.NetworkSettings.Networks["net"].IPAddress != "172.18.0.5" || len(info.Mounts) != 1 {
		t.Fatalf("info = %+v", info)
	}
	id, err := client.CreateContainer(context.Background(), CreateContainerRequest{
		Image: "img", Cmd: []string{"runtime"}, Name: "name", Env: map[string]string{"A": "1"},
		Labels: map[string]string{"managed": "true"}, Network: "net",
		Mounts: []MountSpec{{Type: "volume", Source: "data", Target: "/data"}}, ShmSize: 1234,
	})
	if err != nil || id != "new-id" {
		t.Fatalf("create id=%q err=%v", id, err)
	}
	last := fake.requests[len(fake.requests)-1]
	if last.query.Get("name") != "name" {
		t.Fatalf("name query = %q", last.query.Get("name"))
	}
	if createBody["Image"] != "img" {
		t.Fatalf("create body = %+v", createBody)
	}
	hostConfig := createBody["HostConfig"].(map[string]interface{})
	if hostConfig["NetworkMode"] != "net" || hostConfig["ShmSize"].(float64) != 1234 {
		t.Fatalf("host config = %+v", hostConfig)
	}
	restartPolicy, ok := hostConfig["RestartPolicy"].(map[string]interface{})
	if !ok || restartPolicy["Name"] != "unless-stopped" {
		t.Fatalf("restart policy = %#v", hostConfig["RestartPolicy"])
	}
	if err := client.StartContainer(context.Background(), "new-id"); err != nil {
		t.Fatal(err)
	}
	if err := client.StopContainer(context.Background(), "new-id", 7); err != nil {
		t.Fatal(err)
	}
	if err := client.RemoveContainer(context.Background(), "new-id"); err != nil {
		t.Fatal(err)
	}
	stopReq := fake.requests[len(fake.requests)-2]
	if stopReq.query.Get("t") != "7" {
		t.Fatalf("stop timeout = %q", stopReq.query.Get("t"))
	}
}

func TestLogsDecodesMultiplexAndRawFallback(t *testing.T) {
	payload := append(multiplex(1, []byte("hello ")), multiplex(2, []byte("world"))...)
	client, _ := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		if path == "/_ping" {
			return 200, pingHeader(), nil
		}
		return 200, nil, payload
	})
	logs, err := client.Logs(context.Background(), "abc", 50)
	if err != nil {
		t.Fatal(err)
	}
	if logs != "hello world" {
		t.Fatalf("logs = %q", logs)
	}
}

func TestLogsRawDataFallback(t *testing.T) {
	client, _ := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		if path == "/_ping" {
			return 200, pingHeader(), nil
		}
		return 200, nil, []byte("plain logs\xff")
	})
	logs, err := client.Logs(context.Background(), "abc", 50)
	if err != nil || logs != "plain logs\uFFFD" {
		t.Fatalf("logs=%q err=%v", logs, err)
	}
}

func TestExecStartInspectAndArchive(t *testing.T) {
	client, fake := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		switch {
		case path == "/_ping":
			return 200, pingHeader(), nil
		case method == "POST" && path == "/v1.45/containers/c1/exec":
			var req map[string]interface{}
			_ = json.Unmarshal(body, &req)
			if req["Cmd"].([]interface{})[0] != "scrot" {
				return 500, nil, []byte("bad cmd")
			}
			return 201, nil, []byte(`{"Id":"exec1"}`)
		case method == "POST" && path == "/v1.45/exec/exec1/start":
			return 200, nil, multiplex(1, []byte("scrot failed"))
		case method == "GET" && path == "/v1.45/exec/exec1/json":
			return 200, nil, []byte(`{"ExitCode":3}`)
		case method == "GET" && path == "/v1.45/containers/c1/archive":
			if query.Get("path") != "/tmp/file.png" {
				return 400, nil, []byte("bad path")
			}
			headers := http.Header{}
			headers.Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString([]byte(`{"name":"file.png"}`)))
			return 200, headers, []byte("tar-bytes")
		}
		return 500, nil, []byte("unexpected " + method + " " + path)
	})
	code, output, err := client.Exec(context.Background(), "c1", []string{"scrot", "-o", "/tmp/file.png"}, []string{"DISPLAY=:99"})
	if err != nil {
		t.Fatal(err)
	}
	if code != 3 || string(output) != "scrot failed" {
		t.Fatalf("code=%d output=%q", code, output)
	}
	data, err := client.Archive(context.Background(), "c1", "/tmp/file.png")
	if err != nil || string(data) != "tar-bytes" {
		t.Fatalf("archive=%q err=%v", data, err)
	}
	if fake.requests[len(fake.requests)-1].path != "/v1.45/containers/c1/archive" {
		t.Fatal("archive request missing")
	}
}

func TestNotFoundAndAPIError(t *testing.T) {
	client, _ := newTestClient(t, func(method, path string, query url.Values, body []byte) (int, http.Header, []byte) {
		if path == "/_ping" {
			return 200, pingHeader(), nil
		}
		if strings.Contains(path, "missing") {
			return 404, nil, []byte(`{"message":"not found"}`)
		}
		return 500, nil, []byte(`{"message":"exploded"}`)
	})
	if _, err := client.InspectContainer(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	err := client.StartContainer(context.Background(), "bad")
	if err == nil || !strings.Contains(err.Error(), "exploded") {
		t.Fatalf("expected API error, got %v", err)
	}
}
