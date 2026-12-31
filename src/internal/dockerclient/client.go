package dockerclient

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

var ErrNotFound = errors.New("not found")

type ContainerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Status string            `json:"Status"`
	Labels map[string]string `json:"Labels"`
}

type ContainerConfig struct {
	Image  string            `json:"Image"`
	Labels map[string]string `json:"Labels"`
	Env    []string          `json:"Env"`
}

type ContainerState struct {
	Status  string `json:"Status"`
	Running bool   `json:"Running"`
}

type NetworkEndpoint struct {
	IPAddress string `json:"IPAddress"`
}

type NetworkSettings struct {
	Networks  map[string]NetworkEndpoint `json:"Networks"`
	IPAddress string                     `json:"IPAddress"`
}

type MountInfo struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
}

type ContainerInfo struct {
	ID              string          `json:"Id"`
	Name            string          `json:"Name"`
	Config          ContainerConfig `json:"Config"`
	State           ContainerState  `json:"State"`
	NetworkSettings NetworkSettings `json:"NetworkSettings"`
	Mounts          []MountInfo     `json:"Mounts"`
}

type MountSpec struct {
	Type     string
	Source   string
	Target   string
	ReadOnly bool
}

type CreateContainerRequest struct {
	Image   string
	Cmd     []string
	Name    string
	Env     map[string]string
	Labels  map[string]string
	Network string
	Mounts  []MountSpec
	ShmSize int64
}

type Client struct {
	baseURL string
	http    *http.Client

	mu      sync.Mutex
	version string
}

func NewFromEnv() (*Client, error) {
	host := strings.TrimSpace(os.Getenv("DOCKER_HOST"))
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	return New(host, nil)
}

func New(host string, transport *http.Transport) (*Client, error) {
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	var baseURL string
	if strings.HasPrefix(host, "unix://") {
		socketPath := strings.TrimPrefix(host, "unix://")
		if socketPath == "" {
			socketPath = "/var/run/docker.sock"
		}
		tr := &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				dialer := &net.Dialer{Timeout: 10 * time.Second}
				return dialer.DialContext(ctx, "unix", socketPath)
			},
		}
		return &Client{
			baseURL: "http://docker",
			http:    &http.Client{Transport: tr},
		}, nil
	}
	switch {
	case strings.HasPrefix(host, "tcp://"):
		baseURL = "http://" + strings.TrimPrefix(host, "tcp://")
	case strings.HasPrefix(host, "http://"), strings.HasPrefix(host, "https://"):
		baseURL = strings.TrimRight(host, "/")
	default:
		if strings.HasPrefix(host, "/") {
			tr := &http.Transport{
				Proxy: nil,
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					dialer := &net.Dialer{Timeout: 10 * time.Second}
					return dialer.DialContext(ctx, "unix", host)
				},
			}
			return &Client{baseURL: "http://docker", http: &http.Client{Transport: tr}}, nil
		}
		baseURL = "http://" + host
	}
	if transport == nil {
		transport = &http.Transport{Proxy: nil}
	}
	return &Client{baseURL: baseURL, http: &http.Client{Transport: transport}}, nil
}

func (c *Client) pingOnce(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/_ping", nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("docker ping failed: HTTP %d", resp.StatusCode)
	}
	if version := strings.TrimSpace(resp.Header.Get("API-Version")); version != "" {
		c.mu.Lock()
		c.version = version
		c.mu.Unlock()
	}
	return nil
}

func (c *Client) Ping(ctx context.Context) error {
	return c.pingOnce(ctx)
}

func (c *Client) apiVersion(ctx context.Context) (string, error) {
	c.mu.Lock()
	version := c.version
	c.mu.Unlock()
	if version != "" {
		return version, nil
	}
	if err := c.pingOnce(ctx); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version == "" {
		c.version = "1.41"
	}
	return c.version, nil
}

type apiError struct {
	method string
	path   string
	status int
	body   string
}

func (e *apiError) Error() string {
	body := strings.TrimSpace(e.body)
	if len(body) > 500 {
		body = body[:500]
	}
	if body == "" {
		return fmt.Sprintf("docker API %s %s: HTTP %d", e.method, e.path, e.status)
	}
	return fmt.Sprintf("docker API %s %s: HTTP %d: %s", e.method, e.path, e.status, body)
}

func (c *Client) request(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string) (*http.Response, error) {
	version, err := c.apiVersion(ctx)
	if err != nil {
		return nil, err
	}
	fullPath := "/v" + version + path
	if len(query) > 0 {
		fullPath += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+fullPath, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: %s", ErrNotFound, strings.TrimSpace(string(data)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, &apiError{method: method, path: path, status: resp.StatusCode, body: string(data)}
	}
	return resp, nil
}

func (c *Client) InspectImage(ctx context.Context, name string) error {
	resp, err := c.request(ctx, http.MethodGet, "/images/"+name+"/json", nil, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func splitImageRef(ref string) (string, string) {
	lastSlash := strings.LastIndex(ref, "/")
	lastColon := strings.LastIndex(ref, ":")
	if lastColon > lastSlash && !strings.Contains(ref[lastColon+1:], "@") {
		return ref[:lastColon], ref[lastColon+1:]
	}
	return ref, ""
}

func (c *Client) PullImage(ctx context.Context, name string) error {
	repo, tag := splitImageRef(name)
	query := url.Values{}
	query.Set("fromImage", repo)
	if tag != "" {
		query.Set("tag", tag)
	}
	resp, err := c.request(ctx, http.MethodPost, "/images/create", query, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var event map[string]interface{}
		if err := json.Unmarshal([]byte(line), &event); err == nil {
			if message, ok := event["error"].(string); ok && message != "" {
				return errors.New(message)
			}
			if detail, ok := event["errorDetail"].(map[string]interface{}); ok {
				if message, ok := detail["message"].(string); ok && message != "" {
					return errors.New(message)
				}
			}
		}
	}
	return nil
}

func (c *Client) ListContainers(ctx context.Context, all bool, labelFilters []string) ([]ContainerSummary, error) {
	query := url.Values{}
	if all {
		query.Set("all", "1")
	}
	if len(labelFilters) > 0 {
		filters := map[string]interface{}{"label": labelFilters}
		encoded, _ := json.Marshal(filters)
		query.Set("filters", string(encoded))
	}
	resp, err := c.request(ctx, http.MethodGet, "/containers/json", query, nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var items []ContainerSummary
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, err
	}
	return items, nil
}

func (c *Client) InspectContainer(ctx context.Context, id string) (ContainerInfo, error) {
	resp, err := c.request(ctx, http.MethodGet, "/containers/"+id+"/json", nil, nil, "")
	if err != nil {
		return ContainerInfo{}, err
	}
	defer resp.Body.Close()
	var info ContainerInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return ContainerInfo{}, err
	}
	return info, nil
}

func (c *Client) CreateContainer(ctx context.Context, req CreateContainerRequest) (string, error) {
	env := make([]string, 0, len(req.Env))
	keys := make([]string, 0, len(req.Env))
	for key := range req.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+req.Env[key])
	}
	mounts := make([]map[string]interface{}, 0, len(req.Mounts))
	for _, mount := range req.Mounts {
		mounts = append(mounts, map[string]interface{}{
			"Type":     mount.Type,
			"Source":   mount.Source,
			"Target":   mount.Target,
			"ReadOnly": mount.ReadOnly,
		})
	}
	endpoints := map[string]interface{}{}
	if req.Network != "" {
		endpoints[req.Network] = map[string]interface{}{}
	}
	payload := map[string]interface{}{
		"Image":  req.Image,
		"Cmd":    req.Cmd,
		"Env":    env,
		"Labels": req.Labels,
		"HostConfig": map[string]interface{}{
			"NetworkMode": req.Network,
			"Mounts":      mounts,
			"ShmSize":     req.ShmSize,
		},
		"NetworkingConfig": map[string]interface{}{
			"EndpointsConfig": endpoints,
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	query := url.Values{}
	query.Set("name", req.Name)
	resp, err := c.request(ctx, http.MethodPost, "/containers/create", query, bytes.NewReader(encoded), "application/json")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var created struct {
		ID string `json:"Id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("docker did not return a container id")
	}
	return created.ID, nil
}

func (c *Client) StartContainer(ctx context.Context, id string) error {
	resp, err := c.request(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (c *Client) StopContainer(ctx context.Context, id string, timeout int) error {
	query := url.Values{}
	query.Set("t", fmt.Sprintf("%d", timeout))
	resp, err := c.request(ctx, http.MethodPost, "/containers/"+id+"/stop", query, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	query := url.Values{}
	query.Set("force", "1")
	resp, err := c.request(ctx, http.MethodDelete, "/containers/"+id, query, nil, "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func decodeMultiplex(data []byte) []byte {
	var out bytes.Buffer
	remaining := data
	for len(remaining) >= 8 {
		streamType := remaining[0]
		if (streamType != 0 && streamType != 1 && streamType != 2) ||
			remaining[1] != 0 || remaining[2] != 0 || remaining[3] != 0 {
			return data
		}
		size := int(binary.BigEndian.Uint32(remaining[4:8]))
		if size < 0 || len(remaining) < 8+size {
			return data
		}
		out.Write(remaining[8 : 8+size])
		remaining = remaining[8+size:]
	}
	if len(remaining) != 0 {
		return data
	}
	return out.Bytes()
}

func (c *Client) Logs(ctx context.Context, id string, tail int) (string, error) {
	query := url.Values{}
	query.Set("stdout", "1")
	query.Set("stderr", "1")
	query.Set("timestamps", "0")
	query.Set("tail", fmt.Sprintf("%d", tail))
	resp, err := c.request(ctx, http.MethodGet, "/containers/"+id+"/logs", query, nil, "")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	decoded := decodeMultiplex(data)
	return strings.ToValidUTF8(string(decoded), "\uFFFD"), nil
}

func (c *Client) Exec(ctx context.Context, containerID string, cmd []string, env []string) (int, []byte, error) {
	execPayload, _ := json.Marshal(map[string]interface{}{
		"AttachStdout": true,
		"AttachStderr": true,
		"Cmd":          cmd,
		"Env":          env,
	})
	resp, err := c.request(ctx, http.MethodPost, "/containers/"+containerID+"/exec", nil, bytes.NewReader(execPayload), "application/json")
	if err != nil {
		return 1, nil, err
	}
	var created struct {
		ID string `json:"Id"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()
	if decodeErr != nil {
		return 1, nil, decodeErr
	}
	if created.ID == "" {
		return 1, nil, errors.New("docker did not return an exec id")
	}
	startPayload, _ := json.Marshal(map[string]interface{}{"Detach": false, "Tty": false})
	startResp, err := c.request(ctx, http.MethodPost, "/exec/"+created.ID+"/start", nil, bytes.NewReader(startPayload), "application/json")
	if err != nil {
		return 1, nil, err
	}
	output, readErr := io.ReadAll(startResp.Body)
	_ = startResp.Body.Close()
	if readErr != nil {
		return 1, nil, readErr
	}
	output = decodeMultiplex(output)
	inspectResp, err := c.request(ctx, http.MethodGet, "/exec/"+created.ID+"/json", nil, nil, "")
	if err != nil {
		return 1, output, err
	}
	defer inspectResp.Body.Close()
	var info struct {
		ExitCode int `json:"ExitCode"`
	}
	if err := json.NewDecoder(inspectResp.Body).Decode(&info); err != nil {
		return 1, output, err
	}
	return info.ExitCode, output, nil
}

func (c *Client) Archive(ctx context.Context, containerID, path string) ([]byte, error) {
	query := url.Values{}
	query.Set("path", path)
	resp, err := c.request(ctx, http.MethodGet, "/containers/"+containerID+"/archive", query, nil, "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}
