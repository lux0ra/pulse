package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lux0ra/pulse/internal/security"
)

const (
	DefaultMaxBytes = 50 * 1024 * 1024 // 50 MB cache cap
	DefaultMaxAge   = 7 * 24 * time.Hour
	MaxIndexEntries = 200
)

// Timings holds phase-level request durations in milliseconds.
type Timings struct {
	DNSMs     int64 `json:"dns_ms"`
	ConnectMs int64 `json:"connect_ms"`
	TLSMs     int64 `json:"tls_ms"`
	TTFBMs    int64 `json:"ttfb_ms"`
	TotalMs   int64 `json:"total_ms"`
}

// TraceInfo holds compact wire-level diagnostics (for -v / --trace, equivalent to curl -v).
type TraceInfo struct {
	Proto      string   `json:"proto,omitempty"`
	RemoteAddr string   `json:"remote_addr,omitempty"`
	TLSVersion string   `json:"tls_version,omitempty"`
	TLSSubject string   `json:"tls_subject,omitempty"`
	TLSIssuer  string   `json:"tls_issuer,omitempty"`
	TLSExpires string   `json:"tls_expires,omitempty"`
	Redirects  []string `json:"redirects,omitempty"`
}

// EntryMeta stores safe, redacted metadata for a cached HTTP response.
type EntryMeta struct {
	ID          string      `json:"id"`
	Timestamp   time.Time   `json:"timestamp"`
	Method      string      `json:"method"`
	URL         string      `json:"url"`
	StatusCode  int         `json:"status_code"`
	Status      string      `json:"status"`
	ContentType string      `json:"content_type"`
	BodySize    int64       `json:"body_size"`
	SHA256      string      `json:"sha256"`
	Timings     Timings     `json:"timings"`
	Headers     http.Header `json:"headers"`
	Trace       *TraceInfo  `json:"trace,omitempty"`
	Truncated   bool        `json:"truncated,omitempty"`
}

// Store is a lightweight, zero-SQLite disk cache with 0600 permissions.
type Store struct {
	dir      string
	maxBytes int64
	maxAge   time.Duration
}

// DefaultDir returns the standard cache directory for Pulse.
func DefaultDir() string {
	if env := os.Getenv("PULSE_CACHE_DIR"); env != "" {
		return env
	}
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "pulse")
	}
	return filepath.Join(".pulse", "cache")
}

// Open opens or initializes a disk cache at dir (or DefaultDir if empty).
func Open(dir string) (*Store, error) {
	if dir == "" {
		dir = DefaultDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create cache dir: %w", err)
	}
	return &Store{
		dir:      dir,
		maxBytes: DefaultMaxBytes,
		maxAge:   DefaultMaxAge,
	}, nil
}

// Dir returns the cache directory path.
func (s *Store) Dir() string {
	return s.dir
}

// WriteSession streams a response body directly to disk while computing SHA-256 and redacting secrets.
type WriteSession struct {
	store    *Store
	id       string
	tmpPath  string
	file     *os.File
	redactor *security.RedactingWriter
	hasher   io.Writer
	hashSum  func() string
	written  int64
	closed   bool
}

// BeginWrite starts streaming a new cached response body.
func (s *Store) BeginWrite(redactor *security.Redactor) (*WriteSession, error) {
	id := newRefID()
	tmpPath := filepath.Join(s.dir, id+".body.tmp")
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	rw := redactor.NewRedactingWriter(f)
	return &WriteSession{
		store:    s,
		id:       id,
		tmpPath:  tmpPath,
		file:     f,
		redactor: rw,
		hasher:   h,
		hashSum:  func() string { return hex.EncodeToString(h.Sum(nil)) },
	}, nil
}

// ID returns the assigned handle (e.g. r_7f3a1c).
func (ws *WriteSession) ID() string {
	return ws.id
}

// Write writes a chunk to both the hash and redacted disk file.
func (ws *WriteSession) Write(p []byte) (int, error) {
	n, err := ws.redactor.Write(p)
	if n > 0 {
		ws.written += int64(n)
		_, _ = ws.hasher.Write(p[:n])
	}
	return n, err
}

// Abort cleans up an incomplete write session.
func (ws *WriteSession) Abort() {
	if ws.closed {
		return
	}
	ws.closed = true
	_ = ws.file.Close()
	_ = os.Remove(ws.tmpPath)
}

// Commit finalizes the body file, writes metadata, updates index, and enforces cache limits.
func (ws *WriteSession) Commit(meta EntryMeta) (EntryMeta, error) {
	if ws.closed {
		return meta, errors.New("write session already closed")
	}
	ws.closed = true
	if err := ws.redactor.Close(); err != nil {
		_ = ws.file.Close()
		_ = os.Remove(ws.tmpPath)
		return meta, err
	}
	if err := ws.file.Close(); err != nil {
		_ = os.Remove(ws.tmpPath)
		return meta, err
	}

	finalBody := filepath.Join(ws.store.dir, ws.id+".body")
	if err := os.Rename(ws.tmpPath, finalBody); err != nil {
		_ = os.Remove(ws.tmpPath)
		return meta, err
	}

	meta.ID = ws.id
	if meta.Timestamp.IsZero() {
		meta.Timestamp = time.Now().UTC()
	}
	meta.BodySize = ws.written
	meta.SHA256 = ws.hashSum()

	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return meta, err
	}
	metaPath := filepath.Join(ws.store.dir, ws.id+".meta.json")
	if err := os.WriteFile(metaPath, metaBytes, 0o600); err != nil {
		return meta, err
	}

	ws.store.appendIndex(meta.ID)
	ws.store.evict()
	return meta, nil
}

// Resolve translates handles like "@last", "@prev", "@-2", or "r_7f3a1c" into an EntryMeta.
func (s *Store) Resolve(ref string) (EntryMeta, error) {
	var zero EntryMeta
	id, err := s.resolveID(ref)
	if err != nil {
		return zero, err
	}
	data, err := os.ReadFile(filepath.Join(s.dir, id+".meta.json"))
	if err != nil {
		return zero, fmt.Errorf("cache ref %q not found: %w", ref, err)
	}
	var meta EntryMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return zero, fmt.Errorf("corrupt cache meta %q: %w", ref, err)
	}
	return meta, nil
}

// OpenBody opens the cached response body for streaming reads.
func (s *Store) OpenBody(ref string) (*os.File, EntryMeta, error) {
	meta, err := s.Resolve(ref)
	if err != nil {
		return nil, EntryMeta{}, err
	}
	f, err := os.Open(filepath.Join(s.dir, meta.ID+".body"))
	if err != nil {
		return nil, meta, err
	}
	return f, meta, nil
}

// List returns recent cached entries, newest first.
func (s *Store) List(limit int) ([]EntryMeta, error) {
	ids := s.readIndex()
	if limit <= 0 || limit > len(ids) {
		limit = len(ids)
	}
	out := make([]EntryMeta, 0, limit)
	for i := len(ids) - 1; i >= 0 && len(out) < limit; i-- {
		meta, err := s.Resolve(ids[i])
		if err == nil {
			out = append(out, meta)
		}
	}
	return out, nil
}

// Clear removes all cached responses and token stats.
func (s *Store) Clear() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		_ = os.Remove(filepath.Join(s.dir, e.Name()))
	}
	return nil
}

// ClearHistory removes all cached responses and schema cache while preserving token stats.
func (s *Store) ClearHistory() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == "stats.json" {
			continue
		}
		_ = os.Remove(filepath.Join(s.dir, e.Name()))
	}
	return nil
}

// ResetStats resets only cumulative token savings without deleting cached response history.
func (s *Store) ResetStats() error {
	if s == nil {
		return nil
	}
	err := os.Remove(filepath.Join(s.dir, "stats.json"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// CheckSchemaSeen records the schema hash for endpointKey and reports whether this exact
// schema was already shown for that endpoint previously (enabling `schema: unchanged (s_xxxx)`).
func (s *Store) CheckSchemaSeen(endpointKey, schema string) (same bool, hashID string) {
	if s == nil || endpointKey == "" || schema == "" {
		return false, ""
	}
	sum := sha256.Sum256([]byte(schema))
	hashID = "s_" + hex.EncodeToString(sum[:2])

	path := filepath.Join(s.dir, "schemas.json")
	m := make(map[string]string)
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &m)
	}
	if prev, ok := m[endpointKey]; ok && prev == hashID {
		return true, hashID
	}
	// Cap map size to stay tiny.
	if len(m) > 200 {
		m = make(map[string]string)
	}
	m[endpointKey] = hashID
	if b, err := json.Marshal(m); err == nil {
		_ = os.WriteFile(path, b, 0o600)
	}
	return false, hashID
}

// TokenStats tracks cumulative token savings across CLI agent runs and TUI sessions.
type TokenStats struct {
	Requests    int64 `json:"requests"`
	RawTokens   int64 `json:"raw_tokens"`
	PulseTokens int64 `json:"pulse_tokens"`
}

// SavedTokens returns total tokens saved (never negative).
func (ts TokenStats) SavedTokens() int64 {
	if ts.RawTokens <= ts.PulseTokens {
		return 0
	}
	return ts.RawTokens - ts.PulseTokens
}

// SavedPercent returns the percentage of tokens saved (0..100).
func (ts TokenStats) SavedPercent() float64 {
	if ts.RawTokens <= 0 || ts.RawTokens <= ts.PulseTokens {
		return 0
	}
	return (float64(ts.RawTokens-ts.PulseTokens) / float64(ts.RawTokens)) * 100
}

// ReadStats loads cumulative token savings from disk.
func (s *Store) ReadStats() TokenStats {
	if s == nil {
		return TokenStats{}
	}
	data, err := os.ReadFile(filepath.Join(s.dir, "stats.json"))
	if err != nil {
		return TokenStats{}
	}
	var ts TokenStats
	_ = json.Unmarshal(data, &ts)
	return ts
}

// RecordSavings adds one request's raw vs pulse output tokens to cumulative stats.
func (s *Store) RecordSavings(rawTokens, pulseTokens int64) TokenStats {
	if s == nil {
		return TokenStats{}
	}
	if rawTokens < pulseTokens {
		rawTokens = pulseTokens
	}
	ts := s.ReadStats()
	ts.Requests++
	ts.RawTokens += rawTokens
	ts.PulseTokens += pulseTokens
	if b, err := json.Marshal(ts); err == nil {
		_ = os.WriteFile(filepath.Join(s.dir, "stats.json"), b, 0o600)
	}
	return ts
}

func (s *Store) resolveID(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || ref == "@last" || ref == "last" {
		ids := s.readIndex()
		if len(ids) == 0 {
			return "", errors.New("cache is empty; run a request first")
		}
		return ids[len(ids)-1], nil
	}
	if ref == "@prev" || ref == "prev" {
		ids := s.readIndex()
		if len(ids) < 2 {
			return "", errors.New("no previous request in cache")
		}
		return ids[len(ids)-2], nil
	}
	if strings.HasPrefix(ref, "@-") {
		n, err := strconv.Atoi(ref[2:])
		if err != nil || n < 1 {
			return "", fmt.Errorf("invalid relative ref %q", ref)
		}
		ids := s.readIndex()
		idx := len(ids) - 1 - n
		if idx < 0 || idx >= len(ids) {
			return "", fmt.Errorf("cache ref %q out of range (have %d entries)", ref, len(ids))
		}
		return ids[idx], nil
	}
	// Sanitize direct ref ID against path traversal.
	if strings.ContainsAny(ref, "/\\..") {
		return "", fmt.Errorf("invalid ref %q", ref)
	}
	return ref, nil
}

func (s *Store) indexPath() string {
	return filepath.Join(s.dir, "index.json")
}

func (s *Store) readIndex() []string {
	data, err := os.ReadFile(s.indexPath())
	if err != nil {
		return nil
	}
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		return nil
	}
	return ids
}

func (s *Store) writeIndex(ids []string) {
	if len(ids) > MaxIndexEntries {
		ids = ids[len(ids)-MaxIndexEntries:]
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return
	}
	_ = os.WriteFile(s.indexPath(), data, 0o600)
}

func (s *Store) appendIndex(id string) {
	ids := s.readIndex()
	ids = append(ids, id)
	s.writeIndex(ids)
}

func (s *Store) evict() {
	type item struct {
		id      string
		modTime time.Time
		size    int64
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	byID := make(map[string]*item)
	var total int64
	for _, e := range entries {
		name := e.Name()
		if name == "index.json" || name == "stats.json" || name == "schemas.json" || strings.HasSuffix(name, ".tmp") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimSuffix(name, ".meta.json"), ".body")
		info, err := e.Info()
		if err != nil {
			continue
		}
		it := byID[id]
		if it == nil {
			it = &item{id: id, modTime: info.ModTime()}
			byID[id] = it
		}
		if info.ModTime().After(it.modTime) {
			it.modTime = info.ModTime()
		}
		it.size += info.Size()
		total += info.Size()
	}

	cutoff := time.Now().Add(-s.maxAge)
	list := make([]*item, 0, len(byID))
	for _, it := range byID {
		list = append(list, it)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].modTime.Before(list[j].modTime)
	})

	removed := make(map[string]bool)
	for _, it := range list {
		if it.modTime.Before(cutoff) || total > s.maxBytes {
			_ = os.Remove(filepath.Join(s.dir, it.id+".body"))
			_ = os.Remove(filepath.Join(s.dir, it.id+".meta.json"))
			total -= it.size
			removed[it.id] = true
		}
	}
	if len(removed) > 0 {
		ids := s.readIndex()
		kept := make([]string, 0, len(ids))
		for _, id := range ids {
			if !removed[id] {
				kept = append(kept, id)
			}
		}
		s.writeIndex(kept)
	}
}

func newRefID() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("r_%x", time.Now().UnixNano()&0xffffff)
	}
	return "r_" + hex.EncodeToString(b[:])
}
