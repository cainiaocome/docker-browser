package manager

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cainiaocome/docker-browser/src/internal/config"
	"github.com/cainiaocome/docker-browser/src/internal/runtime"
	"github.com/cainiaocome/docker-browser/src/internal/store"
)

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

type LifecycleError struct {
	Message    string
	StatusCode int
}

func (e *LifecycleError) Error() string {
	return e.Message
}

type CreateOptions struct {
	Name       *string
	URL        *string
	Width      *int
	Height     *int
	Locale     *string
	Timezone   *string
	HTTPProxy  *string
	HTTPSProxy *string
	NoProxy    *string
}

type UpdateOptions struct {
	Name       *string
	URL        *string
	Locale     *string
	Timezone   *string
	HTTPProxy  *string
	HTTPSProxy *string
	NoProxy    *string
}

type PageInfo struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	URL   string `json:"url"`
	Type  string `json:"type"`
}

type BrowserInfo struct {
	SandboxID       string     `json:"sandbox_id"`
	BrowserVersion  *string    `json:"browser_version"`
	ProtocolVersion *string    `json:"protocol_version"`
	Pages           []PageInfo `json:"pages"`
	ActivePage      *PageInfo  `json:"active_page"`
	Error           string     `json:"error,omitempty"`
}

type FileEntry struct {
	Name       string  `json:"name"`
	Path       string  `json:"path"`
	IsDir      bool    `json:"is_dir"`
	Size       int64   `json:"size"`
	ModifiedAt float64 `json:"modified_at"`
}

type Manager struct {
	mu       sync.Mutex
	settings *config.Holder
	Store    *store.Store
	Runtime  runtime.Runtime
}

func New(settings *config.Holder) *Manager {
	return NewWithRuntime(settings, runtime.New(settings))
}

func NewWithRuntime(settings *config.Holder, rt runtime.Runtime) *Manager {
	if rt == nil {
		rt = runtime.New(settings)
	}
	return &Manager{
		settings: settings,
		Store:    store.New(settings.Get().DataDir),
		Runtime:  rt,
	}
}

func (m *Manager) Settings() config.Settings {
	return m.settings.Get()
}

func (m *Manager) Startup() {
	m.Store.Load()
	m.Reconcile()
}

func (m *Manager) Reconcile() {
	m.mu.Lock()
	defer m.mu.Unlock()
	known := map[string]bool{}
	for _, item := range m.Store.All() {
		known[item.ID] = true
	}
	for _, managed := range m.Runtime.ListManagedSandboxIDs() {
		if !known[managed.SandboxID] {
			log.Printf("Removing orphaned runtime container for %s", managed.SandboxID)
			m.Runtime.RemoveContainer(managed.Container)
		}
	}
	for _, sandbox := range m.Store.All() {
		id := sandbox.ID
		container := m.Runtime.FindContainer(id)
		if container == nil {
			if sandbox.Status == "running" || sandbox.Status == "starting" {
				_, _ = m.Store.Update(id, map[string]interface{}{
					"status":       "stopped",
					"container_id": nil,
					"host":         nil,
					"error":        "runtime container is no longer present; start the sandbox again",
				})
			}
			continue
		}
		status := "unknown"
		if err := m.Runtime.ReloadContainer(container); err == nil {
			status = container.Status
		}
		switch {
		case status == "running":
			host := m.Runtime.ContainerHost(container, m.Runtime.ResolveNetwork())
			_, _ = m.Store.Update(id, map[string]interface{}{
				"status":       "running",
				"container_id": container.ID,
				"host":         host,
				"error":        nil,
			})
		case sandbox.Status == "running" || sandbox.Status == "starting":
			_, _ = m.Store.Update(id, map[string]interface{}{
				"status":       "error",
				"container_id": container.ID,
				"host":         nil,
				"error":        fmt.Sprintf("runtime container is %s", status),
			})
		case sandbox.Status == "error":
			message := ""
			if sandbox.Error != nil {
				message = *sandbox.Error
			}
			if message == "" {
				message = fmt.Sprintf("runtime container is %s", status)
			}
			_, _ = m.Store.Update(id, map[string]interface{}{
				"status":       "error",
				"container_id": container.ID,
				"error":        message,
			})
		default:
			m.Runtime.RemoveContainer(container)
		}
	}
}

func (m *Manager) require(ref string) (store.Sandbox, error) {
	sandbox, ok := m.Store.Get(ref)
	if !ok {
		return store.Sandbox{}, &LifecycleError{Message: fmt.Sprintf("sandbox '%s' not found", ref), StatusCode: 404}
	}
	return sandbox, nil
}

func (m *Manager) validateName(name string, excludeID string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", nil
	}
	if !namePattern.MatchString(name) {
		return "", &LifecycleError{
			Message:    "name must be 1-63 characters and use letters, numbers, dots, underscores, or hyphens",
			StatusCode: 400,
		}
	}
	if m.Store.NameInUse(name, excludeID) {
		return "", &LifecycleError{
			Message:    fmt.Sprintf("sandbox name '%s' is already in use", name),
			StatusCode: 409,
		}
	}
	return name, nil
}

func randomSandboxID() string {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return "sb_" + hex.EncodeToString(buf)
}

func stringPtr(value string) *string {
	return &value
}

func (m *Manager) Create(options CreateOptions) (store.Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	settings := m.settings.Get()
	name := ""
	if options.Name != nil {
		validated, err := m.validateName(*options.Name, "")
		if err != nil {
			return store.Sandbox{}, err
		}
		name = validated
	}
	id := randomSandboxID()
	for {
		if _, exists := m.Store.GetByID(id); !exists {
			break
		}
		id = randomSandboxID()
	}
	if name == "" {
		name = "sandbox-" + strings.TrimPrefix(id, "sb_")
	}
	url := settings.DefaultURL
	if options.URL != nil && *options.URL != "" {
		url = *options.URL
	}
	width := settings.DefaultWidth
	if options.Width != nil && *options.Width != 0 {
		width = *options.Width
	}
	height := settings.DefaultHeight
	if options.Height != nil && *options.Height != 0 {
		height = *options.Height
	}
	locale := settings.DefaultLocale
	if options.Locale != nil && *options.Locale != "" {
		locale = *options.Locale
	}
	var timezone *string
	if options.Timezone != nil && *options.Timezone != "" {
		value := *options.Timezone
		timezone = &value
	} else if settings.DefaultTimezone != nil {
		timezone = stringPtr(*settings.DefaultTimezone)
	}
	var httpProxy, httpsProxy, noProxy *string
	if options.HTTPProxy != nil && *options.HTTPProxy != "" {
		httpProxy = stringPtr(*options.HTTPProxy)
	}
	if options.HTTPSProxy != nil && *options.HTTPSProxy != "" {
		httpsProxy = stringPtr(*options.HTTPSProxy)
	}
	if options.NoProxy != nil && *options.NoProxy != "" {
		noProxy = stringPtr(*options.NoProxy)
	}
	now := store.UTCNow()
	record := store.Sandbox{
		ID:           id,
		Name:         name,
		Status:       "starting",
		CreatedAt:    now,
		UpdatedAt:    now,
		LastActiveAt: now,
		URL:          url,
		Width:        width,
		Height:       height,
		Locale:       stringPtr(locale),
		Timezone:     timezone,
		HTTPProxy:    httpProxy,
		HTTPSProxy:   httpsProxy,
		NoProxy:      noProxy,
		CDPPort:      settings.CDPPort,
		SessionPort:  settings.SessionPort,
	}
	if _, err := m.Store.EnsureDirs(id); err != nil {
		return store.Sandbox{}, &LifecycleError{Message: fmt.Sprintf("failed to start sandbox: %v", err), StatusCode: 502}
	}
	if _, err := m.Store.Add(record); err != nil {
		return store.Sandbox{}, &LifecycleError{Message: fmt.Sprintf("failed to start sandbox: %v", err), StatusCode: 502}
	}
	result, err := m.launch(id)
	if err != nil {
		var lifecycle *LifecycleError
		if errors.As(err, &lifecycle) {
			return store.Sandbox{}, lifecycle
		}
		message := err.Error()
		var runtimeErr *runtime.ErrorWithLogs
		if errors.As(err, &runtimeErr) {
			message = runtimeErr.Message
		}
		_, _ = m.Store.Update(id, map[string]interface{}{
			"status":       "error",
			"error":        message,
			"container_id": nil,
			"host":         nil,
		})
		return store.Sandbox{}, &LifecycleError{Message: "failed to start sandbox: " + message, StatusCode: 502}
	}
	return result, nil
}

func (m *Manager) launch(sandboxID string) (store.Sandbox, error) {
	sandbox, ok := m.Store.GetByID(sandboxID)
	if !ok {
		return store.Sandbox{}, &LifecycleError{Message: "sandbox not found", StatusCode: 404}
	}
	paths, err := m.Store.EnsureDirs(sandboxID)
	if err != nil {
		return store.Sandbox{}, err
	}
	var container *runtime.Container
	settings := m.settings.Get()
	cleanup := func() {
		logs := m.Runtime.ContainerLogs(container, 120)
		if logs != "" {
			if len(logs) > 4000 {
				logs = logs[len(logs)-4000:]
			}
			log.Printf("Runtime startup logs for %s:\n%s", sandboxID, logs)
		}
		m.Runtime.RemoveContainer(container)
	}
	container, err = m.Runtime.CreateRuntimeContainer(sandbox, paths)
	if err != nil {
		cleanup()
		return store.Sandbox{}, err
	}
	host := m.Runtime.ContainerHost(container, m.Runtime.ResolveNetwork())
	if host == "" {
		cleanup()
		return store.Sandbox{}, &runtime.ErrorWithLogs{Message: "runtime container has no reachable IP address"}
	}
	if _, err := m.Runtime.WaitForCDP(host, settings.CDPPort, settings.StartTimeoutSec); err != nil {
		logs := m.Runtime.ContainerLogs(container, 120)
		var runtimeErr *runtime.ErrorWithLogs
		if errors.As(err, &runtimeErr) {
			runtimeErr.Logs = logs
			cleanup()
			return store.Sandbox{}, runtimeErr
		}
		cleanup()
		return store.Sandbox{}, &runtime.ErrorWithLogs{Message: err.Error(), Logs: logs}
	}
	now := store.UTCNow()
	return m.Store.Update(sandboxID, map[string]interface{}{
		"status":         "running",
		"container_id":   container.ID,
		"host":           host,
		"error":          nil,
		"last_active_at": now,
	})
}

func (m *Manager) handleStartFailure(id string, err error, prefix string) error {
	var lifecycle *LifecycleError
	if errors.As(err, &lifecycle) {
		return lifecycle
	}
	message := err.Error()
	var runtimeErr *runtime.ErrorWithLogs
	if errors.As(err, &runtimeErr) {
		message = runtimeErr.Message
	}
	_, _ = m.Store.Update(id, map[string]interface{}{
		"status":       "error",
		"error":        message,
		"container_id": nil,
		"host":         nil,
	})
	return &LifecycleError{Message: prefix + message, StatusCode: 502}
}

func (m *Manager) Start(ref string) (store.Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sandbox, err := m.require(ref)
	if err != nil {
		return store.Sandbox{}, err
	}
	if sandbox.Status == "running" {
		container := m.Runtime.FindContainer(sandbox.ID)
		if container != nil {
			if err := m.Runtime.ReloadContainer(container); err == nil && container.Status == "running" {
				return sandbox, nil
			}
		}
	}
	if _, err := m.Store.Update(sandbox.ID, map[string]interface{}{"status": "starting", "error": nil}); err != nil {
		return store.Sandbox{}, err
	}
	result, err := m.launch(sandbox.ID)
	if err != nil {
		return store.Sandbox{}, m.handleStartFailure(sandbox.ID, err, "failed to start sandbox: ")
	}
	return result, nil
}

func (m *Manager) Stop(ref string) (store.Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sandbox, err := m.require(ref)
	if err != nil {
		return store.Sandbox{}, err
	}
	m.Runtime.RemoveSandboxContainer(sandbox.ID)
	return m.Store.Update(sandbox.ID, map[string]interface{}{
		"status":       "stopped",
		"container_id": nil,
		"host":         nil,
		"error":        nil,
	})
}

func (m *Manager) Restart(ref string) (store.Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sandbox, err := m.require(ref)
	if err != nil {
		return store.Sandbox{}, err
	}
	m.Runtime.RemoveSandboxContainer(sandbox.ID)
	if _, err := m.Store.Update(sandbox.ID, map[string]interface{}{
		"status":       "starting",
		"container_id": nil,
		"host":         nil,
		"error":        nil,
	}); err != nil {
		return store.Sandbox{}, err
	}
	result, err := m.launch(sandbox.ID)
	if err != nil {
		return store.Sandbox{}, m.handleStartFailure(sandbox.ID, err, "failed to restart sandbox: ")
	}
	return result, nil
}

func (m *Manager) Delete(ref string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sandbox, err := m.require(ref)
	if err != nil {
		return "", err
	}
	m.Runtime.RemoveSandboxContainer(sandbox.ID)
	m.Store.DeleteFiles(sandbox.ID)
	if err := m.Store.Delete(sandbox.ID); err != nil {
		return "", err
	}
	return sandbox.ID, nil
}

func (m *Manager) Update(ref string, options UpdateOptions) (store.Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sandbox, err := m.require(ref)
	if err != nil {
		return store.Sandbox{}, err
	}
	fields := map[string]interface{}{}
	if options.Name != nil {
		validated, err := m.validateName(*options.Name, sandbox.ID)
		if err != nil {
			return store.Sandbox{}, err
		}
		if validated != "" {
			fields["name"] = validated
		}
	}
	if options.URL != nil && *options.URL != "" {
		fields["url"] = *options.URL
	}
	for key, value := range map[string]*string{
		"locale":      options.Locale,
		"timezone":    options.Timezone,
		"http_proxy":  options.HTTPProxy,
		"https_proxy": options.HTTPSProxy,
		"no_proxy":    options.NoProxy,
	} {
		if value != nil {
			if *value == "" {
				fields[key] = nil
			} else {
				fields[key] = *value
			}
		}
	}
	if len(fields) == 0 {
		return sandbox, nil
	}
	return m.Store.Update(sandbox.ID, fields)
}

func (m *Manager) RequireRunning(ref string) (store.Sandbox, error) {
	sandbox, ok := m.Store.Get(ref)
	if !ok {
		return store.Sandbox{}, &LifecycleError{Message: fmt.Sprintf("sandbox '%s' not found", ref), StatusCode: 404}
	}
	if sandbox.Status != "running" || sandbox.ContainerID == nil || *sandbox.ContainerID == "" || sandbox.Host == nil || *sandbox.Host == "" {
		return store.Sandbox{}, &LifecycleError{
			Message:    fmt.Sprintf("sandbox %s is %s; start it first", sandbox.ID, sandbox.Status),
			StatusCode: 409,
		}
	}
	return sandbox, nil
}

func (m *Manager) Logs(ref string, tail int) (string, error) {
	sandbox, err := m.require(ref)
	if err != nil {
		return "", err
	}
	container := m.Runtime.FindContainer(sandbox.ID)
	if tail < 1 {
		tail = 1
	}
	if tail > 2000 {
		tail = 2000
	}
	return m.Runtime.ContainerLogs(container, tail), nil
}

func (m *Manager) BrowserInfo(ref string) (BrowserInfo, error) {
	sandbox, err := m.RequireRunning(ref)
	if err != nil {
		return BrowserInfo{}, err
	}
	settings := m.settings.Get()
	port := sandbox.CDPPort
	if port == 0 {
		port = settings.CDPPort
	}
	host := ""
	if sandbox.Host != nil {
		host = *sandbox.Host
	}
	result := BrowserInfo{
		SandboxID: sandbox.ID,
		Pages:     make([]PageInfo, 0),
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}
	base := fmt.Sprintf("http://%s:%d", host, port)
	resp, err := client.Get(base + "/json/version")
	if err != nil {
		result.Error = fmt.Sprintf("browser version unavailable: %v", err)
	} else {
		var version map[string]interface{}
		decodeErr := json.NewDecoder(resp.Body).Decode(&version)
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			result.Error = fmt.Sprintf("browser version unavailable: HTTP %d", resp.StatusCode)
		} else if decodeErr != nil {
			result.Error = fmt.Sprintf("browser version unavailable: %v", decodeErr)
		} else {
			if value, ok := version["Browser"].(string); ok {
				result.BrowserVersion = &value
			}
			if value, ok := version["Protocol-Version"].(string); ok {
				result.ProtocolVersion = &value
			}
		}
	}
	listResp, err := client.Get(base + "/json/list")
	if err != nil {
		if result.Error == "" {
			result.Error = fmt.Sprintf("page list unavailable: %v", err)
		}
		return result, nil
	}
	var rawList []interface{}
	decodeErr := json.NewDecoder(listResp.Body).Decode(&rawList)
	_ = listResp.Body.Close()
	if listResp.StatusCode < 200 || listResp.StatusCode >= 300 {
		if result.Error == "" {
			result.Error = fmt.Sprintf("page list unavailable: HTTP %d", listResp.StatusCode)
		}
		return result, nil
	}
	if decodeErr != nil {
		if result.Error == "" {
			result.Error = fmt.Sprintf("page list unavailable: %v", decodeErr)
		}
		return result, nil
	}
	for _, rawTarget := range rawList {
		target, ok := rawTarget.(map[string]interface{})
		if !ok || target["type"] != "page" {
			continue
		}
		page := PageInfo{}
		if value, ok := target["id"].(string); ok {
			page.ID = value
		}
		if value, ok := target["title"].(string); ok {
			page.Title = value
		}
		if value, ok := target["url"].(string); ok {
			page.URL = value
		}
		if value, ok := target["type"].(string); ok {
			page.Type = value
		}
		result.Pages = append(result.Pages, page)
	}
	if len(result.Pages) > 0 {
		active := result.Pages[0]
		result.ActivePage = &active
	}
	return result, nil
}

func resolvePathWithSymlinks(path string) (string, error) {
	current := filepath.Clean(path)
	suffix := make([]string, 0)
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			// EvalSymlinks can return ENOTDIR or permission errors; treat as invalid.
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		suffix = append(suffix, filepath.Base(current))
		current = parent
	}
}

func withinWorkspace(workspace, target string) bool {
	rel, err := filepath.Rel(workspace, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func (m *Manager) workspaceFor(ref string) (store.Sandbox, string, error) {
	sandbox, err := m.require(ref)
	if err != nil {
		return store.Sandbox{}, "", err
	}
	settings := m.settings.Get()
	workspace := settings.SandboxWorkspaceDir(sandbox.ID)
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		return store.Sandbox{}, "", err
	}
	realWorkspace, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		realWorkspace, err = filepath.Abs(workspace)
		if err != nil {
			return store.Sandbox{}, "", err
		}
	}
	return sandbox, filepath.Clean(realWorkspace), nil
}

func safePath(workspace, relativePath string) (string, error) {
	rel := strings.TrimLeft(strings.TrimSpace(relativePath), "/")
	if rel != "" {
		for _, segment := range strings.Split(rel, "/") {
			if segment == ".." {
				return "", &LifecycleError{Message: "path traversal is not allowed", StatusCode: 400}
			}
		}
	}
	candidate := workspace
	if rel != "" {
		candidate = filepath.Join(workspace, filepath.FromSlash(rel))
	}
	resolved, err := resolvePathWithSymlinks(candidate)
	if err != nil {
		return "", &LifecycleError{Message: fmt.Sprintf("unable to resolve path: %v", err), StatusCode: 400}
	}
	if !withinWorkspace(workspace, resolved) {
		return "", &LifecycleError{Message: "path must stay within the sandbox workspace", StatusCode: 400}
	}
	return resolved, nil
}

func (m *Manager) ListFiles(ref, relativePath string) ([]FileEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, workspace, err := m.workspaceFor(ref)
	if err != nil {
		return nil, err
	}
	target, err := safePath(workspace, relativePath)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &LifecycleError{Message: "path not found", StatusCode: 404}
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, &LifecycleError{Message: "path is not a directory", StatusCode: 400}
	}
	dirEntries, err := os.ReadDir(target)
	if err != nil {
		return nil, err
	}
	entries := make([]FileEntry, 0, len(dirEntries))
	for _, dirEntry := range dirEntries {
		entryPath := filepath.Join(target, dirEntry.Name())
		entryInfo, err := os.Stat(entryPath)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(workspace, entryPath)
		if err != nil {
			continue
		}
		entries = append(entries, FileEntry{
			Name:       dirEntry.Name(),
			Path:       filepath.ToSlash(rel),
			IsDir:      entryInfo.IsDir(),
			Size:       entryInfo.Size(),
			ModifiedAt: float64(entryInfo.ModTime().UnixNano()) / 1e9,
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	return entries, nil
}

func (m *Manager) WriteFile(ref, relativePath string, data []byte) (map[string]interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, workspace, err := m.workspaceFor(ref)
	if err != nil {
		return nil, err
	}
	if relativePath == "" || strings.HasSuffix(relativePath, "/") {
		return nil, &LifecycleError{Message: "a file path is required", StatusCode: 400}
	}
	target, err := safePath(workspace, relativePath)
	if err != nil {
		return nil, err
	}
	info, statErr := os.Stat(target)
	if target == workspace || (statErr == nil && info.IsDir()) {
		return nil, &LifecycleError{Message: "target path is a directory", StatusCode: 400}
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(target, data, 0o644); err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(workspace, target)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{"path": filepath.ToSlash(rel), "size": len(data)}, nil
}

func (m *Manager) FilePath(ref, relativePath string) (string, store.Sandbox, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sandbox, workspace, err := m.workspaceFor(ref)
	if err != nil {
		return "", store.Sandbox{}, err
	}
	target, err := safePath(workspace, relativePath)
	if err != nil {
		return "", store.Sandbox{}, err
	}
	info, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", store.Sandbox{}, &LifecycleError{Message: "file not found", StatusCode: 404}
		}
		return "", store.Sandbox{}, err
	}
	if !info.Mode().IsRegular() {
		return "", store.Sandbox{}, &LifecycleError{Message: "path is not a file", StatusCode: 400}
	}
	return target, sandbox, nil
}

func (m *Manager) DeleteFile(ref, relativePath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, workspace, err := m.workspaceFor(ref)
	if err != nil {
		return err
	}
	target, err := safePath(workspace, relativePath)
	if err != nil {
		return err
	}
	if target == workspace {
		return &LifecycleError{Message: "cannot delete the workspace root", StatusCode: 400}
	}
	info, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &LifecycleError{Message: "file not found", StatusCode: 404}
		}
		return err
	}
	if info.IsDir() {
		return os.RemoveAll(target)
	}
	return os.Remove(target)
}
