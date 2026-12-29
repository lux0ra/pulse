package snapshot

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/lux0ra/pulse/internal/fsutil"
)

const DefaultFile = ".pulse/snapshots.json"

// Store persists JSON-schema contract snapshots (structure only, never raw data or secrets)
// so agents and CI can detect breaking backend schema changes in 1 line.
type Store struct {
	path string
	data map[string]string
}

// Load opens (or initializes) a snapshot store at path.
func Load(path string) (*Store, error) {
	if path == "" {
		path = DefaultFile
	}
	st := &Store{
		path: path,
		data: make(map[string]string),
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(raw, &st.data); err != nil {
		return nil, fmt.Errorf("parse snapshots %s: %w", path, err)
	}
	if st.data == nil {
		st.data = make(map[string]string)
	}
	return st, nil
}

// Check compares schema against saved key. If update is true (or key does not exist yet),
// it writes the snapshot and returns ok=true.
func (s *Store) Check(key, schema string, update bool) (ok bool, msg string, err error) {
	prev, exists := s.data[key]
	if !exists || update {
		s.data[key] = schema
		if err := s.save(); err != nil {
			return false, "", err
		}
		if !exists {
			return true, fmt.Sprintf("SNAPSHOT SAVED [%s]: %s", key, schema), nil
		}
		return true, fmt.Sprintf("SNAPSHOT UPDATED [%s]: %s", key, schema), nil
	}
	if prev == schema {
		return true, fmt.Sprintf("SNAPSHOT OK [%s]", key), nil
	}
	return false, fmt.Sprintf("SCHEMA DRIFT [%s]\n  expect: %s\n  actual: %s", key, prev, schema), nil
}

func (s *Store) save() error {
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.AtomicWriteFile(s.path, append(b, '\n'), 0o644)
}

// KeyFromRequest builds a deterministic, host-scoped snapshot key like "GET:api.example.com/v1/users".
func KeyFromRequest(method, rawURL string) string {
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == "" {
		m = "GET"
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		clean := rawURL
		if q := strings.IndexAny(clean, "?#"); q >= 0 {
			clean = clean[:q]
		}
		return m + ":" + clean
	}
	p := u.Path
	if p == "" {
		p = "/"
	}
	if u.Host != "" {
		return m + ":" + strings.ToLower(u.Host) + p
	}
	return m + ":" + p
}
