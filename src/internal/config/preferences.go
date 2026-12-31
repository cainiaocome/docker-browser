package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// EditableFields are the settings that can be overridden from the dashboard
// and persisted in settings.json.
var EditableFields = []string{
	"public_url",
	"default_url",
	"default_width",
	"default_height",
	"default_locale",
	"default_timezone",
	"dark_mode",
	"runtime_gpu",
	"extension_ids",
	"ticket_ttl_sec",
	"session_cookie_ttl_sec",
	"max_upload_bytes",
	"start_timeout_sec",
	"reconcile_interval_sec",
}

var editableFieldSet = func() map[string]bool {
	result := make(map[string]bool, len(EditableFields))
	for _, field := range EditableFields {
		result[field] = true
	}
	return result
}()

type settingsFile struct {
	Version  int                    `json:"version"`
	Settings map[string]interface{} `json:"settings"`
}

func parseJSONInt(raw json.RawMessage) (int, error) {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var value interface{}
	if err := dec.Decode(&value); err != nil {
		return 0, errors.New("must be an integer")
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, errors.New("must be an integer")
	}
	if strings.ContainsAny(number.String(), ".eE") {
		return 0, errors.New("must be an integer")
	}
	parsed, err := number.Int64()
	if err != nil || parsed > math.MaxInt || parsed < math.MinInt {
		return 0, errors.New("must be an integer")
	}
	return int(parsed), nil
}

func inRange(value, min, max int) bool {
	return value >= min && value <= max
}

func validateField(key string, raw json.RawMessage) (interface{}, error) {
	if strings.TrimSpace(string(raw)) == "null" && key != "default_timezone" && key != "public_url" {
		return nil, errors.New("cannot be null")
	}
	switch key {
	case "public_url":
		if strings.TrimSpace(string(raw)) == "null" {
			return nil, nil
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, errors.New("must be a string or null")
		}
		value = strings.TrimSpace(value)
		if len([]rune(value)) > 2048 {
			return nil, errors.New("must be at most 2048 characters")
		}
		value = strings.TrimRight(value, "/")
		if value == "" {
			return nil, nil
		}
		parsed, err := url.Parse(value)
		if err != nil || parsed.Host == "" {
			return nil, errors.New("must be an http:// or https:// URL")
		}
		parsed.Scheme = strings.ToLower(parsed.Scheme)
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return nil, errors.New("must be an http:// or https:// URL")
		}
		return strings.TrimRight(parsed.String(), "/"), nil
	case "default_url":
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, errors.New("must be a string")
		}
		value = strings.TrimSpace(value)
		if len([]rune(value)) < 1 || len([]rune(value)) > 2048 {
			return nil, errors.New("must be between 1 and 2048 characters")
		}
		return value, nil
	case "default_locale":
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, errors.New("must be a string")
		}
		value = strings.TrimSpace(value)
		if len([]rune(value)) < 2 || len([]rune(value)) > 32 {
			return nil, errors.New("must be between 2 and 32 characters")
		}
		return value, nil
	case "default_timezone":
		if string(raw) == "null" {
			return nil, nil
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, errors.New("must be a string or null")
		}
		value = strings.TrimSpace(value)
		if len([]rune(value)) > 64 {
			return nil, errors.New("must be at most 64 characters")
		}
		if value == "" {
			return nil, nil
		}
		return value, nil
	case "default_width":
		value, err := parseJSONInt(raw)
		if err != nil || !inRange(value, 320, 3840) {
			return nil, errors.New("must be an integer between 320 and 3840")
		}
		return value, nil
	case "default_height":
		value, err := parseJSONInt(raw)
		if err != nil || !inRange(value, 240, 2160) {
			return nil, errors.New("must be an integer between 240 and 2160")
		}
		return value, nil
	case "dark_mode", "runtime_gpu":
		var value bool
		if err := json.Unmarshal(raw, &value); err != nil {
			return nil, errors.New("must be a boolean")
		}
		return value, nil
	case "extension_ids":
		var values []string
		if err := json.Unmarshal(raw, &values); err != nil || values == nil {
			return nil, errors.New("must be an array of Chrome Web Store extension IDs")
		}
		normalized, err := normalizeExtensionIDs(values)
		if err != nil {
			return nil, errors.New("must contain valid 32-character Chrome Web Store extension IDs (letters a-p), up to 50")
		}
		return normalized, nil
	case "ticket_ttl_sec":
		value, err := parseJSONInt(raw)
		if err != nil || !inRange(value, 30, 31536000) {
			return nil, errors.New("must be an integer between 30 and 31536000")
		}
		return value, nil
	case "session_cookie_ttl_sec":
		value, err := parseJSONInt(raw)
		if err != nil || !inRange(value, 30, 31536000) {
			return nil, errors.New("must be an integer between 30 and 31536000")
		}
		return value, nil
	case "max_upload_bytes":
		value, err := parseJSONInt(raw)
		if err != nil || !inRange(value, 1, 100*1024*1024*1024) {
			return nil, errors.New("must be an integer between 1 and 107374182400")
		}
		return value, nil
	case "start_timeout_sec":
		value, err := parseJSONInt(raw)
		if err != nil || !inRange(value, 1, 3600) {
			return nil, errors.New("must be an integer between 1 and 3600")
		}
		return value, nil
	case "reconcile_interval_sec":
		value, err := parseJSONInt(raw)
		if err != nil || !inRange(value, 5, 3600) {
			return nil, errors.New("must be an integer between 5 and 3600")
		}
		return value, nil
	default:
		return nil, fmt.Errorf("unknown field %q", key)
	}
}

// ValidateOverrides validates a raw JSON object of override values.
func ValidateOverrides(raw map[string]json.RawMessage) (map[string]interface{}, error) {
	overrides := make(map[string]interface{}, len(raw))
	for key, rawValue := range raw {
		if !editableFieldSet[key] {
			return nil, fmt.Errorf("unknown field %q", key)
		}
		value, err := validateField(key, rawValue)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		overrides[key] = value
	}
	return overrides, nil
}

// ValidateOverridesMap validates values decoded as generic JSON values, as
// used when loading settings.json.
func ValidateOverridesMap(raw map[string]interface{}) (map[string]interface{}, error) {
	encoded := make(map[string]json.RawMessage, len(raw))
	for key, value := range raw {
		data, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		encoded[key] = data
	}
	return ValidateOverrides(encoded)
}

// LoadOverrides reads persisted overrides from settings.json. A missing,
// corrupt, or invalid file yields an empty map so startup is never blocked.
func LoadOverrides(settings Settings) map[string]interface{} {
	overrides := map[string]interface{}{}
	data, err := os.ReadFile(settings.SettingsFile())
	if err != nil {
		return overrides
	}
	var file struct {
		Version  int                        `json:"version"`
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(data, &file); err != nil || file.Settings == nil {
		return overrides
	}
	validated, err := ValidateOverrides(file.Settings)
	if err != nil {
		return overrides
	}
	for key, value := range validated {
		if editableFieldSet[key] {
			overrides[key] = value
		}
	}
	return overrides
}

// ApplyOverrides returns a copy of settings with validated override values
// applied.
func ApplyOverrides(settings Settings, overrides map[string]interface{}) Settings {
	updated := settings
	for key, value := range overrides {
		switch key {
		case "public_url":
			if value == nil {
				updated.PublicURL = nil
			} else if v, ok := value.(string); ok {
				updated.PublicURL = &v
			}
		case "default_url":
			if v, ok := value.(string); ok {
				updated.DefaultURL = v
			}
		case "default_width":
			if v, ok := value.(int); ok {
				updated.DefaultWidth = v
			}
		case "default_height":
			if v, ok := value.(int); ok {
				updated.DefaultHeight = v
			}
		case "default_locale":
			if v, ok := value.(string); ok {
				updated.DefaultLocale = v
			}
		case "default_timezone":
			if value == nil {
				updated.DefaultTimezone = nil
			} else if v, ok := value.(string); ok {
				updated.DefaultTimezone = &v
			}
		case "dark_mode":
			if v, ok := value.(bool); ok {
				updated.DarkMode = v
			}
		case "runtime_gpu":
			if v, ok := value.(bool); ok {
				updated.RuntimeGPU = v
			}
		case "extension_ids":
			if v, ok := value.([]string); ok {
				updated.ExtensionIDs = cloneStrings(v)
			}
		case "ticket_ttl_sec":
			if v, ok := value.(int); ok {
				updated.TicketTTLSec = v
			}
		case "session_cookie_ttl_sec":
			if v, ok := value.(int); ok {
				updated.SessionCookieTTLSec = v
			}
		case "max_upload_bytes":
			if v, ok := value.(int); ok {
				updated.MaxUploadBytes = v
			}
		case "start_timeout_sec":
			if v, ok := value.(int); ok {
				updated.StartTimeoutSec = v
			}
		case "reconcile_interval_sec":
			if v, ok := value.(int); ok {
				updated.ReconcileIntervalSec = v
			}
		}
	}
	return updated
}

// SaveOverrides atomically writes settings overrides with mode 0600.
func SaveOverrides(settings Settings, overrides map[string]interface{}) error {
	if err := os.MkdirAll(filepath.Dir(settings.SettingsFile()), 0o755); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(settingsFile{Version: 1, Settings: overrides}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	dir := filepath.Dir(settings.SettingsFile())
	tmp, err := os.CreateTemp(dir, ".settings-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, settings.SettingsFile()); err != nil {
		return err
	}
	tmpName = ""
	return nil
}

// ClearOverrides removes persisted overrides.
func ClearOverrides(settings Settings) error {
	err := os.Remove(settings.SettingsFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
