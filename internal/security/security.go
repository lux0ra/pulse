package security

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// sensitiveKeySubstrings marks env var names whose values are treated as secrets automatically.
var sensitiveKeySubstrings = []string{
	"KEY", "TOKEN", "SECRET", "PASS", "AUTH", "CREDENTIAL", "PRIVATE", "COOKIE", "JWT", "SIGNING",
}

// nonSecretKeySuffixes prevents auto-registering benign config/metadata env vars as secrets.
var nonSecretKeySuffixes = []string{
	"_URL", "_URI", "_HOST", "_DOMAIN", "_TYPE", "_METHOD", "_FORMAT", "_PATH",
	"_FILE", "_DIR", "_SOCK", "_ALG", "_ISSUER", "_EXPIRES", "_TTL", "_ENABLED",
	"_HEADER", "_NAME", "_PREFIX", "_ID", "_PORT", "_MODE", "_VERSION", "_TIMEOUT",
	"_COUNT", "_ENDPOINT", "_SCOPE", "_REGION", "_REALM", "_AUDIENCE",
}

var nonSecretExactKeys = map[string]bool{
	"SSH_AUTH_SOCK": true,
	"PUBLIC_KEY":    true,
	"SSH_PUBLIC_KEY": true,
	"GPG_KEY_ID":    true,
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
	"private-token":       true,
	"x-vault-token":       true,
	"x-github-token":      true,
	"x-amz-security-token": true,
	"x-secret-key":        true,
	"ocp-apim-subscription-key": true,
}

var sensitiveHeaderSubstrings = []string{
	"token", "secret", "api-key", "apikey", "cookie", "passwd", "password",
	"credential", "private-key", "session-id", "auth",
}

// sensitiveQueryParams lists URL query parameter names whose values are masked.
var sensitiveQueryParams = map[string]bool{
	"api_key":              true,
	"api-key":              true,
	"apikey":               true,
	"token":                true,
	"access_token":         true,
	"access-token":         true,
	"refresh_token":        true,
	"id_token":             true,
	"session_token":        true,
	"oauth_token":          true,
	"oauth_signature":      true,
	"secret":               true,
	"secret_key":           true,
	"private_key":          true,
	"password":             true,
	"passwd":               true,
	"pwd":                  true,
	"key":                  true,
	"sig":                  true,
	"signature":            true,
	"auth":                 true,
	"bearer":               true,
	"jwt":                  true,
	"client_secret":        true,
	"x-amz-signature":      true,
	"x-amz-security-token": true,
	"x-amz-credential":     true,
	"x-goog-signature":     true,
}

type secretEntry struct {
	name  string
	value string
	valB  []byte
	replB []byte
}

// Redactor scrubs registered secret values, sensitive headers, and sensitive query params
// before data is emitted to stdout/stderr or written to disk cache.
type Redactor struct {
	mu       sync.RWMutex
	entries  []secretEntry
	maxLen   int
	dirty    bool
	replacer *strings.Replacer
}

// NewRedactor creates an empty Redactor.
func NewRedactor() *Redactor {
	return &Redactor{}
}

// Register adds a secret value to be masked (plus its JSON-escaped and URL-encoded forms when distinct).
// Very short values (<6 chars) are ignored to avoid mangling common JSON/text tokens.
func (r *Redactor) Register(name, value string) {
	if r == nil || len(value) < 6 {
		return
	}
	r.registerLiteral(name, value)

	// Also register JSON-escaped form (e.g. quotes, backslashes, <, >, &) when distinct.
	if jb, err := json.Marshal(value); err == nil && len(jb) > 2 {
		escaped := string(jb[1 : len(jb)-1])
		if escaped != value && len(escaped) >= 6 {
			r.registerLiteral(name, escaped)
		}
	}
	// Also register URL-encoded form when distinct.
	if ue := url.QueryEscape(value); ue != value && len(ue) >= 6 {
		r.registerLiteral(name, ue)
	}
}

func (r *Redactor) registerLiteral(name, value string) {
	if len(value) < 6 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.entries {
		if e.value == value {
			return
		}
	}
	repl := "[REDACTED:" + name + "]"
	r.entries = append(r.entries, secretEntry{
		name:  name,
		value: value,
		valB:  []byte(value),
		replB: []byte(repl),
	})
	if len(value) > r.maxLen {
		r.maxLen = len(value)
	}
	r.dirty = true
}

// RegisterHeaderSecrets extracts and registers secret values from sensitive HTTP headers
// (e.g. Bearer tokens, Basic credentials, individual Cookie values).
func (r *Redactor) RegisterHeaderSecrets(headerName, headerVal string) {
	if r == nil || headerVal == "" {
		return
	}
	tag := strings.ToUpper(strings.ReplaceAll(headerName, "-", "_"))
	r.Register(tag, headerVal)

	lk := strings.ToLower(headerName)
	if lk == "authorization" || lk == "proxy-authorization" {
		parts := strings.Fields(headerVal)
		if len(parts) >= 2 {
			tok := strings.Join(parts[1:], " ")
			r.Register(tag, tok)
			if strings.EqualFold(parts[0], "basic") {
				dec, err := base64.StdEncoding.DecodeString(parts[1])
				if err != nil {
					dec, err = base64.RawStdEncoding.DecodeString(parts[1])
				}
				if err == nil {
					decStr := string(dec)
					r.Register(tag, decStr)
					if user, pass, ok := strings.Cut(decStr, ":"); ok {
						if pass != "" {
							r.Register(tag, pass)
						} else if len(user) >= 6 {
							// Stripe/GitHub API-key style Basic Auth (`sk_live_xxx:`) has secret in username.
							r.Register(tag, user)
						}
					}
				}
			}
		}
		return
	}
	if lk == "cookie" || lk == "set-cookie" {
		for _, part := range strings.Split(headerVal, ";") {
			part = strings.TrimSpace(part)
			k, v, ok := strings.Cut(part, "=")
			if !ok {
				continue
			}
			kl := strings.ToLower(strings.TrimSpace(k))
			switch kl {
			case "path", "domain", "expires", "max-age", "samesite", "priority":
				continue
			}
			v = strings.Trim(strings.TrimSpace(v), `"`)
			if len(v) >= 6 {
				r.Register("COOKIE", v)
			}
		}
	}
}

// RegisterURLSecrets extracts and registers credentials and sensitive query/fragment tokens from a URL.
func (r *Redactor) RegisterURLSecrets(rawURL string) {
	if r == nil || rawURL == "" {
		return
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return
	}
	if u.User != nil {
		if pass, ok := u.User.Password(); ok && len(pass) >= 6 {
			r.Register("URL_PASS", pass)
		} else if user := u.User.Username(); len(user) >= 6 && !ok {
			r.Register("URL_USER", user)
		} else if ok && pass == "" && len(u.User.Username()) >= 6 {
			r.Register("URL_TOKEN", u.User.Username())
		}
	}
	if u.RawQuery != "" {
		for k, vals := range u.Query() {
			if isSensitiveQueryParam(k) {
				for _, v := range vals {
					r.Register("QUERY_"+strings.ToUpper(k), v)
				}
			}
		}
	}
	if u.Fragment != "" && strings.Contains(u.Fragment, "=") {
		if fq, err := url.ParseQuery(u.Fragment); err == nil {
			for k, vals := range fq {
				if isSensitiveQueryParam(k) {
					for _, v := range vals {
						r.Register("FRAG_"+strings.ToUpper(k), v)
					}
				}
			}
		}
	}
}

func (r *Redactor) snapshot() ([]secretEntry, int, *strings.Replacer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dirty {
		if len(r.entries) > 1 {
			sort.Slice(r.entries, func(i, j int) bool {
				return len(r.entries[i].value) > len(r.entries[j].value)
			})
		}
		if len(r.entries) > 0 {
			oldnew := make([]string, 0, len(r.entries)*2)
			for _, e := range r.entries {
				oldnew = append(oldnew, e.value, string(e.replB))
			}
			r.replacer = strings.NewReplacer(oldnew...)
		} else {
			r.replacer = nil
		}
		r.dirty = false
	}
	cp := make([]secretEntry, len(r.entries))
	copy(cp, r.entries)
	return cp, r.maxLen, r.replacer
}

// RedactString replaces all registered secret values and known high-confidence token formats in s.
func (r *Redactor) RedactString(s string) string {
	if s == "" {
		return s
	}
	if r != nil {
		_, _, repl := r.snapshot()
		if repl != nil {
			s = repl.Replace(s)
		}
	}
	return RedactPatternsString(s)
}

// RedactBytes replaces all registered secret values and known high-confidence token formats in b.
func (r *Redactor) RedactBytes(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	if r != nil {
		entries, _, _ := r.snapshot()
		if len(entries) > 0 {
			b = redactBytesSinglePass(b, entries)
		}
	}
	return RedactPatternsBytes(b)
}

func redactBytesSinglePass(b []byte, entries []secretEntry) []byte {
	// Fast path: check if any entry appears at all.
	anyHit := false
	for _, e := range entries {
		if bytes.Contains(b, e.valB) {
			anyHit = true
			break
		}
	}
	if !anyHit {
		return b
	}
	out := make([]byte, 0, len(b))
	i := 0
	for i < len(b) {
		matched := false
		for _, e := range entries {
			if len(b)-i >= len(e.valB) && bytes.Equal(b[i:i+len(e.valB)], e.valB) {
				out = append(out, e.replB...)
				i += len(e.valB)
				matched = true
				break
			}
		}
		if !matched {
			out = append(out, b[i])
			i++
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
		if strings.EqualFold(k, "Set-Cookie") {
			cp := make([]string, 0, len(vals))
			for _, v := range vals {
				cp = append(cp, r.redactSetCookieHeader(v))
			}
			out[k] = cp
			continue
		}
		if IsSensitiveHeader(k) {
			out[k] = []string{"[REDACTED]"}
			continue
		}
		lk := strings.ToLower(k)
		cp := make([]string, len(vals))
		for i, v := range vals {
			switch lk {
			case "location", "referer", "content-location":
				cp[i] = r.RedactURL(v)
			case "link":
				cp[i] = r.redactLinkHeader(v)
			default:
				cp[i] = r.RedactString(v)
			}
		}
		out[k] = cp
	}
	return out
}

// redactSetCookieHeader masks the cookie value while keeping the cookie name and standard
// non-secret cookie attributes (Path, Domain, Expires, Max-Age, HttpOnly, Secure, SameSite)
// for auth debugging (`pulse inspect --cookies`).
func (r *Redactor) redactSetCookieHeader(raw string) string {
	parts := strings.Split(raw, ";")
	if len(parts) == 0 {
		return "[REDACTED]"
	}
	name, _, ok := strings.Cut(strings.TrimSpace(parts[0]), "=")
	name = strings.TrimSpace(name)
	if !ok || name == "" {
		return "[REDACTED]"
	}
	var out []string
	out = append(out, r.RedactString(name)+"=[REDACTED]")
	for _, p := range parts[1:] {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		k, _, _ := strings.Cut(p, "=")
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "path", "domain", "expires", "max-age", "httponly", "secure", "samesite", "partitioned", "priority":
			out = append(out, r.RedactString(p))
		}
	}
	return strings.Join(out, "; ")
}

func (r *Redactor) redactLinkHeader(val string) string {
	var b strings.Builder
	rest := val
	for {
		start := strings.IndexByte(rest, '<')
		if start < 0 {
			b.WriteString(r.RedactString(rest))
			break
		}
		end := strings.IndexByte(rest[start+1:], '>')
		if end < 0 {
			b.WriteString(r.RedactString(rest))
			break
		}
		b.WriteString(r.RedactString(rest[:start+1]))
		rawURL := rest[start+1 : start+1+end]
		b.WriteString(r.RedactURL(rawURL))
		b.WriteByte('>')
		rest = rest[start+1+end+1:]
	}
	return b.String()
}

// RedactURL masks userinfo, sensitive query/fragment parameters, and registered secret values in a URL.
// Preserves `{{var}}` template placeholders so template URLs with real credentials are still redacted safely.
func (r *Redactor) RedactURL(rawURL string) string {
	var placeholders []string
	work := rawURL
	if strings.Contains(work, "{{") {
		work, placeholders = protectTemplateVars(work)
	}
	res := r.redactParsedURL(work, placeholders)
	if len(placeholders) > 0 {
		res = restoreTemplateVars(res, placeholders)
	}
	return res
}

func protectTemplateVars(s string) (string, []string) {
	var b strings.Builder
	var placeholders []string
	i := 0
	for i < len(s) {
		start := strings.Index(s[i:], "{{")
		if start < 0 {
			b.WriteString(s[i:])
			break
		}
		start += i
		end := strings.Index(s[start+2:], "}}")
		if end < 0 {
			b.WriteString(s[i:])
			break
		}
		end += start + 2 + 2
		b.WriteString(s[i:start])
		token := "__PULSETPL" + strconv.Itoa(len(placeholders)) + "__"
		placeholders = append(placeholders, s[start:end])
		b.WriteString(token)
		i = end
	}
	return b.String(), placeholders
}

func restoreTemplateVars(s string, placeholders []string) string {
	for idx, orig := range placeholders {
		token := "__PULSETPL" + strconv.Itoa(idx) + "__"
		s = strings.ReplaceAll(s, token, orig)
	}
	return s
}

func isTemplatePlaceholder(v string) bool {
	return strings.HasPrefix(v, "__PULSETPL") && strings.HasSuffix(v, "__")
}

func (r *Redactor) redactParsedURL(rawURL string, _ []string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return scrubUnparsedURL(r.RedactString(rawURL))
	}
	if u.User != nil {
		if pass, hasPass := u.User.Password(); hasPass && pass != "" {
			if !isTemplatePlaceholder(pass) {
				u.User = url.UserPassword(u.User.Username(), "REDACTED")
			}
		} else if !isTemplatePlaceholder(u.User.Username()) {
			// Empty password (e.g. https://sk_live_xxx:@api.stripe.com) or bare token userinfo:
			// mask username itself so API key isn't leaked!
			u.User = url.User("REDACTED")
		}
	}
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k, vals := range q {
			if IsSensitiveQueryParam(k) {
				for i, v := range vals {
					if !isTemplatePlaceholder(v) {
						vals[i] = "REDACTED"
						changed = true
					}
				}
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
	if u.Fragment != "" && strings.Contains(u.Fragment, "=") {
		if fq, err := url.ParseQuery(u.Fragment); err == nil {
			changed := false
			for k, vals := range fq {
				if IsSensitiveQueryParam(k) {
					for i, v := range vals {
						if !isTemplatePlaceholder(v) {
							vals[i] = "REDACTED"
							changed = true
						}
					}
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
				u.Fragment = fq.Encode()
			}
		}
	}
	return r.RedactString(u.String())
}

// IsSensitiveQueryParam reports whether a URL query/fragment parameter name likely holds a secret.
func IsSensitiveQueryParam(name string) bool {
	return isSensitiveQueryParam(name)
}

func scrubUnparsedURL(s string) string {
	// Best-effort mask of scheme://user:pass@host when url.Parse fails.
	if idx := strings.Index(s, "://"); idx >= 0 {
		rest := s[idx+3:]
		slash := strings.IndexAny(rest, "/?#")
		authority := rest
		if slash >= 0 {
			authority = rest[:slash]
		}
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			s = s[:idx+3] + "REDACTED@" + rest[at+1:]
		}
	}
	return s
}

func isSensitiveQueryParam(name string) bool {
	lk := strings.ToLower(strings.TrimSpace(name))
	if sensitiveQueryParams[lk] {
		return true
	}
	for _, sub := range []string{"token", "secret", "password", "passwd", "api_key", "apikey", "api-key", "signature", "credential"} {
		if strings.Contains(lk, sub) {
			return true
		}
	}
	return false
}

// RedactingWriter wraps an io.Writer and scrubs secrets on the fly with O(maxSecretLen) memory,
// safely handling secrets split across Write chunk boundaries and prefix-overlapping secrets.
type RedactingWriter struct {
	dst      io.Writer
	redactor *Redactor
	tail     []byte
	scratch  []byte // reused across writes to eliminate per-chunk allocations on large streams
	outBuf   []byte
}

// NewRedactingWriter creates a streaming redacting writer. Call Close() to flush the final tail.
func (r *Redactor) NewRedactingWriter(dst io.Writer) *RedactingWriter {
	return &RedactingWriter{
		dst:      dst,
		redactor: r,
	}
}

func isTokenChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

func (rw *RedactingWriter) Write(p []byte) (int, error) {
	if rw.redactor == nil {
		return rw.dst.Write(p)
	}
	entries, maxLen, _ := rw.redactor.snapshot()

	rw.scratch = append(rw.scratch[:0], rw.tail...)
	rw.scratch = append(rw.scratch, p...)

	const (
		minPatternLookahead = 128
		pemMaxLookahead     = 4096
	)
	lookahead := minPatternLookahead
	if maxLen > lookahead {
		lookahead = maxLen
	}
	// If a PEM header is present whose closing `-----END ...-----` has not yet finished before cut,
	// hold back from its start (up to 4KB) so multi-chunk PEM keys cannot leak across chunk boundaries.
	if beginIdx := bytes.LastIndex(rw.scratch, []byte("-----BEGIN ")); beginIdx >= 0 {
		cutCandidate := len(rw.scratch) - lookahead
		endComplete := false
		if cutCandidate > beginIdx {
			sub := rw.scratch[beginIdx:cutCandidate]
			if endRel := bytes.Index(sub, []byte("-----END ")); endRel >= 0 {
				if bytes.Contains(sub[endRel+9:], []byte("-----")) {
					endComplete = true
				}
			}
		}
		if !endComplete {
			need := len(rw.scratch) - beginIdx
			if need <= pemMaxLookahead && need > lookahead {
				lookahead = need
			}
		}
	}

	if len(rw.scratch) <= lookahead {
		rw.tail = append(rw.tail[:0], rw.scratch...)
		return len(p), nil
	}

	cut := len(rw.scratch) - lookahead
	// Back up cut to a non-token-char boundary (up to 128 bytes) so pattern-matched secrets
	// like ghp_.../sk-.../AIza... are never split across chunk boundaries.
	if cut > 0 && cut < len(rw.scratch) && isTokenChar(rw.scratch[cut-1]) && isTokenChar(rw.scratch[cut]) {
		minCut := cut - 128
		if minCut < 0 {
			minCut = 0
		}
		for cut > minCut && isTokenChar(rw.scratch[cut-1]) {
			cut--
		}
	}
	if cut <= 0 {
		rw.tail = append(rw.tail[:0], rw.scratch...)
		return len(p), nil
	}

	// Fast path: if no registered secret occurs anywhere in rw.scratch, skip byte-by-byte scanning.
	anyHit := false
	if len(entries) > 0 {
		for _, e := range entries {
			if bytes.Contains(rw.scratch, e.valB) {
				anyHit = true
				break
			}
		}
	}
	if !anyHit {
		flush := RedactPatternsBytes(rw.scratch[:cut])
		if len(flush) > 0 {
			if _, err := rw.dst.Write(flush); err != nil {
				return 0, err
			}
		}
		rw.tail = append(rw.tail[:0], rw.scratch[cut:]...)
		return len(p), nil
	}

	rw.outBuf = rw.outBuf[:0]
	i := 0
	for i < cut {
		matched := false
		for _, e := range entries {
			if len(rw.scratch)-i >= len(e.valB) && bytes.Equal(rw.scratch[i:i+len(e.valB)], e.valB) {
				rw.outBuf = append(rw.outBuf, e.replB...)
				i += len(e.valB)
				matched = true
				break
			}
		}
		if !matched {
			rw.outBuf = append(rw.outBuf, rw.scratch[i])
			i++
		}
	}
	if len(rw.outBuf) > 0 {
		flushed := RedactPatternsBytes(rw.outBuf)
		if _, err := rw.dst.Write(flushed); err != nil {
			return 0, err
		}
	}
	rw.tail = append(rw.tail[:0], rw.scratch[i:]...)
	return len(p), nil
}

// Close flushes remaining buffered bytes after redacting them.
func (rw *RedactingWriter) Close() error {
	if len(rw.tail) == 0 {
		return nil
	}
	final := rw.tail
	rw.tail = nil
	if rw.redactor != nil {
		final = rw.redactor.RedactBytes(final)
	}
	_, err := rw.dst.Write(final)
	return err
}

// sensitiveIDSuffixes are specific _ID env var suffixes that actually hold secrets/credentials.
var sensitiveIDSuffixes = []string{
	"SESSION_ID", "ACCESS_KEY_ID", "SECRET_KEY_ID", "AUTH_ID", "COOKIE_ID",
}

// IsSensitiveKey returns true if a variable name looks like it holds a secret.
func IsSensitiveKey(name string) bool {
	upper := strings.ToUpper(strings.TrimSpace(name))
	if upper == "" || nonSecretExactKeys[upper] {
		return false
	}
	for _, s := range sensitiveIDSuffixes {
		if upper == s || strings.HasSuffix(upper, "_"+s) {
			return true
		}
	}
	for _, suf := range nonSecretKeySuffixes {
		if strings.HasSuffix(upper, suf) {
			return false
		}
	}
	for _, sub := range sensitiveKeySubstrings {
		if strings.Contains(upper, sub) {
			return true
		}
	}
	return false
}

// IsSensitiveHeader returns true if an HTTP header name is considered secret.
func IsSensitiveHeader(name string) bool {
	lk := strings.ToLower(strings.TrimSpace(name))
	if lk == "" || lk == "www-authenticate" {
		return false
	}
	if sensitiveHeaders[lk] {
		return true
	}
	for _, sub := range sensitiveHeaderSubstrings {
		if strings.Contains(lk, sub) {
			return true
		}
	}
	return false
}

// LoadProjectEnv loads ONLY project .env files from baseDir into the returned variable map
// (used by MCP server by default so prompt-injected URLs cannot exfiltrate unrelated host os.Environ() vars).
// Sensitive host os.Environ() values are still registered in redactor so they can never leak in outputs.
func LoadProjectEnv(baseDir, envName string, redactor *Redactor) map[string]string {
	vars := make(map[string]string)
	files := []string{filepath.Join(baseDir, ".env")}
	if envName != "" {
		files = append(files, filepath.Join(baseDir, ".env."+envName))
	}
	files = append(files, filepath.Join(baseDir, ".env.local"))
	for _, f := range files {
		parseDotEnv(f, vars)
	}
	if redactor != nil {
		for k, v := range vars {
			if IsSensitiveKey(k) && !LooksBenignEnvValue(v) {
				redactor.Register(k, v)
			}
		}
		for _, kv := range os.Environ() {
			if k, v, ok := strings.Cut(kv, "="); ok && IsSensitiveKey(k) && !LooksBenignEnvValue(v) {
				redactor.Register(k, v)
			}
		}
	}
	return vars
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
			if IsSensitiveKey(k) && !LooksBenignEnvValue(v) {
				redactor.Register(k, v)
			}
		}
	}
	return vars
}

// LooksBenignEnvValue reports whether an env value is too short or a common non-secret literal
// (booleans, auth schemes, hostnames, plain URLs without credentials/query) so we avoid false-positive redactions.
func LooksBenignEnvValue(v string) bool {
	if len(v) < 6 {
		return true
	}
	lv := strings.ToLower(strings.TrimSpace(v))
	switch lv {
	case "true", "false", "enabled", "disabled", "bearer", "basic", "localhost", "127.0.0.1", "default", "development", "production", "staging":
		return true
	}
	if strings.HasPrefix(lv, "http://") || strings.HasPrefix(lv, "https://") {
		// Only consider URLs benign if they don't embed credentials.
		if !strings.Contains(lv, "@") && !strings.Contains(lv, "?") {
			return true
		}
	}
	return false
}

func parseDotEnv(path string, dst map[string]string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 16*1024), 1024*1024)
	firstLine := true
	for sc.Scan() {
		line := sc.Text()
		if firstLine {
			firstLine = false
			line = strings.TrimPrefix(line, "\uFEFF") // strip UTF-8 BOM
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Handle `export KEY=val` with any amount of spaces/tabs.
		if strings.HasPrefix(line, "export") && len(line) > 6 && (line[6] == ' ' || line[6] == '\t') {
			line = strings.TrimSpace(line[6:])
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = parseDotEnvValue(strings.TrimSpace(v))
		if k != "" {
			dst[k] = v
		}
	}
}

func parseDotEnvValue(raw string) string {
	if raw == "" {
		return ""
	}
	if raw[0] == '"' {
		var b strings.Builder
		escaped := false
		for i := 1; i < len(raw); i++ {
			c := raw[i]
			if escaped {
				switch c {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '"', '\\':
					b.WriteByte(c)
				default:
					b.WriteByte('\\')
					b.WriteByte(c)
				}
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				return b.String()
			}
			b.WriteByte(c)
		}
		return b.String()
	}
	if raw[0] == '\'' {
		if end := strings.IndexByte(raw[1:], '\''); end >= 0 {
			return raw[1 : 1+end]
		}
		return raw[1:]
	}
	// Unquoted value: strip inline ` # comment`.
	for i := 0; i < len(raw); i++ {
		if raw[i] == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
			raw = raw[:i]
			break
		}
	}
	return strings.TrimSpace(raw)
}

// NewNonce generates a 16-hex-char (64-bit) random nonce for untrusted data delimiters.
func NewNonce() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fallback to hashed time+pid rather than a static literal.
		h := sha256.Sum256([]byte(strconv.FormatInt(time.Now().UnixNano(), 10) + ":" + strconv.Itoa(os.Getpid())))
		return hex.EncodeToString(h[:8])
	}
	return hex.EncodeToString(b[:])
}

// StripANSI removes 7-bit & 8-bit ANSI/VT escape sequences (CSI/OSC/DCS/SOS/PM/APC),
// unsafe terminal control chars (C0/C1/DEL), and invisible Unicode format/tag/bidi characters
// that break terminal column width calculations or hide prompt-injection payloads.
func StripANSI(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	n := len(s)
	for i := 0; i < n; {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == 0x1b { // 7-bit ESC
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
				if i < n {
					i++
				}
			case ']', 'P', 'X', '^', '_': // OSC / DCS / SOS / PM / APC: ... BEL or ST (ESC \ or U+009C)
				i += 2
				i = skipStringTerminator(s, i, next == ']')
			default:
				if next >= 0x20 && next <= 0x2F {
					// Intermediate bytes + final byte (e.g. ESC ( 0)
					i += 2
					for i < n && s[i] >= 0x20 && s[i] <= 0x2F {
						i++
					}
					if i < n {
						i++
					}
				} else {
					i += 2 // 2-byte escape
				}
			}
			continue
		}
		// 8-bit C1 controls (U+0080..U+009F)
		if r >= 0x0080 && r <= 0x009F {
			i += size
			switch r {
			case 0x009B: // 8-bit CSI
				for i < n && (s[i] < 0x40 || s[i] > 0x7E) {
					i++
				}
				if i < n {
					i++
				}
			case 0x009D, 0x0090, 0x0098, 0x009E, 0x009F: // 8-bit OSC/DCS/SOS/PM/APC
				i = skipStringTerminator(s, i, r == 0x009D)
			}
			continue
		}
		// Strip C0 control characters except \n and \t (also drop \r and DEL).
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f {
			i += size
			continue
		}
		i += size
		writeSanitizedRune(&b, r)
	}
	return b.String()
}

func skipStringTerminator(s string, i int, allowBEL bool) int {
	n := len(s)
	for i < n {
		if allowBEL && s[i] == 0x07 {
			return i + 1
		}
		if s[i] == 0x1b && i+1 < n && s[i+1] == '\\' {
			return i + 2
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		if r == 0x009C { // 8-bit ST
			return i + sz
		}
		i += sz
	}
	return n
}

func writeSanitizedRune(b *strings.Builder, r rune) {
	switch {
	case r == 0x00A0: // NBSP -> regular space
		b.WriteByte(' ')
	case r == 0x2011: // non-breaking hyphen -> ASCII hyphen
		b.WriteByte('-')
	case r == 0x2028 || r == 0x2029: // line/paragraph separator -> newline
		b.WriteByte('\n')
	case unicode.Is(unicode.Cf, r), // soft hyphen, ZWSP/ZWJ/ZWNJ, bidi overrides, ALM (U+061C), BOM, Unicode Tags (U+E0000..U+E007F)
		(r >= 0xFE00 && r <= 0xFE0F),     // variation selectors
		(r >= 0xE0100 && r <= 0xE01EF),   // variation selectors supplement
		r == 0x034F, r == 0x115F, r == 0x1160, r == 0x180E, r == 0x3164, r == 0xFFA0:
		return
	default:
		b.WriteRune(r)
	}
}

// NeutralizeUntrustedTag breaks any forged `</untrusted-body:` closing tags inside untrusted content.
func NeutralizeUntrustedTag(s string) string {
	lower := strings.ToLower(s)
	const needle = "</untrusted-body:"
	if !strings.Contains(lower, needle) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	i := 0
	for {
		idx := strings.Index(lower[i:], needle)
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+idx])
		b.WriteString(`<\/untrusted-body:`)
		i += idx + len(needle)
	}
	return b.String()
}

// WrapUntrusted isolates untrusted remote response content with a per-invocation nonce
// so a malicious server cannot forge closing delimiters to inject instructions.
func WrapUntrusted(content, nonce string) string {
	if nonce == "" {
		nonce = NewNonce()
	}
	clean := NeutralizeUntrustedTag(StripANSI(content))
	return "<untrusted-body:" + nonce + ">\n" + clean + "\n</untrusted-body:" + nonce + ">"
}
