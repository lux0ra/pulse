package security

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// sensitiveKeySubstrings marks env var names whose values are treated as secrets automatically.
var sensitiveKeySubstrings = []string{
	"KEY", "TOKEN", "SECRET", "PASS", "AUTH", "CREDENTIAL", "PRIVATE", "COOKIE", "JWT", "SIGNING",
}

// sensitiveHeaders lists HTTP headers whose values are always masked in output and cache.
var sensitiveHeaders = map[string]bool{
	"authorization":       true,
	"proxy-authorization": true,
	"cookie":              true,
	"set-cookie":          true,
	"x-api-key":           true,
	"x-auth-token":        true,
	"x-csrf-token":        true,
	"x-xsrf-token":        true,
	"x-session-token":     true,
	"api-key":             true,
	"apikey":              true,
	"x-access-token":      true,
}

// sensitiveQueryParams lists URL query parameter names whose values are masked.
var sensitiveQueryParams = map[string]bool{
	"api_key":      true,
	"apikey":       true,
	"token":        true,
	"access_token": true,
	"secret":       true,
	"password":     true,
	"passwd":       true,
	"pwd":          true,
	"key":          true,
	"sig":          true,
	"signature":    true,
	"auth":         true,
	"client_secret": true,
}

type secretEntry struct {
	name  string
	value string
}

// Redactor scrubs registered secret values, sensitive headers, and sensitive query params
// before data is emitted to stdout/stderr or written to disk cache.
type Redactor struct {
	mu      sync.RWMutex
	entries []secretEntry
	maxLen  int
	sorted  bool
}

// NewRedactor creates an empty Redactor.
func NewRedactor() *Redactor {
	return &Redactor{}
}

// Register adds a secret value to be masked. Very short values (<6 chars) are ignored
// to avoid mangling common JSON/text tokens.
func (r *Redactor) Register(name, value string) {
	if r == nil || len(value) < 6 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.entries {
		if e.value == value {
			return
		}
	}
	r.entries = append(r.entries, secretEntry{name: name, value: value})
	if len(value) > r.maxLen {
		r.maxLen = len(value)
	}
	r.sorted = false
}

func (r *Redactor) snapshot() ([]secretEntry, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.sorted && len(r.entries) > 1 {
		sort.Slice(r.entries, func(i, j int) bool {
			return len(r.entries[i].value) > len(r.entries[j].value)
		})
		r.sorted = true
	}
	cp := make([]secretEntry, len(r.entries))
	copy(cp, r.entries)
	return cp, r.maxLen
}

// RedactString replaces all registered secret values in s.
func (r *Redactor) RedactString(s string) string {
	if r == nil || s == "" {
		return s
	}
	entries, _ := r.snapshot()
	if len(entries) == 0 {
		return s
	}
	out := s
	for _, e := range entries {
		if strings.Contains(out, e.value) {
			out = strings.ReplaceAll(out, e.value, "[REDACTED:"+e.name+"]")
		}
	}
	return out
}

// RedactBytes replaces all registered secret values in b.
func (r *Redactor) RedactBytes(b []byte) []byte {
	if r == nil || len(b) == 0 {
		return b
	}
	entries, _ := r.snapshot()
	if len(entries) == 0 {
		return b
	}
	out := b
	for _, e := range entries {
		val := []byte(e.value)
		if bytes.Contains(out, val) {
			out = bytes.ReplaceAll(out, val, []byte("[REDACTED:"+e.name+"]"))
		}
	}
	return out
}

// RedactHeaders returns a redacted shallow copy of h.
func (r *Redactor) RedactHeaders(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	out := make(http.Header, len(h))
	for k, vals := range h {
		lk := strings.ToLower(k)
		if sensitiveHeaders[lk] {
			out[k] = []string{"[REDACTED]"}
			continue
		}
		cp := make([]string, len(vals))
		for i, v := range vals {
			cp[i] = r.RedactString(v)
		}
		out[k] = cp
	}
	return out
}

// RedactURL masks userinfo, sensitive query parameters, and registered secret values in a URL.
func (r *Redactor) RedactURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return r.RedactString(rawURL)
	}
	if u.User != nil {
		if _, hasPass := u.User.Password(); hasPass {
			u.User = url.UserPassword(u.User.Username(), "REDACTED")
		} else {
			u.User = url.User("REDACTED")
		}
	}
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k, vals := range q {
			if sensitiveQueryParams[strings.ToLower(k)] {
				q.Set(k, "REDACTED")
				changed = true
				continue
			}
			for i, v := range vals {
				rv := r.RedactString(v)
				if rv != v {
					vals[i] = rv
					changed = true
				}
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	return r.RedactString(u.String())
}

// RedactingWriter wraps an io.Writer and scrubs secrets on the fly with O(maxSecretLen) memory,
// safely handling secrets split across Write chunk boundaries.
type RedactingWriter struct {
	dst      io.Writer
	redactor *Redactor
	tail     []byte
	overlap  int
}

// NewRedactingWriter creates a streaming redacting writer. Call Close() to flush the final tail.
func (r *Redactor) NewRedactingWriter(dst io.Writer) *RedactingWriter {
	overlap := 0
	if r != nil {
		_, maxLen := r.snapshot()
		if maxLen > 1 {
			overlap = maxLen - 1
		}
	}
	return &RedactingWriter{
		dst:      dst,
		redactor: r,
		overlap:  overlap,
	}
}

func (rw *RedactingWriter) Write(p []byte) (int, error) {
	if rw.redactor == nil || rw.overlap == 0 {
		return rw.dst.Write(p)
	}
	buf := make([]byte, 0, len(rw.tail)+len(p))
	buf = append(buf, rw.tail...)
	buf = append(buf, p...)

	redacted := rw.redactor.RedactBytes(buf)
	if len(redacted) <= rw.overlap {
		rw.tail = append(rw.tail[:0], redacted...)
		return len(p), nil
	}
	flushLen := len(redacted) - rw.overlap
	if _, err := rw.dst.Write(redacted[:flushLen]); err != nil {
		return 0, err
	}
	rw.tail = append(rw.tail[:0], redacted[flushLen:]...)
	return len(p), nil
}

// Close flushes remaining buffered bytes after redacting them.
func (rw *RedactingWriter) Close() error {
	if len(rw.tail) == 0 {
		return nil
	}
	final := rw.redactor.RedactBytes(rw.tail)
	rw.tail = nil
	_, err := rw.dst.Write(final)
	return err
}

// IsSensitiveKey returns true if a variable name looks like it holds a secret.
func IsSensitiveKey(name string) bool {
	upper := strings.ToUpper(name)
	for _, sub := range sensitiveKeySubstrings {
		if strings.Contains(upper, sub) {
			return true
		}
	}
	return false
}

// IsSensitiveHeader returns true if an HTTP header name is considered secret.
func IsSensitiveHeader(name string) bool {
	return sensitiveHeaders[strings.ToLower(name)]
}

// LoadEnv loads .env files from baseDir (if present) and overlays os.Environ().
// Any variable matching IsSensitiveKey is automatically registered in redactor.
func LoadEnv(baseDir, envName string, redactor *Redactor) map[string]string {
	vars := make(map[string]string)
	files := []string{filepath.Join(baseDir, ".env")}
	if envName != "" {
		files = append(files, filepath.Join(baseDir, ".env."+envName))
	}
	files = append(files, filepath.Join(baseDir, ".env.local"))

	for _, f := range files {
		parseDotEnv(f, vars)
	}
	// Process environment takes precedence over .env files.
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vars[k] = v
		}
	}
	if redactor != nil {
		for k, v := range vars {
			if IsSensitiveKey(k) {
				redactor.Register(k, v)
			}
		}
	}
	return vars
}

func parseDotEnv(path string, dst map[string]string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			dst[k] = v
		}
	}
}

// NewNonce generates a short 4-hex-char random nonce for untrusted data delimiters.
func NewNonce() string {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "data"
	}
	return hex.EncodeToString(b[:])
}

// StripANSI removes ANSI escape sequences (CSI/OSC), unsafe terminal control chars,
// and invisible Unicode format characters (soft hyphen, zero-width spaces, bidi overrides)
// that break terminal column width calculations or hide prompt-injection payloads.
func StripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; i++ {
		c := s[i]
		if c == 0x1b { // ESC
			if i+1 >= n {
				break
			}
			next := s[i+1]
			switch next {
			case '[': // CSI: ESC [ ... final byte 0x40-0x7E
				i += 2
				for i < n && (s[i] < 0x40 || s[i] > 0x7E) {
					i++
				}
			case ']': // OSC: ESC ] ... BEL or ST (ESC \)
				i += 2
				for i < n {
					if s[i] == 0x07 {
						break
					}
					if s[i] == 0x1b && i+1 < n && s[i+1] == '\\' {
						i++
						break
					}
					i++
				}
			default:
				i++ // skip 2-byte escape
			}
			continue
		}
		// Strip other C0 control characters except \n and \t (also drop \r to avoid terminal overwrites).
		if c < 0x20 && c != '\n' && c != '\t' {
			continue
		}
		if c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return sanitizeInvisibleUnicode(b.String())
}

func sanitizeInvisibleUnicode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == 0x00AD, // soft hyphen (breaks Ghostty/Terminal width sync!)
			(r >= 0x200B && r <= 0x200F), // zero-width space / joiners / LRM / RLM
			(r >= 0x202A && r <= 0x202E), // bidi overrides (Trojan Source / injection)
			(r >= 0x2060 && r <= 0x206F), // word joiner / invisible operators
			r == 0xFEFF:                  // BOM
			continue
		case r == 0x00A0: // NBSP -> regular space
			b.WriteByte(' ')
		case r == 0x2011: // non-breaking hyphen -> ASCII hyphen
			b.WriteByte('-')
		case r == 0x2028 || r == 0x2029: // line/paragraph separator -> newline
			b.WriteByte('\n')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// WrapUntrusted isolates untrusted remote response content with a per-invocation nonce
// so a malicious server cannot forge closing delimiters to inject instructions.
func WrapUntrusted(content, nonce string) string {
	if nonce == "" {
		nonce = NewNonce()
	}
	clean := StripANSI(content)
	return "<untrusted-body:" + nonce + ">\n" + clean + "\n</untrusted-body:" + nonce + ">"
}
