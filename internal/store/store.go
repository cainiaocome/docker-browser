package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var ErrNotFound = errors.New("sandbox not found")

// Sandbox is the persisted record for one browser sandbox.
type Sandbox struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Status       string  `json:"status"`
	CreatedAt    string  `json:"created_at"`
	UpdatedAt    string  `json:"updated_at"`
	LastActiveAt string  `json:"last_active_at"`
	URL          string  `json:"url"`
	Width        int     `json:"width"`
	Height       int     `json:"height"`
	Locale       *string `json:"locale"`
	Timezone     *string `json:"timezone"`
	HTTPProxy    *string `json:"http_proxy"`
	HTTPSProxy   *string `json:"https_proxy"`
	NoProxy      *string `json:"no_proxy"`
	ContainerID  *string `json:"container_id"`
	Host         *string `json:"host"`
	CDPPort      int     `json:"cdp_port"`
	SessionPort  int     `json:"session_port"`
	Error        *string `json:"error"`
}

func copyStringPtr(ptr *string) *string {
	if ptr == nil {
		return nil
	}
	value := *ptr
	return &value
}

// Clone returns a deep copy so callers cannot mutate store-owned values.
func (s Sandbox) Clone() Sandbox {
	s.Locale = copyStringPtr(s.Locale)
	s.Timezone = copyStringPtr(s.Timezone)
	s.HTTPProxy = copyStringPtr(s.HTTPProxy)
	s.HTTPSProxy = copyStringPtr(s.HTTPSProxy)
	s.NoProxy = copyStringPtr(s.NoProxy)
	s.ContainerID = copyStringPtr(s.ContainerID)
	s.Host = copyStringPtr(s.Host)
	s.Error = copyStringPtr(s.Error)
	return s
}

// UTCNow returns the timestamp format used in sandbox records.
func UTCNow() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
}

type Store struct {
	mu        sync.RWMutex
	dataDir   string
	sandboxes map[string]*Sandbox
}

func New(dataDir string) *Store {
	return &Store{dataDir: dataDir, sandboxes: map[string]*Sandbox{}}
}

func (s *Store) stateFile() string {
	return filepath.Join(s.dataDir, "sandboxes.json")
}

func (s *Store) DataDir() string {
	return s.dataDir
}

// Load reads sandboxes.json. Corrupt JSON is moved aside to a backup file;
// invalid entries are skipped without blocking startup.
func (s *Store) Load() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = os.MkdirAll(s.dataDir, 0o755)
	data, err := os.ReadFile(s.stateFile())
	if err != nil {
		s.sandboxes = map[string]*Sandbox{}
		return
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil || root == nil {
		if err != nil {
			backup := filepath.Join(s.dataDir, "sandboxes.corrupt-"+randomHex(3)+".json")
			_ = os.Rename(s.stateFile(), backup)
		}
		s.sandboxes = map[string]*Sandbox{}
		return
	}
	rawItems, ok := root["sandboxes"]
	if !ok {
		s.sandboxes = map[string]*Sandbox{}
		return
	}
	var items map[string]json.RawMessage
	if err := json.Unmarshal(rawItems, &items); err != nil || items == nil {
		s.sandboxes = map[string]*Sandbox{}
		return
	}
	loaded := make(map[string]*Sandbox)
	for key, raw := range items {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
			continue
		}
		idRaw, ok := probe["id"]
		if !ok {
			continue
		}
		var id string
		if err := json.Unmarshal(idRaw, &id); err != nil || strings.TrimSpace(id) == "" {
			continue
		}
		var record Sandbox
		if err := json.Unmarshal(raw, &record); err != nil {
			continue
		}
		loaded[key] = &record
	}
	s.sandboxes = loaded
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func (s *Store) Save() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	if err := os.MkdirAll(s.dataDir, 0o755); err != nil {
		return err
	}
	payload := struct {
		Version   int                 `json:"version"`
		Sandboxes map[string]*Sandbox `json:"sandboxes"`
	}{Version: 1, Sandboxes: s.sandboxes}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(s.dataDir, ".sandboxes-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.stateFile()); err != nil {
		return err
	}
	tmpName = ""
	return nil
}

func (s *Store) All() []Sandbox {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]Sandbox, 0, len(s.sandboxes))
	for _, item := range s.sandboxes {
		result = append(result, item.Clone())
	}
	sort.SliceStable(result, func(i, j int) bool {
		return result[i].CreatedAt < result[j].CreatedAt
	})
	return result
}

func (s *Store) Get(ref string) (Sandbox, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if item, ok := s.sandboxes[ref]; ok {
		return item.Clone(), true
	}
	for _, item := range s.sandboxes {
		if strings.EqualFold(item.Name, ref) {
			return item.Clone(), true
		}
	}
	return Sandbox{}, false
}

func (s *Store) GetByID(id string) (Sandbox, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.sandboxes[id]
	if !ok {
		return Sandbox{}, false
	}
	return item.Clone(), true
}

func (s *Store) NameInUse(name, excludeID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for id, item := range s.sandboxes {
		if excludeID != "" && id == excludeID {
			continue
		}
		if strings.EqualFold(item.Name, name) {
			return true
		}
	}
	return false
}

func (s *Store) Add(record Sandbox) (Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copyRecord := record.Clone()
	s.sandboxes[record.ID] = &copyRecord
	if err := s.saveLocked(); err != nil {
		return Sandbox{}, err
	}
	return record.Clone(), nil
}

func (s *Store) Update(id string, fields map[string]interface{}) (Sandbox, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.sandboxes[id]
	if !ok {
		return Sandbox{}, ErrNotFound
	}
	for key, value := range fields {
		switch key {
		case "name":
			if v, ok := value.(string); ok {
				record.Name = v
			}
		case "status":
			if v, ok := value.(string); ok {
				record.Status = v
			}
		case "url":
			if v, ok := value.(string); ok {
				record.URL = v
			}
		case "width":
			if v, ok := value.(int); ok {
				record.Width = v
			}
		case "height":
			if v, ok := value.(int); ok {
				record.Height = v
			}
		case "locale":
			record.Locale = stringPtrFrom(value)
		case "timezone":
			record.Timezone = stringPtrFrom(value)
		case "http_proxy":
			record.HTTPProxy = stringPtrFrom(value)
		case "https_proxy":
			record.HTTPSProxy = stringPtrFrom(value)
		case "no_proxy":
			record.NoProxy = stringPtrFrom(value)
		case "container_id":
			record.ContainerID = stringPtrFrom(value)
		case "host":
			record.Host = stringPtrFrom(value)
		case "error":
			record.Error = stringPtrFrom(value)
		case "last_active_at":
			if v, ok := value.(string); ok {
				record.LastActiveAt = v
			}
		case "created_at":
			if v, ok := value.(string); ok {
				record.CreatedAt = v
			}
		}
	}
	record.UpdatedAt = UTCNow()
	if err := s.saveLocked(); err != nil {
		return Sandbox{}, err
	}
	return record.Clone(), nil
}

func stringPtrFrom(value interface{}) *string {
	switch v := value.(type) {
	case nil:
		return nil
	case string:
		if v == "" {
			return nil
		}
		return &v
	case *string:
		return copyStringPtr(v)
	default:
		return nil
	}
}

func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sandboxes, id)
	return s.saveLocked()
}

func (s *Store) EnsureDirs(id string) (map[string]string, error) {
	base := filepath.Join(s.dataDir, "sandboxes", id)
	workspace := filepath.Join(base, "workspace")
	paths := map[string]string{
		"base":      base,
		"workspace": workspace,
		"downloads": filepath.Join(workspace, "downloads"),
		"uploads":   filepath.Join(workspace, "uploads"),
		"profile":   filepath.Join(base, "browser-profile"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

func (s *Store) DeleteFiles(id string) {
	base := filepath.Join(s.dataDir, "sandboxes", id)
	_ = os.RemoveAll(base)
}
