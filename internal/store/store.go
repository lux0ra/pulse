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
	"sync"
	"time"

	"github.com/lux0ra/pulse/internal/fsutil"
	"github.com/lux0ra/pulse/internal/security"
)

const (
	DefaultMaxBytes  = 50 * 1024 * 1024 // 50 MB cache cap
	DefaultMaxAge    = 7 * 24 * time.Hour
	DefaultSchemaTTL = 15 * time.Minute
	MaxIndexEntries  = 200
	MaxStoredReqBody = 16 * 1024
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
	Proto           string      `json:"proto,omitempty"`
	RemoteAddr      string      `json:"remote_addr,omitempty"`
	TLSVersion      string      `json:"tls_version,omitempty"`
	TLSALPN         string      `json:"tls_alpn,omitempty"`
	TLSCipher       string      `json:"tls_cipher,omitempty"`
	TLSSubject      string      `json:"tls_subject,omitempty"`
	TLSSANs         []string    `json:"tls_sans,omitempty"`
	TLSIssuer       string      `json:"tls_issuer,omitempty"`
	TLSExpires      string      `json:"tls_expires,omitempty"`
	TLSDaysLeft     *int        `json:"tls_days_left,omitempty"`
	ReqHost         string      `json:"req_host,omitempty"`
	ReqHeaders      http.Header `json:"req_headers,omitempty"`
	Redirects       []string    `json:"redirects,omitempty"`
	RedirectDetails []string    `json:"redirect_details,omitempty"`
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
	ReqHeaders  http.Header `json:"req_headers,omitempty"`
	ReqBody     string      `json:"req_body,omitempty"`
	Trace       *TraceInfo  `json:"trace,omitempty"`
	Truncated   bool        `json:"truncated,omitempty"`
}

// Store is a lightweight, thread-safe, zero-SQLite disk cache with 0600 permissions.
type Store struct {
	mu       sync.Mutex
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
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("cache dir %q must not be a symlink", dir)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("cache path %q is not a directory", dir)
		}
		_ = os.Chmod(dir, 0o700)
	} else if err := os.MkdirAll(dir, 0o700); err != nil {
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
	if s == nil {
		return ""
	}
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
	if s == nil {
		return nil, errors.New("cache store is nil")
	}
	var (
		id      string
		tmpPath string
		f       *os.File
		err     error
	)
	for attempt := 0; attempt < 5; attempt++ {
		id = newRefID()
		tmpPath = filepath.Join(s.dir, id+".body.tmp")
		f, err = os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err == nil {
			break
		}
		if !os.IsExist(err) {
			return nil, err
		}
	}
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

// ID returns the assigned handle (e.g. r_7f3a1c9b2e01).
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
	if err := ws.file.Sync(); err != nil {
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
	if err := fsutil.AtomicWriteFile(metaPath, metaBytes, 0o600); err != nil {
		return meta, err
	}

	ws.store.withLock(func() {
		ws.store.appendIndexLocked(meta.ID)
		ws.store.evictLocked()
	})
	return meta, nil
}

// ReRedactBody re-scrubs a cached response body on disk after newly discovered secrets
// (e.g. from collection `extract: secret: true`) are registered in redactor.
func (s *Store) ReRedactBody(ref string, redactor *security.Redactor) error {
	if s == nil || redactor == nil {
		return nil
	}
	id, err := s.resolveID(ref)
	if err != nil {
		return err
	}
	bodyPath := filepath.Join(s.dir, id+".body")
	src, err := os.Open(bodyPath)
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp(s.dir, ".reredact-*.tmp")
	if err != nil {
		_ = src.Close()
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	_ = tmpFile.Chmod(0o600)

	rw := redactor.NewRedactingWriter(tmpFile)
	if _, err := io.Copy(rw, src); err != nil {
		_ = src.Close()
		_ = tmpFile.Close()
		return err
	}
	// Close src BEFORE renaming over bodyPath (required on Windows, where open handles block os.Rename).
	if err := src.Close(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := rw.Close(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, bodyPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Resolve translates handles like "@last", "@prev", "@-2", or "r_7f3a1c" into an EntryMeta.
func (s *Store) Resolve(ref string) (EntryMeta, error) {
	var zero EntryMeta
	if s == nil {
		return zero, errors.New("cache unavailable")
	}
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
	// Strictly prevent tampered meta.ID from escaping the cache directory.
	if meta.ID != id || !isValidRefID(meta.ID) {
		return zero, fmt.Errorf("corrupt cache meta %q: id mismatch", ref)
	}
	return meta, nil
}

// OpenBody opens the cached response body for streaming reads.
func (s *Store) OpenBody(ref string) (*os.File, EntryMeta, error) {
	if s == nil {
		return nil, EntryMeta{}, errors.New("cache unavailable")
	}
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
	if s == nil {
		return nil, errors.New("cache unavailable")
	}
	s.mu.Lock()
	ids := s.readIndexLocked()
	s.mu.Unlock()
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
	if s == nil {
		return nil
	}
	var retErr error
	s.withLock(func() {
		entries, err := os.ReadDir(s.dir)
		if err != nil {
			retErr = err
			return
		}
		for _, e := range entries {
			if e.Name() == ".lock" {
				continue
			}
			_ = os.Remove(filepath.Join(s.dir, e.Name()))
		}
	})
	return retErr
}

// ClearHistory removes all cached responses and schema cache while preserving token stats.
func (s *Store) ClearHistory() error {
	if s == nil {
		return nil
	}
	var retErr error
	s.withLock(func() {
		entries, err := os.ReadDir(s.dir)
		if err != nil {
			retErr = err
			return
		}
		for _, e := range entries {
			if e.Name() == "stats.json" || e.Name() == ".lock" {
				continue
			}
			_ = os.Remove(filepath.Join(s.dir, e.Name()))
		}
	})
	return retErr
}

// ResetStats resets only cumulative token savings without deleting cached response history.
func (s *Store) ResetStats() error {
	if s == nil {
		return nil
	}
	var retErr error
	s.withLock(func() {
		err := os.Remove(filepath.Join(s.dir, "stats.json"))
		if err != nil && !os.IsNotExist(err) {
			retErr = err
		}
	})
	return retErr
}

type schemaRecord struct {
	Hash   string    `json:"h"`
	SeenAt time.Time `json:"t"`
}

// CheckSchemaSeen records the schema hash for endpointKey and reports whether this exact
// schema was already shown for that endpoint within DefaultSchemaTTL (15 min) so fresh
// sessions tomorrow always receive the full schema instead of a stale "unchanged" stub.
func (s *Store) CheckSchemaSeen(endpointKey, schema string) (same bool, hashID string) {
	if s == nil || endpointKey == "" || schema == "" {
		return false, ""
	}
	sum := sha256.Sum256([]byte(schema))
	hashID = "s_" + hex.EncodeToString(sum[:4])
	now := time.Now().UTC()

	s.withLock(func() {
		path := filepath.Join(s.dir, "schemas.json")
		m := make(map[string]schemaRecord)
		if raw, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(raw, &m)
		}
		if prev, ok := m[endpointKey]; ok && prev.Hash == hashID && !prev.SeenAt.IsZero() && now.Sub(prev.SeenAt) <= DefaultSchemaTTL {
			prev.SeenAt = now
			m[endpointKey] = prev
			same = true
		} else {
			// Prune expired entries opportunistically.
			if len(m) > 200 {
				for k, v := range m {
					if v.SeenAt.IsZero() || now.Sub(v.SeenAt) > DefaultSchemaTTL {
						delete(m, k)
					}
				}
				if len(m) > 200 {
					m = make(map[string]schemaRecord)
				}
			}
			m[endpointKey] = schemaRecord{Hash: hashID, SeenAt: now}
		}
		if b, err := json.Marshal(m); err == nil {
			_ = fsutil.AtomicWriteFile(path, b, 0o600)
		}
	})
	return same, hashID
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readStatsLocked()
}

func (s *Store) readStatsLocked() TokenStats {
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
	var ts TokenStats
	s.withLock(func() {
		ts = s.readStatsLocked()
		ts.Requests++
		ts.RawTokens += rawTokens
		ts.PulseTokens += pulseTokens
		if b, err := json.Marshal(ts); err == nil {
			_ = fsutil.AtomicWriteFile(filepath.Join(s.dir, "stats.json"), b, 0o600)
		}
	})
	return ts
}

func (s *Store) withLock(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = fsutil.WithFileLock(filepath.Join(s.dir, ".lock"), func() error {
		fn()
		return nil
	})
}

func (s *Store) resolveID(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || ref == "@last" || ref == "last" {
		s.mu.Lock()
		ids := s.readIndexLocked()
		s.mu.Unlock()
		if len(ids) == 0 {
			return "", errors.New("cache is empty; run a request first")
		}
		return ids[len(ids)-1], nil
	}
	if ref == "@prev" || ref == "prev" {
		s.mu.Lock()
		ids := s.readIndexLocked()
		s.mu.Unlock()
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
		s.mu.Lock()
		ids := s.readIndexLocked()
		s.mu.Unlock()
		idx := len(ids) - 1 - n
		if idx < 0 || idx >= len(ids) {
			return "", fmt.Errorf("cache ref %q out of range (have %d entries)", ref, len(ids))
		}
		return ids[idx], nil
	}
	if !isValidRefID(ref) {
		return "", fmt.Errorf("invalid ref %q", ref)
	}
	return ref, nil
}

func isValidRefID(ref string) bool {
	if !strings.HasPrefix(ref, "r_") || len(ref) < 8 || len(ref) > 34 {
		return false
	}
	for i := 2; i < len(ref); i++ {
		c := ref[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func (s *Store) indexPath() string {
	return filepath.Join(s.dir, "index.json")
}

func (s *Store) readIndexLocked() []string {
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

func (s *Store) writeIndexLocked(ids []string) {
	if len(ids) > MaxIndexEntries {
		ids = ids[len(ids)-MaxIndexEntries:]
	}
	data, err := json.Marshal(ids)
	if err != nil {
		return
	}
	_ = fsutil.AtomicWriteFile(s.indexPath(), data, 0o600)
}

func (s *Store) appendIndexLocked(id string) {
	ids := s.readIndexLocked()
	ids = append(ids, id)
	s.writeIndexLocked(ids)
}

func (s *Store) evictLocked() {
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
	tmpCutoff := time.Now().Add(-1 * time.Hour)
	for _, e := range entries {
		name := e.Name()
		if name == "index.json" || name == "stats.json" || name == "schemas.json" || name == ".lock" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if strings.HasSuffix(name, ".tmp") {
			// Clean up orphaned temp files older than 1 hour.
			if info.ModTime().Before(tmpCutoff) {
				_ = os.Remove(filepath.Join(s.dir, name))
			}
			continue
		}
		id := strings.TrimSuffix(strings.TrimSuffix(name, ".meta.json"), ".body")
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
		ids := s.readIndexLocked()
		kept := make([]string, 0, len(ids))
		for _, id := range ids {
			if !removed[id] {
				kept = append(kept, id)
			}
		}
		s.writeIndexLocked(kept)
	}
}

func newRefID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("r_%012x", time.Now().UnixNano()&0xffffffffffff)
	}
	return "r_" + hex.EncodeToString(b[:])
}
