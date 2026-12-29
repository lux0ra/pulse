package postman

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/lux0ra/pulse/internal/assert"
	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/security"
)

// Collection represents a Postman Collection v2.0 / v2.1 JSON document.
type pmCollection struct {
	Info struct {
		Name   string `json:"name"`
		Schema string `json:"schema"`
	} `json:"info"`
	Item     []pmItem     `json:"item"`
	Variable []pmVariable `json:"variable"`
	Auth     *pmAuth      `json:"auth"`
}

type pmItem struct {
	Name    string     `json:"name"`
	Item    []pmItem   `json:"item"` // folder children
	Request *pmRequest `json:"request"`
	Event   []pmEvent  `json:"event"`
}

type pmRequest struct {
	Method string          `json:"method"`
	Header []pmHeader      `json:"header"`
	URL    json.RawMessage `json:"url"`
	Body   *pmBody         `json:"body"`
	Auth   *pmAuth         `json:"auth"`
}

type pmHeader struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Disabled bool   `json:"disabled"`
}

type pmURLObj struct {
	Raw      string       `json:"raw"`
	Protocol string       `json:"protocol"`
	Host     any          `json:"host"`
	Path     any          `json:"path"`
	Port     string       `json:"port"`
	Query    []pmKeyValue `json:"query"`
}

type pmBody struct {
	Mode       string       `json:"mode"`
	Raw        string       `json:"raw"`
	URLEncoded []pmKeyValue `json:"urlencoded"`
	FormData   []pmKeyValue `json:"formdata"`
	GraphQL    *struct {
		Query     string `json:"query"`
		Variables string `json:"variables"`
	} `json:"graphql"`
}

type pmKeyValue struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Type     string `json:"type"`
	Src      string `json:"src"`
	Disabled bool   `json:"disabled"`
}

type pmVariable struct {
	Key      string `json:"key"`
	Value    string `json:"value"`
	Disabled bool   `json:"disabled"`
}

type pmAuth struct {
	Type   string          `json:"type"`
	Bearer json.RawMessage `json:"bearer"`
	Basic  json.RawMessage `json:"basic"`
	APIKey json.RawMessage `json:"apikey"`
}

type pmEvent struct {
	Listen string `json:"listen"`
	Script struct {
		Exec []string `json:"exec"`
	} `json:"script"`
}

type pmEnvFile struct {
	Name   string `json:"name"`
	Values []struct {
		Key     string `json:"key"`
		Value   string `json:"value"`
		Enabled *bool  `json:"enabled"`
	} `json:"values"`
}

var (
	pmStatusReOnce sync.Once
	pmStatusRe     *regexp.Regexp
)

func getPMStatusRe() *regexp.Regexp {
	pmStatusReOnce.Do(func() {
		pmStatusRe = regexp.MustCompile(`(?:to\.have\.status|responseCode\.code\s*===?)\s*\(?\s*([1-5][0-9]{2})`)
	})
	return pmStatusRe
}

// ImportFile converts a Postman Collection v2.0/v2.1 JSON file (and optional Postman Environment JSON)
// into a Pulse Collection with automatic secret-placeholder redaction.
func ImportFile(collectionPath, envPath string) (*collection.Collection, error) {
	raw, err := os.ReadFile(collectionPath)
	if err != nil {
		return nil, err
	}
	var envRaw []byte
	if envPath != "" {
		envRaw, err = os.ReadFile(envPath)
		if err != nil {
			return nil, fmt.Errorf("read postman env %s: %w", envPath, err)
		}
	}
	col, err := Convert(raw, envRaw)
	if err != nil {
		return nil, err
	}
	if col.Name == "" {
		col.Name = strings.TrimSuffix(filepath.Base(collectionPath), filepath.Ext(collectionPath))
	}
	return col, nil
}

// Convert parses raw Postman Collection v2.0/v2.1 JSON bytes (and optional environment JSON)
// into a Pulse Collection. Sensitive values in vars/headers/URLs are replaced with {{VAR}} placeholders.
func Convert(colJSON, envJSON []byte) (*collection.Collection, error) {
	var pm pmCollection
	if err := json.Unmarshal(colJSON, &pm); err != nil {
		return nil, fmt.Errorf("parse Postman collection JSON: %w", err)
	}
	if len(pm.Item) == 0 && pm.Info.Name == "" {
		return nil, fmt.Errorf("not a valid Postman v2.x collection (missing info/item)")
	}

	col := &collection.Collection{
		Name: pm.Info.Name,
		Vars: make(map[string]string),
	}

	// Collection-level variables.
	for _, v := range pm.Variable {
		if v.Disabled || strings.TrimSpace(v.Key) == "" {
			continue
		}
		if security.IsSensitiveKey(v.Key) && v.Value != "" && !isPlaceholder(v.Value) {
			col.Vars[v.Key] = "${" + strings.ToUpper(v.Key) + "}"
		} else {
			col.Vars[v.Key] = v.Value
		}
	}
	if base, ok := col.Vars["base_url"]; ok && base != "" {
		col.BaseURL = base
		delete(col.Vars, "base_url")
	} else if base, ok := col.Vars["baseUrl"]; ok && base != "" {
		col.BaseURL = base
	}

	// Optional Postman Environment file.
	if len(envJSON) > 0 {
		var pe pmEnvFile
		if err := json.Unmarshal(envJSON, &pe); err != nil {
			return nil, fmt.Errorf("parse Postman environment JSON: %w", err)
		}
		envName := sanitizeEnvName(pe.Name)
		if envName == "" {
			envName = "imported"
		}
		envVars := make(map[string]string)
		for _, v := range pe.Values {
			if v.Enabled != nil && !*v.Enabled {
				continue
			}
			if strings.TrimSpace(v.Key) == "" {
				continue
			}
			if security.IsSensitiveKey(v.Key) && v.Value != "" && !isPlaceholder(v.Value) {
				envVars[v.Key] = "${" + strings.ToUpper(v.Key) + "}"
			} else {
				envVars[v.Key] = v.Value
			}
		}
		if len(envVars) > 0 {
			col.Env = envName
			col.Environments = map[string]map[string]string{envName: envVars}
		}
	}

	// Collection-level auth headers.
	if pm.Auth != nil {
		if k, v := authToHeader(pm.Auth); k != "" {
			if col.Headers == nil {
				col.Headers = make(map[string]string)
			}
			col.Headers[k] = v
		}
	}

	// Recursively flatten folders & requests.
	red := security.NewRedactor()
	var walk func(items []pmItem, prefix string)
	walk = func(items []pmItem, prefix string) {
		for _, it := range items {
			name := strings.TrimSpace(it.Name)
			if name == "" {
				name = "request"
			}
			fullName := name
			if prefix != "" {
				fullName = prefix + "/" + name
			}
			if len(it.Item) > 0 {
				walk(it.Item, fullName)
			}
			if it.Request == nil {
				continue
			}
			spec := convertRequest(fullName, it.Request, it.Event, red)
			col.Requests = append(col.Requests, spec)
		}
	}
	walk(pm.Item, "")

	if len(col.Vars) == 0 {
		col.Vars = nil
	}
	return col, nil
}

// ToYAML serializes a converted Pulse collection as clean YAML.
func ToYAML(col *collection.Collection) (string, error) {
	b, err := yaml.Marshal(col)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func convertRequest(name string, req *pmRequest, events []pmEvent, red *security.Redactor) collection.RequestSpec {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	rawURL := red.RedactURL(parsePostmanURL(req.URL))

	headers := make(map[string]string)
	for _, h := range req.Header {
		if h.Disabled || strings.TrimSpace(h.Key) == "" {
			continue
		}
		k := strings.TrimSpace(h.Key)
		v := strings.TrimSpace(h.Value)
		if security.IsSensitiveHeader(k) && v != "" && !isPlaceholder(v) {
			v = "{{" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")) + "}}"
		}
		headers[k] = v
	}
	if req.Auth != nil {
		if k, v := authToHeader(req.Auth); k != "" {
			headers[k] = v
		} else if strings.EqualFold(req.Auth.Type, "apikey") && strings.EqualFold(extractAuthField(req.Auth.APIKey, "in"), "query") {
			qk := extractAuthField(req.Auth.APIKey, "key")
			if qk != "" {
				qv := extractAuthField(req.Auth.APIKey, "value")
				if qv == "" || !isPlaceholder(qv) {
					qv = "{{" + strings.ToUpper(strings.ReplaceAll(qk, "-", "_")) + "}}"
				}
				sep := "?"
				if strings.Contains(rawURL, "?") {
					sep = "&"
				}
				rawURL += sep + url.QueryEscape(qk) + "=" + qv
			}
		}
	}

	var body any
	var formMap map[string]string
	if req.Body != nil {
		switch strings.ToLower(req.Body.Mode) {
		case "raw":
			raw := strings.TrimSpace(req.Body.Raw)
			if raw != "" {
				// Parse valid JSON objects/arrays into native YAML maps and mask sensitive fields.
				var parsed any
				if json.Unmarshal([]byte(raw), &parsed) == nil {
					body = redactPMJSONSecrets(parsed)
				} else {
					body = raw
				}
			}
		case "graphql":
			if req.Body.GraphQL != nil && strings.TrimSpace(req.Body.GraphQL.Query) != "" {
				gqlMap := map[string]any{"query": req.Body.GraphQL.Query}
				if vs := strings.TrimSpace(req.Body.GraphQL.Variables); vs != "" {
					var vars any
					if json.Unmarshal([]byte(vs), &vars) == nil {
						gqlMap["variables"] = redactPMJSONSecrets(vars)
					}
				}
				body = gqlMap
				if headers["Content-Type"] == "" {
					headers["Content-Type"] = "application/json"
				}
			}
		case "urlencoded":
			vals := url.Values{}
			for _, kv := range req.Body.URLEncoded {
				if kv.Disabled || kv.Key == "" {
					continue
				}
				vals.Add(kv.Key, kv.Value)
			}
			if len(vals) > 0 {
				body = vals.Encode()
				if headers["Content-Type"] == "" {
					headers["Content-Type"] = "application/x-www-form-urlencoded"
				}
			}
		case "formdata":
			m := make(map[string]string)
			for _, kv := range req.Body.FormData {
				if kv.Disabled || kv.Key == "" {
					continue
				}
				if kv.Type == "file" && kv.Src != "" {
					m[kv.Key] = "@" + kv.Src
				} else {
					m[kv.Key] = kv.Value
				}
			}
			if len(m) > 0 {
				formMap = m
			}
		}
	}

	var assertSpec *assert.Spec
	for _, ev := range events {
		if ev.Listen != "test" {
			continue
		}
		script := strings.Join(ev.Script.Exec, "\n")
		if m := getPMStatusRe().FindStringSubmatch(script); len(m) == 2 {
			var code int
			_, _ = fmt.Sscanf(m[1], "%d", &code)
			if code > 0 {
				assertSpec = &assert.Spec{Status: code}
				break
			}
		}
	}

	if len(headers) == 0 {
		headers = nil
	}
	return collection.RequestSpec{
		Name:    name,
		Method:  method,
		URL:     rawURL,
		Headers: headers,
		Body:    body,
		Form:    formMap,
		Assert:  assertSpec,
	}
}

func parsePostmanURL(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asStr string
	if json.Unmarshal(raw, &asStr) == nil && asStr != "" {
		return asStr
	}
	var obj pmURLObj
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	if strings.TrimSpace(obj.Raw) != "" {
		return strings.TrimSpace(obj.Raw)
	}
	var host string
	switch h := obj.Host.(type) {
	case string:
		host = h
	case []any:
		parts := make([]string, 0, len(h))
		for _, p := range h {
			parts = append(parts, fmt.Sprint(p))
		}
		host = strings.Join(parts, ".")
	}
	var pathStr string
	switch p := obj.Path.(type) {
	case string:
		pathStr = p
	case []any:
		parts := make([]string, 0, len(p))
		for _, seg := range p {
			parts = append(parts, fmt.Sprint(seg))
		}
		pathStr = strings.Join(parts, "/")
	}
	var b strings.Builder
	if obj.Protocol != "" {
		b.WriteString(obj.Protocol + "://")
	}
	b.WriteString(host)
	if obj.Port != "" {
		b.WriteString(":" + obj.Port)
	}
	if pathStr != "" {
		if !strings.HasPrefix(pathStr, "/") {
			b.WriteByte('/')
		}
		b.WriteString(pathStr)
	}
	q := url.Values{}
	for _, kv := range obj.Query {
		if kv.Disabled || kv.Key == "" {
			continue
		}
		q.Add(kv.Key, kv.Value)
	}
	if len(q) > 0 {
		b.WriteString("?" + q.Encode())
	}
	return b.String()
}

func authToHeader(a *pmAuth) (string, string) {
	switch strings.ToLower(strings.TrimSpace(a.Type)) {
	case "bearer":
		tok := extractAuthField(a.Bearer, "token")
		if tok != "" && isPlaceholder(tok) {
			return "Authorization", "Bearer " + tok
		}
		return "Authorization", "Bearer {{API_TOKEN}}"
	case "basic":
		return "Authorization", "Basic {{BASIC_AUTH}}"
	case "apikey":
		in := strings.ToLower(extractAuthField(a.APIKey, "in"))
		if in == "query" {
			return "", ""
		}
		key := extractAuthField(a.APIKey, "key")
		if key == "" {
			key = "X-API-Key"
		}
		val := extractAuthField(a.APIKey, "value")
		if val != "" && isPlaceholder(val) {
			return key, val
		}
		return key, "{{" + strings.ToUpper(strings.ReplaceAll(key, "-", "_")) + "}}"
	}
	return "", ""
}

// extractAuthField handles both Postman v2.1 array [{key,value}] and v2.0 object {key:val}.
func extractAuthField(raw json.RawMessage, key string) string {
	if len(raw) == 0 {
		return ""
	}
	var arr []struct {
		Key   string `json:"key"`
		Value any    `json:"value"`
	}
	if json.Unmarshal(raw, &arr) == nil {
		for _, it := range arr {
			if strings.EqualFold(it.Key, key) && it.Value != nil {
				return fmt.Sprint(it.Value)
			}
		}
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		if v, ok := obj[key]; ok && v != nil {
			return fmt.Sprint(v)
		}
	}
	return ""
}

func redactPMJSONSecrets(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if security.IsSensitiveKey(k) {
				if s, ok := val.(string); ok && s != "" && !isPlaceholder(s) {
					out[k] = "{{" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")) + "}}"
					continue
				}
			}
			out[k] = redactPMJSONSecrets(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, el := range x {
			out[i] = redactPMJSONSecrets(el)
		}
		return out
	default:
		return v
	}
}

func isPlaceholder(s string) bool {
	return strings.Contains(s, "{{") || strings.Contains(s, "${")
}

func sanitizeEnvName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' {
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
