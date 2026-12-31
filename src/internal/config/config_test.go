package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func clearBrowserEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "BROWSER_") {
			oldKey, oldValue := key, value
			t.Cleanup(func() {
				if err := os.Setenv(oldKey, oldValue); err != nil {
					t.Errorf("restore env %s: %v", oldKey, err)
				}
			})
			if err := os.Unsetenv(key); err != nil {
				t.Fatalf("unset env %s: %v", key, err)
			}
		}
	}
}

func setCleanEnv(t *testing.T, key, value string) {
	t.Helper()
	t.Setenv(key, value)
}

func TestDefaultsWithoutEnvironment(t *testing.T) {
	clearBrowserEnv(t)
	settings, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if settings.AppName != "docker-browser" || settings.AdminToken != "dev-admin-token" {
		t.Fatalf("unexpected defaults: %+v", settings)
	}
	if !settings.TicketSecretIsGenerated || len(settings.TicketSecret) < 40 {
		t.Fatalf("expected generated secret, got generated=%v len=%d", settings.TicketSecretIsGenerated, len(settings.TicketSecret))
	}
	if settings.DataDir != filepath.Clean("/data") {
		t.Fatalf("data dir = %q", settings.DataDir)
	}
	if settings.RuntimeImage != nil || settings.RuntimeNetwork != nil || settings.PublicURL != nil || settings.DefaultTimezone != nil {
		t.Fatalf("expected nil optional fields: %+v", settings)
	}
	if settings.ForwardedAllowIPs != "127.0.0.1" || settings.DefaultURL != "https://example.com" {
		t.Fatalf("unexpected defaults: %+v", settings)
	}
	if settings.DefaultWidth != 1920 || settings.DefaultHeight != 1080 || settings.DefaultLocale != "en-US" {
		t.Fatalf("unexpected defaults: %+v", settings)
	}
	if settings.TicketTTLSec != 31536000 || settings.SessionCookieTTLSec != 43200 || settings.MaxUploadBytes != 100*1024*1024 {
		t.Fatalf("unexpected defaults: %+v", settings)
	}
	if settings.StartTimeoutSec != 45 || settings.ReconcileIntervalSec != 15 {
		t.Fatalf("unexpected defaults: %+v", settings)
	}
	if settings.RuntimeGPU || !settings.DarkMode || len(settings.ExtensionIDs) != 0 {
		t.Fatalf("unexpected bool defaults: %+v", settings)
	}
	if settings.CDPPort != 9223 || settings.SessionPort != 6080 || settings.VNCPort != 5900 || settings.Display != ":99" {
		t.Fatalf("unexpected ports: %+v", settings)
	}
}

func TestExplicitEnvironmentValues(t *testing.T) {
	clearBrowserEnv(t)
	tmp := t.TempDir()
	values := map[string]string{
		"BROWSER_APP_NAME":               "my-browser",
		"BROWSER_ADMIN_TOKEN":            "secret-token",
		"BROWSER_TICKET_SECRET":          "stable-secret",
		"BROWSER_DATA_DIR":               filepath.Join(tmp, "custom-data"),
		"BROWSER_RUNTIME_IMAGE":          "example/runtime:1",
		"BROWSER_RUNTIME_NETWORK":        "custom-net",
		"BROWSER_PUBLIC_URL":             "https://browser.example.com/",
		"BROWSER_FORWARDED_ALLOW_IPS":    "10.0.0.0/8,127.0.0.1",
		"BROWSER_DEFAULT_URL":            "https://start.example.com",
		"BROWSER_DEFAULT_WIDTH":          "1280",
		"BROWSER_DEFAULT_HEIGHT":         "720",
		"BROWSER_DEFAULT_LOCALE":         "zh-CN",
		"BROWSER_DEFAULT_TIMEZONE":       " Asia/Shanghai ",
		"BROWSER_TICKET_TTL_SEC":         "120",
		"BROWSER_SESSION_COOKIE_TTL_SEC": "600",
		"BROWSER_MAX_UPLOAD_BYTES":       "2048",
		"BROWSER_START_TIMEOUT_SEC":      "12",
		"BROWSER_RECONCILE_INTERVAL_SEC": "30",
		"BROWSER_GPU":                    "true",
		"BROWSER_DARK_MODE":              "false",
		"BROWSER_EXTENSION_IDS":          "ddkjiahejlhfcafbddmgiahcphecmpfh, aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa, ddkjiahejlhfcafbddmgiahcphecmpfh",
	}
	for key, value := range values {
		setCleanEnv(t, key, value)
	}
	settings, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if settings.AppName != "my-browser" || settings.AdminToken != "secret-token" || settings.TicketSecret != "stable-secret" || settings.TicketSecretIsGenerated {
		t.Fatalf("unexpected identity settings: %+v", settings)
	}
	if settings.DataDir != filepath.Join(tmp, "custom-data") {
		t.Fatalf("data dir = %q", settings.DataDir)
	}
	if settings.RuntimeImage == nil || *settings.RuntimeImage != "example/runtime:1" ||
		settings.RuntimeNetwork == nil || *settings.RuntimeNetwork != "custom-net" ||
		settings.PublicURL == nil || *settings.PublicURL != "https://browser.example.com" {
		t.Fatalf("unexpected optional values: %+v", settings)
	}
	if settings.ForwardedAllowIPs != "10.0.0.0/8,127.0.0.1" || settings.DefaultURL != "https://start.example.com" {
		t.Fatalf("unexpected defaults: %+v", settings)
	}
	if settings.DefaultWidth != 1280 || settings.DefaultHeight != 720 || settings.DefaultLocale != "zh-CN" {
		t.Fatalf("unexpected defaults: %+v", settings)
	}
	if settings.DefaultTimezone == nil || *settings.DefaultTimezone != "Asia/Shanghai" {
		t.Fatalf("timezone = %v", settings.DefaultTimezone)
	}
	if settings.TicketTTLSec != 120 || settings.SessionCookieTTLSec != 600 || settings.MaxUploadBytes != 2048 ||
		settings.StartTimeoutSec != 12 || settings.ReconcileIntervalSec != 30 {
		t.Fatalf("unexpected limits: %+v", settings)
	}
	if !settings.RuntimeGPU || settings.DarkMode {
		t.Fatalf("unexpected bools: %+v", settings)
	}
	if len(settings.ExtensionIDs) != 2 || settings.ExtensionIDs[0] != "ddkjiahejlhfcafbddmgiahcphecmpfh" || settings.ExtensionIDs[1] != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("extension ids = %v", settings.ExtensionIDs)
	}
}

func TestExtensionIDParsing(t *testing.T) {
	valid := "ddkjiahejlhfcafbddmgiahcphecmpfh"
	if got := ParseExtensionIDs("  " + strings.ToUpper(valid) + ",\n" + valid + " "); len(got) != 1 || got[0] != valid {
		t.Fatalf("parsed = %v", got)
	}
	if got := ParseExtensionIDs("not-an-id, " + valid); len(got) != 1 || got[0] != valid {
		t.Fatalf("invalid entries should be ignored: %v", got)
	}
	if got := ParseExtensionIDs(""); len(got) != 0 {
		t.Fatalf("empty = %v", got)
	}
}

func TestBoolParsing(t *testing.T) {
	clearBrowserEnv(t)
	for _, value := range []string{"1", "true", "TRUE", "yes", "on"} {
		t.Run("gpu-true-"+value, func(t *testing.T) {
			clearBrowserEnv(t)
			setCleanEnv(t, "BROWSER_GPU", value)
			settings, _ := Load()
			if !settings.RuntimeGPU {
				t.Fatalf("%q should enable GPU", value)
			}
		})
	}
	for _, value := range []string{"0", "false", "FALSE", "no", "off", "", "nonsense"} {
		t.Run("gpu-false-"+value, func(t *testing.T) {
			clearBrowserEnv(t)
			setCleanEnv(t, "BROWSER_GPU", value)
			settings, _ := Load()
			if settings.RuntimeGPU {
				t.Fatalf("%q should disable GPU", value)
			}
		})
	}
	for _, value := range []string{"0", "false", "FALSE", "no", "off"} {
		t.Run("dark-false-"+value, func(t *testing.T) {
			clearBrowserEnv(t)
			setCleanEnv(t, "BROWSER_DARK_MODE", value)
			settings, _ := Load()
			if settings.DarkMode {
				t.Fatalf("%q should disable dark mode", value)
			}
		})
	}
	for _, value := range []string{"1", "true", "TRUE", "yes", "on", "", "nonsense"} {
		t.Run("dark-true-"+value, func(t *testing.T) {
			clearBrowserEnv(t)
			setCleanEnv(t, "BROWSER_DARK_MODE", value)
			settings, _ := Load()
			if !settings.DarkMode {
				t.Fatalf("%q should fall back to dark mode default", value)
			}
		})
	}
}

func TestInvalidOrEmptyIntFallsBack(t *testing.T) {
	cases := []struct {
		name string
		attr func(Settings) int
		def  int
	}{
		{"BROWSER_DEFAULT_WIDTH", func(s Settings) int { return s.DefaultWidth }, 1920},
		{"BROWSER_DEFAULT_HEIGHT", func(s Settings) int { return s.DefaultHeight }, 1080},
		{"BROWSER_TICKET_TTL_SEC", func(s Settings) int { return s.TicketTTLSec }, 31536000},
		{"BROWSER_SESSION_COOKIE_TTL_SEC", func(s Settings) int { return s.SessionCookieTTLSec }, 43200},
		{"BROWSER_MAX_UPLOAD_BYTES", func(s Settings) int { return s.MaxUploadBytes }, 100 * 1024 * 1024},
		{"BROWSER_START_TIMEOUT_SEC", func(s Settings) int { return s.StartTimeoutSec }, 45},
		{"BROWSER_RECONCILE_INTERVAL_SEC", func(s Settings) int { return s.ReconcileIntervalSec }, 15},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, value := range []string{"", "not-an-int"} {
				clearBrowserEnv(t)
				setCleanEnv(t, tc.name, value)
				settings, _ := Load()
				if got := tc.attr(settings); got != tc.def {
					t.Fatalf("%s=%q -> %d, want %d", tc.name, value, got, tc.def)
				}
			}
		})
	}
}

func TestBlankOptionalValuesBecomeNil(t *testing.T) {
	clearBrowserEnv(t)
	setCleanEnv(t, "BROWSER_PUBLIC_URL", "   ")
	setCleanEnv(t, "BROWSER_RUNTIME_IMAGE", " ")
	setCleanEnv(t, "BROWSER_RUNTIME_NETWORK", " ")
	setCleanEnv(t, "BROWSER_DEFAULT_TIMEZONE", " ")
	settings, _ := Load()
	if settings.PublicURL != nil || settings.RuntimeImage != nil || settings.RuntimeNetwork != nil || settings.DefaultTimezone != nil {
		t.Fatalf("expected nil optional values: %+v", settings)
	}
}

func TestGeneratedSecretChangesPerLoad(t *testing.T) {
	clearBrowserEnv(t)
	first, _ := Load()
	second, _ := Load()
	if first.TicketSecret == second.TicketSecret || len(first.TicketSecret) < 40 || len(second.TicketSecret) < 40 {
		t.Fatalf("expected unique long secrets: %q %q", first.TicketSecret, second.TicketSecret)
	}
}

func TestPathsHelpers(t *testing.T) {
	clearBrowserEnv(t)
	settings := Settings{DataDir: "/tmp/data"}
	if settings.SandboxesDir() != "/tmp/data/sandboxes" {
		t.Fatal(settings.SandboxesDir())
	}
	if settings.StateFile() != "/tmp/data/sandboxes.json" {
		t.Fatal(settings.StateFile())
	}
	if settings.SettingsFile() != "/tmp/data/settings.json" {
		t.Fatal(settings.SettingsFile())
	}
	if settings.SandboxDir("sb_1") != "/tmp/data/sandboxes/sb_1" {
		t.Fatal(settings.SandboxDir("sb_1"))
	}
	if settings.SandboxWorkspaceDir("sb_1") != "/tmp/data/sandboxes/sb_1/workspace" {
		t.Fatal(settings.SandboxWorkspaceDir("sb_1"))
	}
}

func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", path))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestEnvExampleDocumentsAllComposeAndControllerOptions(t *testing.T) {
	configText := readRepoFile(t, "src/internal/config/config.go")
	envExampleText := readRepoFile(t, ".env.example")
	composeText := readRepoFile(t, "compose.yaml")
	varPattern := regexp.MustCompile(`BROWSER_[A-Z0-9_]+`)
	configVars := map[string]bool{}
	for _, match := range varPattern.FindAllString(configText, -1) {
		configVars[match] = true
	}
	envVars := map[string]bool{}
	for _, match := range varPattern.FindAllString(envExampleText, -1) {
		envVars[match] = true
	}
	composeVars := map[string]bool{}
	for _, match := range varPattern.FindAllString(composeText, -1) {
		composeVars[match] = true
	}
	for name := range configVars {
		if !envVars[name] {
			t.Errorf("missing from .env.example: %s", name)
		}
	}
	for name := range composeVars {
		if !envVars[name] {
			t.Errorf("missing from .env.example: %s", name)
		}
	}
	assigned := map[string]bool{}
	assignPattern := regexp.MustCompile(`^\s*(BROWSER_[A-Z0-9_]+)=`)
	for _, line := range strings.Split(envExampleText, "\n") {
		if match := assignPattern.FindStringSubmatch(line); match != nil {
			assigned[match[1]] = true
		}
	}
	for name := range envVars {
		if !assigned[name] {
			t.Errorf("commented without assignment: %s", name)
		}
	}
}

func TestEnvExampleValuesBuildValidSettings(t *testing.T) {
	clearBrowserEnv(t)
	tmp := t.TempDir()
	envExample := readRepoFile(t, ".env.example")
	linePattern := regexp.MustCompile(`^\s*([A-Z0-9_]+)=(.*)$`)
	for _, line := range strings.Split(envExample, "\n") {
		match := linePattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		key, value := match[1], match[2]
		if key == "BROWSER_DATA_DIR" {
			value = filepath.Join(tmp, "data")
		}
		setCleanEnv(t, key, value)
	}
	settings, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if settings.AppName != "docker-browser" || settings.DefaultWidth != 1920 || settings.RuntimeGPU || !settings.DarkMode {
		t.Fatalf("unexpected settings: %+v", settings)
	}
	if settings.DataDir != filepath.Join(tmp, "data") {
		t.Fatalf("data dir = %q", settings.DataDir)
	}
}

func TestPreferencesRoundTripAndApply(t *testing.T) {
	clearBrowserEnv(t)
	settings, _ := Load()
	settings.DataDir = t.TempDir()
	overrides := map[string]interface{}{
		"public_url":             "https://public.example.com/",
		"default_url":            "https://dark.example",
		"default_width":          1600,
		"default_height":         900,
		"default_locale":         "fr-FR",
		"default_timezone":       "Europe/Paris",
		"dark_mode":              false,
		"runtime_gpu":            true,
		"ticket_ttl_sec":         7200,
		"session_cookie_ttl_sec": 600,
		"max_upload_bytes":       2048,
		"start_timeout_sec":      12,
		"reconcile_interval_sec": 30,
	}
	if err := SaveOverrides(settings, overrides); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(settings.SettingsFile())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("settings mode = %o", info.Mode().Perm())
	}
	loaded := LoadOverrides(settings)
	if len(loaded) != len(overrides) {
		t.Fatalf("loaded %d overrides, want %d: %+v", len(loaded), len(overrides), loaded)
	}
	effective := ApplyOverrides(settings, loaded)
	if effective.PublicURL == nil || *effective.PublicURL != "https://public.example.com" ||
		effective.DefaultURL != "https://dark.example" || effective.DefaultWidth != 1600 || effective.DefaultHeight != 900 ||
		effective.DefaultLocale != "fr-FR" || effective.DefaultTimezone == nil || *effective.DefaultTimezone != "Europe/Paris" ||
		effective.DarkMode || !effective.RuntimeGPU || effective.TicketTTLSec != 7200 ||
		effective.SessionCookieTTLSec != 600 || effective.MaxUploadBytes != 2048 ||
		effective.StartTimeoutSec != 12 || effective.ReconcileIntervalSec != 30 {
		t.Fatalf("unexpected effective settings: %+v", effective)
	}
}

func TestPreferencesNullTimezoneAndClear(t *testing.T) {
	settings := Settings{DataDir: t.TempDir()}
	tz := "UTC"
	settings.DefaultTimezone = &tz
	publicURL := "https://env.example.com"
	settings.PublicURL = &publicURL
	overrides := map[string]interface{}{"default_timezone": nil, "public_url": nil}
	if err := SaveOverrides(settings, overrides); err != nil {
		t.Fatal(err)
	}
	loaded := LoadOverrides(settings)
	if value, ok := loaded["default_timezone"]; !ok || value != nil {
		t.Fatalf("timezone override = %#v", loaded["default_timezone"])
	}
	effective := ApplyOverrides(settings, loaded)
	if effective.DefaultTimezone != nil || effective.PublicURL != nil {
		t.Fatalf("timezone/public url = %v / %v", effective.DefaultTimezone, effective.PublicURL)
	}
	if err := ClearOverrides(settings); err != nil {
		t.Fatal(err)
	}
	if len(LoadOverrides(settings)) != 0 {
		t.Fatal("expected no overrides after clear")
	}
	if err := ClearOverrides(settings); err != nil {
		t.Fatal(err)
	}
}

func TestPreferencesCorruptAndInvalidFilesIgnored(t *testing.T) {
	settings := Settings{DataDir: t.TempDir()}
	if err := os.MkdirAll(settings.DataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings.SettingsFile(), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(LoadOverrides(settings)) != 0 {
		t.Fatal("corrupt file should be ignored")
	}
	invalid := map[string]interface{}{"settings": map[string]interface{}{"default_width": 1}}
	data, _ := json.Marshal(invalid)
	if err := os.WriteFile(settings.SettingsFile(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if len(LoadOverrides(settings)) != 0 {
		t.Fatal("invalid range should be ignored")
	}
	unknown := map[string]interface{}{"settings": map[string]interface{}{"default_width": 1600, "unknown": true}}
	data, _ = json.Marshal(unknown)
	if err := os.WriteFile(settings.SettingsFile(), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if len(LoadOverrides(settings)) != 0 {
		t.Fatal("unknown fields should invalidate the file")
	}
}

func TestValidateOverridesErrors(t *testing.T) {
	bad := []string{
		`{"default_width": 319}`,
		`{"default_height": 2400}`,
		`{"default_locale": "x"}`,
		`{"default_url": "   "}`,
		`{"default_url": null}`,
		`{"max_upload_bytes": 0}`,
		`{"unknown_field": true}`,
		`{"ticket_ttl_sec": 29}`,
		`{"dark_mode": null}`,
		`{"reconcile_interval_sec": 4}`,
		`{"start_timeout_sec": 0}`,
		`{"default_width": "wide"}`,
		`{"extension_ids": null}`,
		`{"extension_ids": "ddkjiahejlhfcafbddmgiahcphecmpfh"}`,
		`{"extension_ids": ["bad-id"]}`,
		`{"extension_ids": ["ddkjiahejlhfcafbddmgiahcphecmpfh", "bad-id"]}`,
		`{"public_url": 123}`,
		`{"public_url": "ftp://browser.example.com"}`,
		`{"public_url": "browser.example.com"}`,
		`{"public_url": "https://"}`,
	}
	for _, raw := range bad {
		var values map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &values); err != nil {
			t.Fatalf("test JSON %s: %v", raw, err)
		}
		if _, err := ValidateOverrides(values); err == nil {
			t.Errorf("expected validation error for %s", raw)
		}
	}
	var blank map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"default_timezone": "   ", "public_url": ""}`), &blank)
	validated, err := ValidateOverrides(blank)
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := validated["default_timezone"]; !ok || value != nil {
		t.Fatalf("blank timezone = %#v", validated)
	}
	if value, ok := validated["public_url"]; !ok || value != nil {
		t.Fatalf("blank public_url = %#v", validated)
	}
	for _, raw := range []string{`{"public_url": "   "}`, `{"public_url": null}`} {
		var values map[string]json.RawMessage
		_ = json.Unmarshal([]byte(raw), &values)
		parsed, err := ValidateOverrides(values)
		if err != nil || parsed["public_url"] != nil {
			t.Fatalf("%s validated=%#v err=%v", raw, parsed, err)
		}
	}
	var publicRaw map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"public_url": " https://browser.example.com/ "}`), &publicRaw)
	validated, err = ValidateOverrides(publicRaw)
	if err != nil {
		t.Fatal(err)
	}
	if validated["public_url"] != "https://browser.example.com" {
		t.Fatalf("normalized public_url = %#v", validated["public_url"])
	}
	var extensionRaw map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"extension_ids": ["DDKJIAHEJLH FCAFBDDMGIAHCPHECMPFH", "ddkjiahejlhfcafbddmgiahcphecmpfh", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]}`), &extensionRaw)
	// Whitespace inside an ID is split as a separator; invalid fragments are rejected.
	if _, err := ValidateOverrides(extensionRaw); err == nil {
		t.Fatal("expected malformed extension id to fail")
	}
	var validExtensions map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"extension_ids": ["DDKJIAHEJLHFCAFBDDMGIAHCPHECMPFH", "ddkjiahejlhfcafbddmgiahcphecmpfh", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"]}`), &validExtensions)
	validated, err = ValidateOverrides(validExtensions)
	if err != nil {
		t.Fatal(err)
	}
	extensions, ok := validated["extension_ids"].([]string)
	if !ok || len(extensions) != 2 || extensions[0] != "ddkjiahejlhfcafbddmgiahcphecmpfh" || extensions[1] != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("validated extensions = %#v", validated)
	}
}
