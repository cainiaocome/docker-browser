package config

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Settings is the controller's effective runtime configuration.
type Settings struct {
	AppName                 string
	AdminToken              string
	TicketSecret            string
	TicketSecretIsGenerated bool
	DataDir                 string
	RuntimeImage            *string
	RuntimeNetwork          *string
	PublicURL               *string
	ForwardedAllowIPs       string
	DefaultURL              string
	DefaultWidth            int
	DefaultHeight           int
	DefaultLocale           string
	DefaultTimezone         *string
	TicketTTLSec            int
	SessionCookieTTLSec     int
	MaxUploadBytes          int
	StartTimeoutSec         int
	ReconcileIntervalSec    int
	RuntimeGPU              bool
	DarkMode                bool
	CDPPort                 int
	SessionPort             int
	VNCPort                 int
	Display                 string
}

func (s Settings) SandboxesDir() string {
	return filepath.Join(s.DataDir, "sandboxes")
}

func (s Settings) StateFile() string {
	return filepath.Join(s.DataDir, "sandboxes.json")
}

func (s Settings) SettingsFile() string {
	return filepath.Join(s.DataDir, "settings.json")
}

func (s Settings) SandboxDir(id string) string {
	return filepath.Join(s.SandboxesDir(), id)
}

func (s Settings) SandboxWorkspaceDir(id string) string {
	return filepath.Join(s.SandboxDir(id), "workspace")
}

func envInt(name string, def int) int {
	value, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(value) == "" {
		return def
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return def
	}
	return parsed
}

func envBool(name string, def bool) bool {
	value, ok := os.LookupEnv(name)
	if !ok {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func envTrimmed(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}

func optionalString(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func expandUser(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func generatedSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// Load reads settings from the environment and fills defaults matching the
// original controller behavior.
func Load() (Settings, error) {
	secret := envTrimmed("BROWSER_TICKET_SECRET")
	generated := secret == ""
	if generated {
		var err error
		secret, err = generatedSecret()
		if err != nil {
			return Settings{}, fmt.Errorf("generate ticket secret: %w", err)
		}
	}

	dataDir := expandUser(os.Getenv("BROWSER_DATA_DIR"))
	if strings.TrimSpace(dataDir) == "" {
		dataDir = "/data"
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return Settings{}, fmt.Errorf("resolve data dir: %w", err)
	}
	dataDir = filepath.Clean(absDir)

	var publicURL *string
	if value := strings.TrimRight(strings.TrimSpace(os.Getenv("BROWSER_PUBLIC_URL")), "/"); value != "" {
		publicURL = &value
	}

	defaultURL := os.Getenv("BROWSER_DEFAULT_URL")
	if _, ok := os.LookupEnv("BROWSER_DEFAULT_URL"); !ok {
		defaultURL = "https://example.com"
	}
	defaultLocale := os.Getenv("BROWSER_DEFAULT_LOCALE")
	if _, ok := os.LookupEnv("BROWSER_DEFAULT_LOCALE"); !ok {
		defaultLocale = "en-US"
	}
	forwarded := os.Getenv("BROWSER_FORWARDED_ALLOW_IPS")
	if _, ok := os.LookupEnv("BROWSER_FORWARDED_ALLOW_IPS"); !ok {
		forwarded = "127.0.0.1"
	}
	appName := os.Getenv("BROWSER_APP_NAME")
	if _, ok := os.LookupEnv("BROWSER_APP_NAME"); !ok {
		appName = "docker-browser"
	}
	adminToken := os.Getenv("BROWSER_ADMIN_TOKEN")
	if _, ok := os.LookupEnv("BROWSER_ADMIN_TOKEN"); !ok {
		adminToken = "dev-admin-token"
	}

	return Settings{
		AppName:                 appName,
		AdminToken:              adminToken,
		TicketSecret:            secret,
		TicketSecretIsGenerated: generated,
		DataDir:                 dataDir,
		RuntimeImage:            optionalString(os.Getenv("BROWSER_RUNTIME_IMAGE")),
		RuntimeNetwork:          optionalString(os.Getenv("BROWSER_RUNTIME_NETWORK")),
		PublicURL:               publicURL,
		ForwardedAllowIPs:       forwarded,
		DefaultURL:              defaultURL,
		DefaultWidth:            envInt("BROWSER_DEFAULT_WIDTH", 1920),
		DefaultHeight:           envInt("BROWSER_DEFAULT_HEIGHT", 1080),
		DefaultLocale:           defaultLocale,
		DefaultTimezone:         optionalString(os.Getenv("BROWSER_DEFAULT_TIMEZONE")),
		TicketTTLSec:            envInt("BROWSER_TICKET_TTL_SEC", 31536000),
		SessionCookieTTLSec:     envInt("BROWSER_SESSION_COOKIE_TTL_SEC", 12*3600),
		MaxUploadBytes:          envInt("BROWSER_MAX_UPLOAD_BYTES", 100*1024*1024),
		StartTimeoutSec:         envInt("BROWSER_START_TIMEOUT_SEC", 45),
		ReconcileIntervalSec:    envInt("BROWSER_RECONCILE_INTERVAL_SEC", 15),
		RuntimeGPU:              envBool("BROWSER_GPU", false),
		DarkMode:                envBool("BROWSER_DARK_MODE", true),
		CDPPort:                 9223,
		SessionPort:             6080,
		VNCPort:                 5900,
		Display:                 ":99",
	}, nil
}

// Holder provides race-safe access to the effective settings shared by the
// server, manager, and runtime.
type Holder struct {
	mu    sync.RWMutex
	value Settings
}

func NewHolder(initial Settings) *Holder {
	return &Holder{value: initial}
}

func (h *Holder) Get() Settings {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.value
}

func (h *Holder) Set(settings Settings) {
	h.mu.Lock()
	h.value = settings
	h.mu.Unlock()
}
