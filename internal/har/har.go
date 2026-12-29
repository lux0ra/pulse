package har

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lux0ra/pulse/internal/assert"
	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/security"
)

// Options controls HAR filtering and conversion behavior.
type Options struct {
	IncludeAll bool // Include static assets, OPTIONS preflights, and analytics calls
	HostFilter string
	Name       string
}

// Result holds the converted Pulse collection plus import stats.
type Result struct {
	Collection   *collection.Collection
	Imported     int
	Skipped      int
	RedactedVars []string
}

type harArchive struct {
	Log struct {
		Entries []harEntry `json:"entries"`
	} `json:"log"`
}

type harEntry struct {
	Request  harRequest  `json:"request"`
	Response harResponse `json:"response"`
}

type harRequest struct {
	Method   string       `json:"method"`
	URL      string       `json:"url"`
	Headers  []harNV      `json:"headers"`
	PostData *harPostData `json:"postData"`
}

type harResponse struct {
	Status  int `json:"status"`
	Content struct {
		MimeType string `json:"mimeType"`
	} `json:"content"`
}

type harNV struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type harPostData struct {
	MimeType string  `json:"mimeType"`
	Text     string  `json:"text"`
	Params   []harNV `json:"params"`
}

var staticExtensions = map[string]bool{
	".js": true, ".mjs": true, ".cjs": true, ".css": true, ".map": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".svg": true, ".ico": true, ".avif": true, ".bmp": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".mp4": true, ".webm": true, ".mp3": true, ".wav": true, ".wasm": true,
}

var noisyHeaders = map[string]bool{
	"host":                      true,
	"connection":                true,
	"content-length":            true,
	"user-agent":                true,
	"accept-encoding":           true,
	"accept-language":           true,
	"referer":                   true,
	"origin":                    true,
	"priority":                  true,
	"cache-control":             true,
	"pragma":                    true,
	"upgrade-insecure-requests": true,
	"dnt":                       true,
	"te":                        true,
	"sec-gpc":                   true,
}

var analyticsHosts = []string{
	"google-analytics.com",
	"googletagmanager.com",
	"doubleclick.net",
	"googlesyndication.com",
	"facebook.net",
	"connect.facebook.net",
	"segment.io",
	"segment.com",
	"sentry.io",
	"hotjar.com",
	"clarity.ms",
	"mixpanel.com",
	"amplitude.com",
	"datadoghq.com",
	"intercom.io",
}

// ImportFile reads a HAR 1.2 JSON file and converts it into a clean Pulse collection.
func ImportFile(path string, opts Options) (*Result, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if opts.Name == "" {
		opts.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return Convert(raw, opts)
}

// Convert converts raw HAR 1.2 JSON bytes into a clean Pulse collection,
// stripping browser noise and replacing secrets/cookies/tokens with {{VAR}} placeholders.
func Convert(raw []byte, opts Options) (*Result, error) {
	var arc harArchive
	if err := json.Unmarshal(raw, &arc); err != nil {
		return nil, fmt.Errorf("parse HAR JSON: %w", err)
	}
	if len(arc.Log.Entries) == 0 {
		return nil, fmt.Errorf("HAR file contains no entries")
	}

	col := &collection.Collection{
		Name: opts.Name,
		Env:  "dev",
	}
	if col.Name == "" {
		col.Name = "Imported HAR"
	}

	res := &Result{Collection: col}
	usedNames := make(map[string]int)
	redactedSet := make(map[string]bool)
	origins := make(map[string]int)

	for _, e := range arc.Log.Entries {
		method := strings.ToUpper(strings.TrimSpace(e.Request.Method))
		if method == "" {
			method = "GET"
		}
		u, err := url.Parse(strings.TrimSpace(e.Request.URL))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			res.Skipped++
			continue
		}
		if opts.HostFilter != "" && !strings.Contains(strings.ToLower(u.Host), strings.ToLower(opts.HostFilter)) {
			res.Skipped++
			continue
		}
		if !opts.IncludeAll && shouldSkipEntry(method, u, e.Response.Content.MimeType) {
			res.Skipped++
			continue
		}

		// Redact sensitive URL credentials and query params.
		cleanURL := sanitizeURL(u, redactedSet)
		origin := u.Scheme + "://" + u.Host
		origins[origin]++

		headers := make(map[string]string)
		for _, h := range e.Request.Headers {
			k := strings.TrimSpace(h.Name)
			if k == "" || strings.HasPrefix(k, ":") {
				continue
			}
			lk := strings.ToLower(k)
			if !opts.IncludeAll && (noisyHeaders[lk] || strings.HasPrefix(lk, "sec-ch-") || strings.HasPrefix(lk, "sec-fetch-")) {
				continue
			}
			v := strings.TrimSpace(h.Value)
			if security.IsSensitiveHeader(k) {
				v = maskHeaderValue(k, v, redactedSet)
			}
			headers[k] = v
		}

		var body any
		if e.Request.PostData != nil {
			txt := strings.TrimSpace(e.Request.PostData.Text)
			if txt == "" && len(e.Request.PostData.Params) > 0 {
				var parts []string
				for _, p := range e.Request.PostData.Params {
					v := p.Value
					if security.IsSensitiveKey(p.Name) || security.IsSensitiveQueryParam(p.Name) {
						vn := toEnvVar(p.Name)
						redactedSet[vn] = true
						v = "{{" + vn + "}}"
					}
					parts = append(parts, url.QueryEscape(p.Name)+"="+v)
				}
				txt = strings.Join(parts, "&")
			}
			if txt != "" {
				var parsed any
				if json.Unmarshal([]byte(txt), &parsed) == nil {
					body = redactJSONSecrets(parsed, redactedSet)
				} else if strings.Contains(strings.ToLower(e.Request.PostData.MimeType), "x-www-form-urlencoded") {
					body = redactFormEncoded(txt, redactedSet)
				} else {
					body = txt
				}
			}
		}

		step := collection.RequestSpec{
			Name:    makeHARStepName(method, u.Path, usedNames),
			Method:  method,
			URL:     cleanURL,
			Headers: headers,
			Body:    body,
		}
		if len(step.Headers) == 0 {
			step.Headers = nil
		}
		if e.Response.Status >= 200 && e.Response.Status < 300 {
			step.Assert = &assert.Spec{Status: e.Response.Status}
		}
		col.Requests = append(col.Requests, step)
		res.Imported++
	}

	// Factor out common base_url when one origin dominates all imported entries.
	if len(origins) == 1 && len(col.Requests) > 0 {
		for orig := range origins {
			col.BaseURL = orig
			col.Environments = map[string]map[string]string{
				"dev": {"base_url": orig},
			}
			for i := range col.Requests {
				if strings.HasPrefix(col.Requests[i].URL, orig) {
					rest := strings.TrimPrefix(col.Requests[i].URL, orig)
					if rest == "" {
						rest = "/"
					}
					col.Requests[i].URL = "{{base_url}}" + rest
				}
			}
		}
	} else {
		col.Env = ""
	}

	for k := range redactedSet {
		res.RedactedVars = append(res.RedactedVars, k)
	}
	sort.Strings(res.RedactedVars)
	return res, nil
}

// MarshalYAML serializes the imported collection to YAML.
func MarshalYAML(col *collection.Collection) ([]byte, error) {
	return yaml.Marshal(col)
}

func shouldSkipEntry(method string, u *url.URL, respMime string) bool {
	if method == "OPTIONS" {
		return true
	}
	ext := strings.ToLower(filepath.Ext(u.Path))
	if staticExtensions[ext] {
		return true
	}
	host := strings.ToLower(u.Hostname())
	for _, ah := range analyticsHosts {
		if host == ah || strings.HasSuffix(host, "."+ah) {
			return true
		}
	}
	lm := strings.ToLower(respMime)
	if strings.HasPrefix(lm, "image/") || strings.HasPrefix(lm, "font/") ||
		strings.HasPrefix(lm, "audio/") || strings.HasPrefix(lm, "video/") ||
		strings.Contains(lm, "text/css") || strings.Contains(lm, "javascript") {
		return true
	}
	return false
}

func sanitizeURL(u *url.URL, redacted map[string]bool) string {
	cp := *u
	if cp.User != nil {
		redacted["BASIC_AUTH"] = true
		cp.User = nil
	}
	q := cp.Query()
	changed := false
	for k, vals := range q {
		if security.IsSensitiveKey(k) || security.IsSensitiveQueryParam(k) {
			varName := toEnvVar(k)
			redacted[varName] = true
			for i := range vals {
				vals[i] = "{{" + varName + "}}"
			}
			q[k] = vals
			changed = true
		}
	}
	if changed {
		// Deterministic sorted query encoding without escaping {{VAR}} placeholders.
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			for _, v := range q[k] {
				if strings.HasPrefix(v, "{{") && strings.HasSuffix(v, "}}") {
					parts = append(parts, url.QueryEscape(k)+"="+v)
				} else {
					parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(v))
				}
			}
		}
		cp.RawQuery = strings.Join(parts, "&")
	}
	return cp.String()
}

func redactFormEncoded(raw string, redacted map[string]bool) string {
	vals, err := url.ParseQuery(raw)
	if err != nil || len(vals) == 0 {
		return raw
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		sens := security.IsSensitiveKey(k) || security.IsSensitiveQueryParam(k)
		for _, v := range vals[k] {
			if sens && v != "" {
				vn := toEnvVar(k)
				redacted[vn] = true
				parts = append(parts, url.QueryEscape(k)+"={{"+vn+"}}")
			} else {
				parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(v))
			}
		}
	}
	return strings.Join(parts, "&")
}

func maskHeaderValue(k, v string, redacted map[string]bool) string {
	lk := strings.ToLower(k)
	if lk == "authorization" {
		if parts := strings.SplitN(v, " ", 2); len(parts) == 2 {
			scheme := parts[0]
			varName := strings.ToUpper(scheme) + "_TOKEN"
			redacted[varName] = true
			return scheme + " {{" + varName + "}}"
		}
		redacted["AUTHORIZATION"] = true
		return "{{AUTHORIZATION}}"
	}
	varName := toEnvVar(k)
	redacted[varName] = true
	return "{{" + varName + "}}"
}

func redactJSONSecrets(v any, redacted map[string]bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if security.IsSensitiveKey(k) {
				if s, ok := val.(string); ok && s != "" {
					varName := toEnvVar(k)
					redacted[varName] = true
					out[k] = "{{" + varName + "}}"
					continue
				}
			}
			out[k] = redactJSONSecrets(val, redacted)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = redactJSONSecrets(el, redacted)
		}
		return out
	default:
		return v
	}
}

func toEnvVar(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "SECRET"
	}
	return out
}

func makeHARStepName(method, path string, used map[string]int) string {
	seg := strings.Trim(path, "/")
	if seg == "" {
		seg = "root"
	}
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(seg) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	base := strings.ToLower(method) + "-" + strings.Trim(b.String(), "-")
	used[base]++
	if used[base] == 1 {
		return base
	}
	return fmt.Sprintf("%s-%d", base, used[base])
}
