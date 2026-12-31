package spec

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lux0ra/pulse/internal/assert"
	"github.com/lux0ra/pulse/internal/collection"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
)

// LoadRaw loads raw OpenAPI/Swagger bytes from a local file or HTTP(S) URL.
func LoadRaw(ctx context.Context, source string) ([]byte, error) {
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		client := httpclient.NewClient()
		defer client.CloseIdleConnections()
		var raw []byte
		var readErr error
		red := security.NewRedactor()
		res, doErr := client.Do(ctx, httpclient.Request{
			Method:          http.MethodGet,
			URL:             source,
			FollowRedirects: true,
		}, nil, red, func(_ store.EntryMeta, body io.Reader) error {
			raw, readErr = io.ReadAll(io.LimitReader(body, 16*1024*1024))
			return readErr
		})
		if doErr != nil {
			return nil, doErr
		}
		if res.Meta.StatusCode >= 400 {
			return nil, fmt.Errorf("fetch spec %s: HTTP %s", red.RedactURL(source), security.StripANSI(res.Meta.Status))
		}
		return raw, nil
	}
	f, err := os.Open(source)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	const maxSpecBytes = 16 * 1024 * 1024
	raw, err := io.ReadAll(io.LimitReader(f, maxSpecBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSpecBytes {
		return nil, fmt.Errorf("spec file %q exceeds %d-byte limit", source, maxSpecBytes)
	}
	return raw, nil
}

// GenerateCollection converts an OpenAPI 3.x / Swagger 2.0 specification (JSON or YAML)
// into a runnable Pulse YAML collection with synthesized example JSON bodies,
// baseline status assertions, and auth placeholders.
func GenerateCollection(raw []byte, grep, endpoint string) (*collection.Collection, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		if yErr := yaml.Unmarshal(raw, &root); yErr != nil {
			return nil, fmt.Errorf("parse OpenAPI spec (JSON/YAML): %w", err)
		}
	}
	doc, err := parseRoot(root)
	if err != nil {
		return nil, err
	}
	filtered := doc.Filter(grep, endpoint)
	wantSet := make(map[string]bool, len(filtered))
	for _, ep := range filtered {
		wantSet[ep.Method+" "+ep.Path] = true
	}

	baseURL := strings.TrimRight(doc.BaseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.example.com"
	}
	name := doc.Title
	if name == "" {
		name = "Generated API Suite"
	}

	col := &collection.Collection{
		Name:    name,
		BaseURL: baseURL,
		Env:     "dev",
		Environments: map[string]map[string]string{
			"dev": {"base_url": baseURL},
		},
		Headers: map[string]string{
			"Accept": "application/json",
		},
	}

	// Detect bearer / API key security requirement in spec.
	if specHasAuth(root) {
		col.Headers["Authorization"] = "Bearer {{API_TOKEN}}"
	}

	paths, _ := asMap(root["paths"])
	pathKeys := make([]string, 0, len(paths))
	for p := range paths {
		pathKeys = append(pathKeys, p)
	}
	sort.Strings(pathKeys)

	httpMethodOrder := []string{"get", "post", "put", "patch", "delete", "head", "options"}
	usedNames := make(map[string]int)

	for _, p := range pathKeys {
		item, ok := asMap(paths[p])
		if !ok {
			continue
		}
		for _, m := range httpMethodOrder {
			op, ok := asMap(item[m])
			if !ok {
				continue
			}
			method := strings.ToUpper(m)
			cleanPath := security.StripANSI(p)
			if !wantSet[method+" "+cleanPath] {
				continue
			}

			stepName := buildStepName(method, cleanPath, asStr(op["operationId"]), usedNames)
			epPath := cleanPath
			if !strings.HasPrefix(epPath, "/") {
				epPath = "/" + epPath
			}
			// Replace OpenAPI {param} with Pulse {{param}} placeholders so users can override via vars/.env.
			urlPath := convertPathParams(epPath)

			step := collection.RequestSpec{
				Name:   stepName,
				Method: method,
				URL:    "{{base_url}}" + urlPath,
			}

			// Synthesize request JSON body if defined (OpenAPI 3.x or Swagger 2.0).
			if bodyVal := extractSampleBody(root, op); bodyVal != nil {
				step.Body = bodyVal
				step.Headers = map[string]string{"Content-Type": "application/json"}
			}

			// Pick first 2xx status code from responses for baseline assertion.
			status := pickSuccessStatus(op)
			step.Assert = &assert.Spec{
				Status: status,
			}
			col.Requests = append(col.Requests, step)
		}
	}

	return col, nil
}

// MarshalCollectionYAML serializes a generated Collection into clean YAML bytes.
func MarshalCollectionYAML(col *collection.Collection) ([]byte, error) {
	return yaml.Marshal(col)
}

func specHasAuth(root map[string]any) bool {
	if sec, ok := root["security"].([]any); ok && len(sec) > 0 {
		return true
	}
	if comps, ok := asMap(root["components"]); ok {
		if schemes, ok := asMap(comps["securitySchemes"]); ok && len(schemes) > 0 {
			return true
		}
	}
	if defs, ok := asMap(root["securityDefinitions"]); ok && len(defs) > 0 {
		return true
	}
	return false
}

func buildStepName(method, path, opID string, used map[string]int) string {
	base := ""
	if opID != "" {
		base = sanitizeStepID(opID)
	}
	if base == "" {
		cleaned := strings.NewReplacer("/", "-", "{", "", "}", "").Replace(path)
		cleaned = strings.Trim(cleaned, "-")
		if cleaned == "" {
			cleaned = "root"
		}
		base = strings.ToLower(method) + "-" + sanitizeStepID(cleaned)
	}
	used[base]++
	if used[base] == 1 {
		return base
	}
	return fmt.Sprintf("%s-%d", base, used[base])
}

func sanitizeStepID(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(s) {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlphaNum {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func convertPathParams(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] == '{' {
			end := strings.IndexByte(p[i+1:], '}')
			if end > 0 {
				param := p[i+1 : i+1+end]
				b.WriteString("{{")
				b.WriteString(param)
				b.WriteString("}}")
				i += end + 1
				continue
			}
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

func pickSuccessStatus(op map[string]any) int {
	resps, ok := asMap(op["responses"])
	if !ok {
		return 200
	}
	for _, codeStr := range []string{"200", "201", "202", "204"} {
		if _, exists := resps[codeStr]; exists {
			if n, err := strconv.Atoi(codeStr); err == nil {
				return n
			}
		}
	}
	// Check any other 2xx numeric key deterministically.
	keys := make([]string, 0, len(resps))
	for k := range resps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if n, err := strconv.Atoi(k); err == nil && n >= 200 && n < 300 {
			return n
		}
	}
	return 200
}

func extractSampleBody(root, op map[string]any) any {
	// OpenAPI 3.x requestBody
	if rb := resolveRef(root, op["requestBody"]); rb != nil {
		if content, ok := asMap(rb["content"]); ok {
			if mm, ok := asMap(content["application/json"]); ok {
				if ex, ok := mm["example"]; ok && ex != nil {
					return ex
				}
				if sch := resolveRef(root, mm["schema"]); sch != nil {
					return synthesizeSample(root, sch, 0)
				}
			}
			if sch := pickMediaSchema(root, content); sch != nil {
				return synthesizeSample(root, sch, 0)
			}
		}
	}
	// Swagger 2.0 in:"body" parameter
	if params, ok := op["parameters"].([]any); ok {
		for _, pr := range params {
			pm := resolveRef(root, pr)
			if pm != nil && asStr(pm["in"]) == "body" {
				if sch := resolveRef(root, pm["schema"]); sch != nil {
					return synthesizeSample(root, sch, 0)
				}
			}
		}
	}
	return nil
}

func synthesizeSample(root, s map[string]any, depth int) any {
	if s == nil || depth > 3 {
		return nil
	}
	s = resolveRef(root, s)
	if s == nil {
		return nil
	}
	if ex, ok := s["example"]; ok && ex != nil {
		return ex
	}
	if def, ok := s["default"]; ok && def != nil {
		return def
	}
	if enumVals, ok := s["enum"].([]any); ok && len(enumVals) > 0 {
		return enumVals[0]
	}

	// Merge allOf properties if present.
	if allOf, ok := s["allOf"].([]any); ok && len(allOf) > 0 {
		merged := make(map[string]any)
		for _, sub := range allOf {
			if subMap := resolveRef(root, sub); subMap != nil {
				if v, ok := synthesizeSample(root, subMap, depth+1).(map[string]any); ok {
					for k, val := range v {
						merged[k] = val
					}
				}
			}
		}
		if len(merged) > 0 {
			return merged
		}
	}

	t := asStr(s["type"])
	if t == "" {
		if _, hasProps := asMap(s["properties"]); hasProps {
			t = "object"
		}
	}
	switch t {
	case "object":
		props, ok := asMap(s["properties"])
		if !ok || len(props) == 0 {
			return map[string]any{}
		}
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(keys))
		for i, k := range keys {
			if i >= 12 {
				break
			}
			ps := resolveRef(root, props[k])
			if ps == nil {
				continue
			}
			if ro, _ := ps["readOnly"].(bool); ro {
				continue
			}
			out[k] = synthesizeSample(root, ps, depth+1)
		}
		return out
	case "array":
		if items := resolveRef(root, s["items"]); items != nil {
			elem := synthesizeSample(root, items, depth+1)
			if elem != nil {
				return []any{elem}
			}
		}
		return []any{}
	case "integer":
		return 1
	case "number":
		return 1.5
	case "boolean":
		return true
	case "string":
		switch asStr(s["format"]) {
		case "email":
			return "user@example.com"
		case "uuid":
			return "00000000-0000-4000-8000-000000000001"
		case "date-time":
			return "2026-01-01T00:00:00Z"
		case "date":
			return "2026-01-01"
		case "uri", "url":
			return "https://example.com"
		default:
			return "example"
		}
	default:
		return "example"
	}
}
