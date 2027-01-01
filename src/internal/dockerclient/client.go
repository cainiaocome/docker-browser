// Package dockerclient wraps the official Docker Go SDK with the small,
// stable subset of Docker Engine operations used by the controller.
package dockerclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	mobyclient "github.com/moby/moby/client"
)

var ErrNotFound = errors.New("not found")

// DefaultRestartPolicy keeps browser sandbox containers alive across Docker
// daemon and host restarts. Dashboard stop/delete still removes the container.
const DefaultRestartPolicy = "unless-stopped"

type ContainerSummary struct {
	ID     string
	Names  []string
	Image  string
	State  string
	Status string
	Labels map[string]string
}

type ContainerConfig struct {
	Image  string
	Labels map[string]string
	Env    []string
}

type ContainerState struct {
	Status  string
	Running bool
}

type NetworkEndpoint struct {
	IPAddress string
}

type NetworkSettings struct {
	Networks  map[string]NetworkEndpoint
	IPAddress string
}

type MountInfo struct {
	Type        string
	Name        string
	Source      string
	Destination string
}

type ContainerInfo struct {
	ID              string
	Name            string
	Config          ContainerConfig
	State           ContainerState
	NetworkSettings NetworkSettings
	Mounts          []MountInfo
}

type MountSpec struct {
	Type     string
	Source   string
	Target   string
	ReadOnly bool
}

type CreateContainerRequest struct {
	Image         string
	Cmd           []string
	Name          string
	Env           map[string]string
	Labels        map[string]string
	Network       string
	Mounts        []MountSpec
	ShmSize       int64
	RestartPolicy string
}

type Client struct {
	sdk *mobyclient.Client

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
	host = normalizeHost(host)
	options := make([]mobyclient.Opt, 0, 5)
	if transport != nil {
		options = append(options, mobyclient.WithHTTPClient(&http.Client{Transport: transport}))
	}
	options = append(options,
		mobyclient.WithHost(host),
		mobyclient.WithTLSClientConfigFromEnv(),
		mobyclient.WithAPIVersionFromEnv(),
	)
	sdk, err := mobyclient.New(options...)
	if err != nil {
		return nil, err
	}
	return &Client{sdk: sdk}, nil
}

func normalizeHost(host string) string {
	host = strings.TrimSpace(host)
	switch {
	case strings.HasPrefix(host, "unix://"):
		return host
	case strings.HasPrefix(host, "/"):
		return "unix://" + host
	case strings.HasPrefix(host, "tcp://"):
		return host
	case strings.HasPrefix(host, "http://"):
		return "tcp://" + strings.TrimPrefix(host, "http://")
	case strings.HasPrefix(host, "https://"):
		return "tcp://" + strings.TrimPrefix(host, "https://")
	case strings.Contains(host, "://"):
		return host
	default:
		return "tcp://" + host
	}
}

func wrapError(err error) error {
	if err == nil {
		return nil
	}
	if cerrdefs.IsNotFound(err) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return err
}

func (c *Client) Ping(ctx context.Context) error {
	result, err := c.sdk.Ping(ctx, mobyclient.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		return wrapError(err)
	}
	version := strings.TrimSpace(result.APIVersion)
	if version == "" {
		version = "1.41"
	}
	c.mu.Lock()
	c.version = version
	c.mu.Unlock()
	return nil
}

func (c *Client) ensureVersion(ctx context.Context) error {
	c.mu.Lock()
	version := c.version
	c.mu.Unlock()
	if version != "" {
		return nil
	}
	return c.Ping(ctx)
}

func (c *Client) InspectImage(ctx context.Context, name string) error {
	if err := c.ensureVersion(ctx); err != nil {
		return err
	}
	_, err := c.sdk.ImageInspect(ctx, name)
	return wrapError(err)
}

func (c *Client) PullImage(ctx context.Context, name string) error {
	if err := c.ensureVersion(ctx); err != nil {
		return err
	}
	response, err := c.sdk.ImagePull(ctx, name, mobyclient.ImagePullOptions{})
	if err != nil {
		return wrapError(err)
	}
	defer response.Close()
	return wrapError(response.Wait(ctx))
}

func (c *Client) ListContainers(ctx context.Context, all bool, labelFilters []string) ([]ContainerSummary, error) {
	if err := c.ensureVersion(ctx); err != nil {
		return nil, err
	}
	filters := mobyclient.Filters{}
	if len(labelFilters) > 0 {
		filters.Add("label", labelFilters...)
	}
	result, err := c.sdk.ContainerList(ctx, mobyclient.ContainerListOptions{All: all, Filters: filters})
	if err != nil {
		return nil, wrapError(err)
	}
	items := make([]ContainerSummary, 0, len(result.Items))
	for _, item := range result.Items {
		items = append(items, ContainerSummary{
			ID:     item.ID,
			Names:  append([]string(nil), item.Names...),
			Image:  item.Image,
			State:  string(item.State),
			Status: item.Status,
			Labels: cloneMap(item.Labels),
		})
	}
	return items, nil
}

func (c *Client) InspectContainer(ctx context.Context, id string) (ContainerInfo, error) {
	if err := c.ensureVersion(ctx); err != nil {
		return ContainerInfo{}, err
	}
	result, err := c.sdk.ContainerInspect(ctx, id, mobyclient.ContainerInspectOptions{})
	if err != nil {
		return ContainerInfo{}, wrapError(err)
	}
	return convertInspect(result.Container), nil
}

func convertInspect(raw container.InspectResponse) ContainerInfo {
	info := ContainerInfo{ID: raw.ID, Name: raw.Name}
	if raw.Config != nil {
		info.Config = ContainerConfig{
			Image:  raw.Config.Image,
			Labels: cloneMap(raw.Config.Labels),
			Env:    append([]string(nil), raw.Config.Env...),
		}
	}
	if raw.State != nil {
		info.State = ContainerState{Status: string(raw.State.Status), Running: raw.State.Running}
	}
	if raw.NetworkSettings != nil {
		info.NetworkSettings.Networks = make(map[string]NetworkEndpoint, len(raw.NetworkSettings.Networks))
		for name, endpoint := range raw.NetworkSettings.Networks {
			ip := ""
			if endpoint != nil && endpoint.IPAddress.IsValid() {
				ip = endpoint.IPAddress.String()
			}
			info.NetworkSettings.Networks[name] = NetworkEndpoint{IPAddress: ip}
		}
	}
	for _, item := range raw.Mounts {
		info.Mounts = append(info.Mounts, MountInfo{
			Type:        string(item.Type),
			Name:        item.Name,
			Source:      item.Source,
			Destination: item.Destination,
		})
	}
	return info
}

func cloneMap(source map[string]string) map[string]string {
	if source == nil {
		return nil
	}
	out := make(map[string]string, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}

func (c *Client) CreateContainer(ctx context.Context, req CreateContainerRequest) (string, error) {
	if err := c.ensureVersion(ctx); err != nil {
		return "", err
	}
	env := make([]string, 0, len(req.Env))
	keys := make([]string, 0, len(req.Env))
	for key := range req.Env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+req.Env[key])
	}
	mounts := make([]mount.Mount, 0, len(req.Mounts))
	for _, item := range req.Mounts {
		mounts = append(mounts, mount.Mount{
			Type:     mount.Type(item.Type),
			Source:   item.Source,
			Target:   item.Target,
			ReadOnly: item.ReadOnly,
		})
	}
	config := &container.Config{
		Image:  req.Image,
		Cmd:    append([]string(nil), req.Cmd...),
		Env:    env,
		Labels: cloneMap(req.Labels),
	}
	restartPolicy := strings.TrimSpace(req.RestartPolicy)
	if restartPolicy == "" {
		restartPolicy = DefaultRestartPolicy
	}
	hostConfig := &container.HostConfig{
		NetworkMode:   container.NetworkMode(req.Network),
		Mounts:        mounts,
		ShmSize:       req.ShmSize,
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyMode(restartPolicy)},
	}
	var networkingConfig *network.NetworkingConfig
	if req.Network != "" {
		networkingConfig = &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				req.Network: {},
			},
		}
	}
	result, err := c.sdk.ContainerCreate(ctx, mobyclient.ContainerCreateOptions{
		Config:           config,
		HostConfig:       hostConfig,
		NetworkingConfig: networkingConfig,
		Name:             req.Name,
	})
	if err != nil {
		return "", wrapError(err)
	}
	if result.ID == "" {
		return "", errors.New("docker did not return a container id")
	}
	return result.ID, nil
}

func (c *Client) StartContainer(ctx context.Context, id string) error {
	if err := c.ensureVersion(ctx); err != nil {
		return err
	}
	_, err := c.sdk.ContainerStart(ctx, id, mobyclient.ContainerStartOptions{})
	return wrapError(err)
}

func (c *Client) StopContainer(ctx context.Context, id string, timeout int) error {
	if err := c.ensureVersion(ctx); err != nil {
		return err
	}
	_, err := c.sdk.ContainerStop(ctx, id, mobyclient.ContainerStopOptions{Timeout: &timeout})
	return wrapError(err)
}

func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	if err := c.ensureVersion(ctx); err != nil {
		return err
	}
	_, err := c.sdk.ContainerRemove(ctx, id, mobyclient.ContainerRemoveOptions{Force: true})
	return wrapError(err)
}

func decodeLogStream(data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	var combined bytes.Buffer
	if _, err := stdcopy.StdCopy(&combined, &combined, bytes.NewReader(data)); err != nil {
		return data
	}
	return combined.Bytes()
}

func (c *Client) Logs(ctx context.Context, id string, tail int) (string, error) {
	if err := c.ensureVersion(ctx); err != nil {
		return "", err
	}
	stream, err := c.sdk.ContainerLogs(ctx, id, mobyclient.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       strconv.Itoa(tail),
	})
	if err != nil {
		return "", wrapError(err)
	}
	defer stream.Close()
	data, err := io.ReadAll(stream)
	if err != nil {
		return "", err
	}
	decoded := decodeLogStream(data)
	return strings.ToValidUTF8(string(decoded), "\uFFFD"), nil
}

func (c *Client) Exec(ctx context.Context, containerID string, cmd []string, env []string) (int, []byte, error) {
	if err := c.ensureVersion(ctx); err != nil {
		return 1, nil, err
	}
	created, err := c.sdk.ExecCreate(ctx, containerID, mobyclient.ExecCreateOptions{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          cmd,
		Env:          env,
	})
	if err != nil {
		return 1, nil, wrapError(err)
	}
	if created.ID == "" {
		return 1, nil, errors.New("docker did not return an exec id")
	}
	attached, err := c.sdk.ExecAttach(ctx, created.ID, mobyclient.ExecAttachOptions{})
	if err != nil {
		return 1, nil, wrapError(err)
	}
	output, readErr := io.ReadAll(attached.Reader)
	attached.Close()
	if readErr != nil {
		return 1, nil, readErr
	}
	output = decodeLogStream(output)
	inspect, err := c.sdk.ExecInspect(ctx, created.ID, mobyclient.ExecInspectOptions{})
	if err != nil {
		return 1, output, wrapError(err)
	}
	return inspect.ExitCode, output, nil
}

func (c *Client) Archive(ctx context.Context, containerID, path string) ([]byte, error) {
	if err := c.ensureVersion(ctx); err != nil {
		return nil, err
	}
	result, err := c.sdk.CopyFromContainer(ctx, containerID, mobyclient.CopyFromContainerOptions{SourcePath: path})
	if err != nil {
		return nil, wrapError(err)
	}
	defer result.Content.Close()
	return io.ReadAll(result.Content)
}
