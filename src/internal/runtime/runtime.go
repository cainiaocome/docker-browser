package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cainiaocome/docker-browser/src/internal/config"
	"github.com/cainiaocome/docker-browser/src/internal/dockerclient"
	"github.com/cainiaocome/docker-browser/src/internal/store"
)

const (
	ManagedLabel = "docker-browser.managed"
	SandboxLabel = "docker-browser.sandbox.id"
	DefaultImage = "ghcr.io/cainiaocome/docker-browser:latest"
)

// ErrorWithLogs carries an optional runtime log tail for diagnostics.
type ErrorWithLogs struct {
	Message string
	Logs    string
}

func (e *ErrorWithLogs) Error() string {
	return e.Message
}

type DataMount struct {
	MountType string
	Source    string
}

type Container struct {
	ID     string
	Status string
	Labels map[string]string
	Info   dockerclient.ContainerInfo
}

type ManagedContainer struct {
	SandboxID string
	Container *Container
}

// Engine is the subset of Docker Engine operations used by the runtime.
type Engine interface {
	Ping(ctx context.Context) error
	InspectImage(ctx context.Context, name string) error
	PullImage(ctx context.Context, name string) error
	ListContainers(ctx context.Context, all bool, labelFilters []string) ([]dockerclient.ContainerSummary, error)
	InspectContainer(ctx context.Context, id string) (dockerclient.ContainerInfo, error)
	CreateContainer(ctx context.Context, req dockerclient.CreateContainerRequest) (string, error)
	StartContainer(ctx context.Context, id string) error
	StopContainer(ctx context.Context, id string, timeout int) error
	RemoveContainer(ctx context.Context, id string) error
	Logs(ctx context.Context, id string, tail int) (string, error)
	Exec(ctx context.Context, containerID string, cmd []string, env []string) (int, []byte, error)
	Archive(ctx context.Context, containerID, path string) ([]byte, error)
}

// Runtime is the abstraction consumed by SandboxManager. Tests replace it with
// an in-memory fake.
type Runtime interface {
	Available() (bool, string)
	ResolveImage() string
	ResolveNetwork() string
	ResolveDataMount() (DataMount, error)
	FindContainer(sandboxID string) *Container
	ListManagedSandboxIDs() []ManagedContainer
	ReloadContainer(container *Container) error
	RemoveContainer(container *Container)
	RemoveSandboxContainer(sandboxID string)
	GetContainer(containerID *string) *Container
	CreateRuntimeContainer(sandbox store.Sandbox, workspacePaths map[string]string) (*Container, error)
	ContainerHost(container *Container, preferredNetwork string) string
	WaitForCDP(host string, port int, timeoutSec int) (map[string]interface{}, error)
	ContainerLogs(container *Container, tail int) string
	WindowScreenshot(containerID string) ([]byte, error)
}

type DockerRuntime struct {
	settings *config.Holder
	engine   Engine
	initErr  error

	selfInspected bool
	selfContainer *dockerclient.ContainerInfo
}

func New(settings *config.Holder) *DockerRuntime {
	client, err := dockerclient.NewFromEnv()
	if err != nil {
		return &DockerRuntime{settings: settings, initErr: err}
	}
	return &DockerRuntime{settings: settings, engine: client}
}

func NewWithEngine(settings *config.Holder, engine Engine) *DockerRuntime {
	return &DockerRuntime{settings: settings, engine: engine}
}

func (r *DockerRuntime) engineOrError() (Engine, error) {
	if r.initErr != nil {
		return nil, r.initErr
	}
	if r.engine == nil {
		client, err := dockerclient.NewFromEnv()
		if err != nil {
			return nil, err
		}
		r.engine = client
	}
	return r.engine, nil
}

func (r *DockerRuntime) Available() (bool, string) {
	engine, err := r.engineOrError()
	if err != nil {
		return false, err.Error()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := engine.Ping(ctx); err != nil {
		return false, err.Error()
	}
	return true, ""
}

func (r *DockerRuntime) inspectSelf() *dockerclient.ContainerInfo {
	if r.selfInspected {
		return r.selfContainer
	}
	r.selfInspected = true
	r.selfContainer = nil
	engine, err := r.engineOrError()
	if err != nil {
		return nil
	}
	candidates := []string{}
	if hostname, err := os.Hostname(); err == nil {
		candidates = append(candidates, hostname)
	}
	if hostname := os.Getenv("HOSTNAME"); hostname != "" {
		candidates = append(candidates, hostname)
	}
	seen := map[string]bool{}
	for _, candidate := range candidates {
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		info, err := engine.InspectContainer(ctx, candidate)
		cancel()
		if err == nil {
			copyInfo := info
			r.selfContainer = &copyInfo
			break
		}
	}
	return r.selfContainer
}

func (r *DockerRuntime) ResolveImage() string {
	settings := r.settings.Get()
	if settings.RuntimeImage != nil && strings.TrimSpace(*settings.RuntimeImage) != "" {
		return strings.TrimSpace(*settings.RuntimeImage)
	}
	if self := r.inspectSelf(); self != nil && self.Config.Image != "" {
		return self.Config.Image
	}
	return DefaultImage
}

func (r *DockerRuntime) ResolveNetwork() string {
	settings := r.settings.Get()
	if settings.RuntimeNetwork != nil && strings.TrimSpace(*settings.RuntimeNetwork) != "" {
		return strings.TrimSpace(*settings.RuntimeNetwork)
	}
	if self := r.inspectSelf(); self != nil {
		names := make([]string, 0, len(self.NetworkSettings.Networks))
		for name := range self.NetworkSettings.Networks {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if name != "bridge" && name != "host" && name != "none" {
				return name
			}
		}
		if len(names) > 0 {
			return names[0]
		}
	}
	return "bridge"
}

func trimSlash(value string) string {
	if strings.TrimRight(value, "/") == "" {
		return "/"
	}
	return strings.TrimRight(value, "/")
}

func (r *DockerRuntime) ResolveDataMount() (DataMount, error) {
	settings := r.settings.Get()
	dataDir := settings.DataDir
	if self := r.inspectSelf(); self != nil {
		wanted := trimSlash(dataDir)
		for _, mount := range self.Mounts {
			if trimSlash(mount.Destination) != wanted {
				continue
			}
			if mount.Type == "volume" && mount.Name != "" {
				return DataMount{MountType: "volume", Source: mount.Name}, nil
			}
			if mount.Type == "bind" && mount.Source != "" {
				return DataMount{MountType: "bind", Source: mount.Source}, nil
			}
		}
		return DataMount{}, &ErrorWithLogs{Message: fmt.Sprintf(
			"Data directory %q is not mounted as a Docker volume or bind mount. "+
				"Mount a volume (for example docker-browser-data:/data) so runtime containers can share it.",
			dataDir,
		)}
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return DataMount{}, &ErrorWithLogs{Message: err.Error()}
	}
	return DataMount{MountType: "bind", Source: abs}, nil
}

func (r *DockerRuntime) EnsureImage(imageName string) error {
	engine, err := r.engineOrError()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = engine.InspectImage(ctx, imageName)
	cancel()
	if err == nil {
		return nil
	}
	if !errors.Is(err, dockerclient.ErrNotFound) {
		return err
	}
	log.Printf("Pulling runtime image %s", imageName)
	pullCtx, pullCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer pullCancel()
	if pullErr := engine.PullImage(pullCtx, imageName); pullErr != nil {
		return &ErrorWithLogs{Message: fmt.Sprintf("Unable to pull runtime image %q: %v", imageName, pullErr)}
	}
	return nil
}

func (r *DockerRuntime) FindContainer(sandboxID string) *Container {
	engine, err := r.engineOrError()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	items, err := engine.ListContainers(ctx, true, []string{
		ManagedLabel + "=true",
		SandboxLabel + "=" + sandboxID,
	})
	if err != nil || len(items) == 0 {
		return nil
	}
	item := items[0]
	return containerFromSummary(item)
}

func containerFromSummary(summary dockerclient.ContainerSummary) *Container {
	labels := make(map[string]string, len(summary.Labels))
	for k, v := range summary.Labels {
		labels[k] = v
	}
	return &Container{
		ID:     summary.ID,
		Status: summary.State,
		Labels: labels,
	}
}

func (r *DockerRuntime) ListManagedSandboxIDs() []ManagedContainer {
	engine, err := r.engineOrError()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	items, err := engine.ListContainers(ctx, true, []string{ManagedLabel + "=true"})
	if err != nil {
		return nil
	}
	result := make([]ManagedContainer, 0, len(items))
	for _, item := range items {
		sandboxID := item.Labels[SandboxLabel]
		if sandboxID == "" {
			continue
		}
		result = append(result, ManagedContainer{SandboxID: sandboxID, Container: containerFromSummary(item)})
	}
	return result
}

func (r *DockerRuntime) ReloadContainer(container *Container) error {
	if container == nil {
		return nil
	}
	engine, err := r.engineOrError()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info, err := engine.InspectContainer(ctx, container.ID)
	if err != nil {
		return err
	}
	container.Info = info
	container.Status = info.State.Status
	if len(info.Config.Labels) > 0 {
		labels := make(map[string]string, len(info.Config.Labels))
		for k, v := range info.Config.Labels {
			labels[k] = v
		}
		container.Labels = labels
	}
	return nil
}

func (r *DockerRuntime) RemoveContainer(container *Container) {
	if container == nil {
		return
	}
	engine, err := r.engineOrError()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	info, err := engine.InspectContainer(ctx, container.ID)
	if err != nil {
		if errors.Is(err, dockerclient.ErrNotFound) {
			return
		}
	} else if info.State.Status == "running" {
		_ = engine.StopContainer(ctx, container.ID, 10)
	}
	if err := engine.RemoveContainer(ctx, container.ID); err != nil && !errors.Is(err, dockerclient.ErrNotFound) {
		shortID := container.ID
		if len(shortID) > 12 {
			shortID = shortID[:12]
		}
		log.Printf("Failed to remove container %s: %v", shortID, err)
	}
}

func (r *DockerRuntime) RemoveSandboxContainer(sandboxID string) {
	engine, err := r.engineOrError()
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	items, err := engine.ListContainers(ctx, true, []string{
		ManagedLabel + "=true",
		SandboxLabel + "=" + sandboxID,
	})
	cancel()
	if err != nil {
		return
	}
	for i := range items {
		r.RemoveContainer(containerFromSummary(items[i]))
	}
}

func (r *DockerRuntime) GetContainer(containerID *string) *Container {
	if containerID == nil || *containerID == "" {
		return nil
	}
	engine, err := r.engineOrError()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info, err := engine.InspectContainer(ctx, *containerID)
	if err != nil {
		return nil
	}
	container := &Container{ID: info.ID, Status: info.State.Status, Info: info}
	if len(info.Config.Labels) > 0 {
		container.Labels = make(map[string]string, len(info.Config.Labels))
		for k, v := range info.Config.Labels {
			container.Labels[k] = v
		}
	}
	return container
}

func extensionForcelist(ids []string) []string {
	const updateURL = "https://clients2.google.com/service/update2/crx"
	entries := make([]string, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, id+";"+updateURL)
	}
	return entries
}

func (r *DockerRuntime) CreateRuntimeContainer(sandbox store.Sandbox, workspacePaths map[string]string) (*Container, error) {
	settings := r.settings.Get()
	imageName := r.ResolveImage()
	if err := r.EnsureImage(imageName); err != nil {
		return nil, err
	}
	network := r.ResolveNetwork()
	dataMount, err := r.ResolveDataMount()
	if err != nil {
		return nil, err
	}
	sandboxID := sandbox.ID
	r.RemoveSandboxContainer(sandboxID)

	defaultURL := sandbox.URL
	if defaultURL == "" {
		defaultURL = settings.DefaultURL
	}
	locale := ""
	if sandbox.Locale != nil {
		locale = *sandbox.Locale
	}
	if locale == "" {
		locale = settings.DefaultLocale
	}
	env := map[string]string{
		"BROWSER_ROLE":          "runtime",
		"BROWSER_SANDBOX_ID":    sandboxID,
		"BROWSER_SANDBOX_DIR":   workspacePaths["base"],
		"BROWSER_DEFAULT_URL":   defaultURL,
		"BROWSER_WINDOW_WIDTH":  strconv.Itoa(sandbox.Width),
		"BROWSER_WINDOW_HEIGHT": strconv.Itoa(sandbox.Height),
		"BROWSER_LOCALE":        locale,
		"BROWSER_DISPLAY":       settings.Display,
		"BROWSER_DARK_MODE":     "false",
	}
	if settings.DarkMode {
		env["BROWSER_DARK_MODE"] = "true"
	}
	if settings.RuntimeGPU {
		env["BROWSER_GPU"] = "true"
	}
	if len(settings.ExtensionIDs) > 0 {
		env["BROWSER_EXTENSION_IDS"] = strings.Join(settings.ExtensionIDs, ",")
		policy, _ := json.Marshal(map[string]interface{}{
			"ExtensionInstallForcelist": extensionForcelist(settings.ExtensionIDs),
		})
		env["BROWSER_EXTENSION_POLICY_JSON"] = string(policy)
	}
	if sandbox.Timezone != nil && *sandbox.Timezone != "" {
		env["TZ"] = *sandbox.Timezone
	}
	hasProxy := false
	if sandbox.HTTPProxy != nil && *sandbox.HTTPProxy != "" {
		env["HTTP_PROXY"] = *sandbox.HTTPProxy
		env["http_proxy"] = *sandbox.HTTPProxy
		hasProxy = true
	}
	if sandbox.HTTPSProxy != nil && *sandbox.HTTPSProxy != "" {
		env["HTTPS_PROXY"] = *sandbox.HTTPSProxy
		env["https_proxy"] = *sandbox.HTTPSProxy
		hasProxy = true
	}
	noProxy := ""
	if sandbox.NoProxy != nil {
		noProxy = *sandbox.NoProxy
	}
	if noProxy == "" && hasProxy {
		noProxy = "localhost,127.0.0.1"
	}
	if noProxy != "" {
		env["NO_PROXY"] = noProxy
		env["no_proxy"] = noProxy
	}

	engine, err := r.engineOrError()
	if err != nil {
		return nil, err
	}
	createReq := dockerclient.CreateContainerRequest{
		Image:   imageName,
		Cmd:     []string{"runtime"},
		Name:    "docker-browser-sb-" + sandboxID,
		Env:     env,
		Labels:  map[string]string{ManagedLabel: "true", SandboxLabel: sandboxID},
		Network: network,
		Mounts: []dockerclient.MountSpec{{
			Type:     dataMount.MountType,
			Source:   dataMount.Source,
			Target:   settings.DataDir,
			ReadOnly: false,
		}},
		ShmSize:       1024 * 1024 * 1024,
		RestartPolicy: dockerclient.DefaultRestartPolicy,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	containerID, err := engine.CreateContainer(ctx, createReq)
	if err != nil {
		r.RemoveSandboxContainer(sandboxID)
		return nil, &ErrorWithLogs{Message: fmt.Sprintf("Unable to create runtime container: %v", err)}
	}
	if err := engine.StartContainer(ctx, containerID); err != nil {
		r.RemoveSandboxContainer(sandboxID)
		return nil, &ErrorWithLogs{Message: fmt.Sprintf("Unable to create runtime container: %v", err)}
	}
	return &Container{
		ID:     containerID,
		Status: "created",
		Labels: map[string]string{ManagedLabel: "true", SandboxLabel: sandboxID},
	}, nil
}

func (r *DockerRuntime) ContainerHost(container *Container, preferredNetwork string) string {
	if container == nil {
		return ""
	}
	if err := r.ReloadContainer(container); err != nil {
		return ""
	}
	networks := container.Info.NetworkSettings.Networks
	if preferredNetwork != "" {
		if endpoint, ok := networks[preferredNetwork]; ok && endpoint.IPAddress != "" {
			return endpoint.IPAddress
		}
	}
	names := make([]string, 0, len(networks))
	for name := range networks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if endpoint := networks[name]; endpoint.IPAddress != "" {
			return endpoint.IPAddress
		}
	}
	return container.Info.NetworkSettings.IPAddress
}

func (r *DockerRuntime) WaitForCDP(host string, port int, timeoutSec int) (map[string]interface{}, error) {
	deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	url := fmt.Sprintf("http://%s:%d/json/version", host, port)
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	lastError := ""
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err != nil {
			lastError = err.Error()
		} else {
			var payload map[string]interface{}
			decodeErr := json.NewDecoder(resp.Body).Decode(&payload)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decodeErr == nil && payload != nil {
				return payload, nil
			}
			if decodeErr != nil {
				lastError = decodeErr.Error()
			}
		}
		time.Sleep(400 * time.Millisecond)
	}
	if lastError == "" {
		lastError = url
	}
	return nil, &ErrorWithLogs{Message: "Browser CDP endpoint did not become ready: " + lastError}
}

func (r *DockerRuntime) ContainerLogs(container *Container, tail int) string {
	if container == nil {
		return ""
	}
	engine, err := r.engineOrError()
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	logs, err := engine.Logs(ctx, container.ID, tail)
	if err != nil {
		return ""
	}
	return logs
}

func (r *DockerRuntime) WindowScreenshot(containerID string) ([]byte, error) {
	engine, err := r.engineOrError()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if containerID == "" {
		return nil, &ErrorWithLogs{Message: "runtime container not found"}
	}
	if _, err := engine.InspectContainer(ctx, containerID); err != nil {
		return nil, &ErrorWithLogs{Message: "runtime container not found"}
	}
	remotePath := "/tmp/docker-browser-window.png"
	settings := r.settings.Get()
	exitCode, output, err := engine.Exec(ctx, containerID, []string{"scrot", "-o", remotePath}, []string{"DISPLAY=" + settings.Display})
	if err != nil {
		return nil, &ErrorWithLogs{Message: fmt.Sprintf("window screenshot failed: %v", err)}
	}
	if exitCode != 0 {
		return nil, &ErrorWithLogs{Message: "window screenshot failed: " + strings.ToValidUTF8(string(output), "\uFFFD")}
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_, _, _ = engine.Exec(cleanupCtx, containerID, []string{"rm", "-f", remotePath}, nil)
	}()
	data, err := engine.Archive(ctx, containerID, remotePath)
	if err != nil {
		return nil, &ErrorWithLogs{Message: fmt.Sprintf("unable to read window screenshot: %v", err)}
	}
	reader := tar.NewReader(bytes.NewReader(data))
	header, err := reader.Next()
	if err == io.EOF {
		return nil, &ErrorWithLogs{Message: "window screenshot archive is empty"}
	}
	if err != nil {
		return nil, &ErrorWithLogs{Message: fmt.Sprintf("unable to read window screenshot: %v", err)}
	}
	if header.Typeflag == tar.TypeDir {
		return nil, &ErrorWithLogs{Message: "window screenshot file missing from archive"}
	}
	extracted, err := io.ReadAll(reader)
	if err != nil {
		return nil, &ErrorWithLogs{Message: fmt.Sprintf("unable to read window screenshot: %v", err)}
	}
	return extracted, nil
}
