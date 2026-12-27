package spec

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lux0ra/pulse/internal/collection"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/store"
)

// Document is a compact parsed representation of an OpenAPI 3.x or Swagger 2.0 specification.
type Document struct {
	Title     string     `json:"title"`
	Version   string     `json:"version"`
	BaseURL   string     `json:"base_url,omitempty"`
	Endpoints []Endpoint `json:"endpoints"`
}

// Endpoint describes a single API route in ultra-compact agent-friendly form.
type Endpoint struct {
	Method  string   `json:"method"`
	Path    string   `json:"path"`
	Summary string   `json:"summary,omitempty"`
	Params  []string `json:"params,omitempty"`
	Body    string   `json:"body,omitempty"`
	Resp    string   `json:"resp,omitempty"`
}

// Load reads an OpenAPI/Swagger spec (JSON or YAML) from a local file path or HTTP(S) URL.
func Load(ctx context.Context, source string) (*Document, error) {
	var raw []byte
	var err error
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		client := httpclient.NewClient()
		_, err = client.Do(ctx, httpclient.Request{
			Method:          http.MethodGet,
			URL:             source,
			FollowRedirects: true,
		}, nil, nil, func(_ store.EntryMeta, body io.Reader) error {
			raw, err = io.ReadAll(io.LimitReader(body, 16*1024*1024))
			return err
		})
		if err != nil {
			return nil, err
		}
	} else {
		raw, err = os.ReadFile(source)
		if err != nil {
			return nil, err
		}
	}
	return Parse(raw)
}

// Parse parses OpenAPI 3.x or Swagger 2.0 bytes (JSON or YAML) into a compact Document.
func Parse(raw []byte) (*Document, error) {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		if yErr := yaml.Unmarshal(raw, &root); yErr != nil {
			return nil, fmt.Errorf("parse OpenAPI spec (JSON/YAML): %w", err)
		}
	}

	doc := &Document{}
	if info, ok := asMap(root["info"]); ok {
		doc.Title = asStr(info["title"])
		doc.Version = asStr(info["version"])
	}
	// OpenAPI 3.x servers
	if servers, ok := root["servers"].([]any); ok && len(servers) > 0 {
		if s0, ok := asMap(servers[0]); ok {
			doc.BaseURL = asStr(s0["url"])
		}
	}
	// Swagger 2.0 host + basePath
	if doc.BaseURL == "" && asStr(root["host"]) != "" {
		scheme := "https"
		if schemes, ok := root["schemes"].([]any); ok && len(schemes) > 0 {
			scheme = asStr(schemes[0])
		}
		doc.BaseURL = scheme + "://" + asStr(root["host"]) + asStr(root["basePath"])
	}

	paths, ok := asMap(root["paths"])
	if !ok {
		return nil, fmt.Errorf("spec has no 'paths' object")
	}

	pathKeys := make([]string, 0, len(paths))
	for p := range paths {
		pathKeys = append(pathKeys, p)
	}
	sort.Strings(pathKeys)

	httpMethodOrder := []string{"get", "post", "put", "patch", "delete", "head", "options"}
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
			ep := Endpoint{
				Method:  strings.ToUpper(m),
				Path:    p,
				Summary: compactText(asStr(op["summary"]), 70),
			}
			if ep.Summary == "" {
				ep.Summary = compactText(asStr(op["operationId"]), 50)
			}
			// Parameters
			if params, ok := op["parameters"].([]any); ok {
				for _, pr := range params {
					pm := resolveRef(root, pr)
					if pm == nil {
						continue
					}
					name := asStr(pm["name"])
					in := asStr(pm["in"])
					req := ""
					if b, ok := pm["required"].(bool); ok && b {
						req = "*"
					}
					if name != "" {
						ep.Params = append(ep.Params, fmt.Sprintf("%s(%s)%s", name, in, req))
					}
				}
			}
			// Request body (OpenAPI 3.x)
			if rb := resolveRef(root, op["requestBody"]); rb != nil {
				if content, ok := asMap(rb["content"]); ok {
					for _, media := range content {
						if mm, ok := asMap(media); ok {
							if sch := resolveRef(root, mm["schema"]); sch != nil {
								ep.Body = compactSchema(root, sch, 0)
								break
							}
						}
					}
				}
			}
			// Primary 2xx response schema
			if resps, ok := asMap(op["responses"]); ok {
				for _, code := range []string{"200", "201", "202", "204", "default"} {
					if rObj := resolveRef(root, resps[code]); rObj != nil {
						if content, ok := asMap(rObj["content"]); ok {
							for _, media := range content {
								if mm, ok := asMap(media); ok {
									if sch := resolveRef(root, mm["schema"]); sch != nil {
										ep.Resp = code + ":" + compactSchema(root, sch, 0)
										break
									}
								}
							}
						} else if sch := resolveRef(root, rObj["schema"]); sch != nil {
							ep.Resp = code + ":" + compactSchema(root, sch, 0)
						}
						if ep.Resp != "" {
							break
						}
					}
				}
			}
			doc.Endpoints = append(doc.Endpoints, ep)
		}
	}
	return doc, nil
}

// Filter narrows endpoints by substring grep or exact "METHOD /path" filter.
func (d *Document) Filter(grep, endpoint string) []Endpoint {
	grep = strings.ToLower(strings.TrimSpace(grep))
	endpoint = strings.ToLower(strings.TrimSpace(endpoint))
	var out []Endpoint
	for _, ep := range d.Endpoints {
		if endpoint != "" {
			sig := strings.ToLower(ep.Method + " " + ep.Path)
			if sig != endpoint && strings.ToLower(ep.Path) != endpoint {
				continue
			}
		}
		if grep != "" {
			hay := strings.ToLower(ep.Method + " " + ep.Path + " " + ep.Summary + " " + strings.Join(ep.Params, " "))
			if !strings.Contains(hay, grep) {
				continue
			}
		}
		out = append(out, ep)
	}
	return out
}

// FormatCompact renders a token-efficient map of the API (typically 95-99% smaller than raw OpenAPI JSON).
func (d *Document) FormatCompact(endpoints []Endpoint, detailed bool) string {
	var b strings.Builder
	title := d.Title
	if title == "" {
		title = "API"
	}
	fmt.Fprintf(&b, "spec: %s %s (%d/%d endpoints)", title, d.Version, len(endpoints), len(d.Endpoints))
	if d.BaseURL != "" {
		fmt.Fprintf(&b, " base=%s", d.BaseURL)
	}
	for _, ep := range endpoints {
		fmt.Fprintf(&b, "\n%-6s %s", ep.Method, ep.Path)
		if ep.Summary != "" {
			fmt.Fprintf(&b, " — %s", ep.Summary)
		}
		if detailed || len(endpoints) <= 12 {
			if len(ep.Params) > 0 {
				fmt.Fprintf(&b, "\n       params: %s", strings.Join(ep.Params, ", "))
			}
			if ep.Body != "" {
				fmt.Fprintf(&b, "\n       body: %s", ep.Body)
			}
			if ep.Resp != "" {
				fmt.Fprintf(&b, "\n       resp: %s", ep.Resp)
			}
		}
	}
	return b.String()
}

// ToCollection generates a starter YAML collection from filtered endpoints.
func (d *Document) ToCollection(endpoints []Endpoint) (string, error) {
	col := collection.Collection{
		Name:    d.Title,
		BaseURL: d.BaseURL,
		Env:     "dev",
		Headers: map[string]string{"Accept": "application/json"},
	}
	if col.Name == "" {
		col.Name = "Generated API Suite"
	}
	for _, ep := range endpoints {
		name := strings.ToLower(ep.Method) + "-" + strings.Trim(strings.NewReplacer("/", "-", "{", "", "}", "").Replace(ep.Path), "-")
		if name == "" {
			name = "root"
		}
		col.Requests = append(col.Requests, collection.RequestSpec{
			Name:   name,
			Method: ep.Method,
			URL:    "{{base_url}}" + ep.Path,
		})
	}
	b, err := yaml.Marshal(col)
	return string(b), err
}

func resolveRef(root map[string]any, v any) map[string]any {
	m, ok := asMap(v)
	if !ok {
		return nil
	}
	ref := asStr(m["$ref"])
	if ref == "" || !strings.HasPrefix(ref, "#/") {
		return m
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
	var cur any = root
	for _, part := range parts {
		cm, ok := asMap(cur)
		if !ok {
			return m
		}
		cur = cm[part]
	}
	if target, ok := asMap(cur); ok {
		return target
	}
	return m
}

func compactSchema(root map[string]any, s map[string]any, depth int) string {
	if s == nil || depth > 3 {
		return "..."
	}
	s = resolveRef(root, s)
	t := asStr(s["type"])
	if t == "array" {
		if items, ok := asMap(s["items"]); ok {
			return "[]" + compactSchema(root, items, depth+1)
		}
		return "[]any"
	}
	if props, ok := asMap(s["properties"]); ok && len(props) > 0 {
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		limit := len(keys)
		extra := 0
		if limit > 12 {
			extra = limit - 12
			limit = 12
		}
		fs := make([]string, 0, limit+1)
		for i := 0; i < limit; i++ {
			k := keys[i]
			fs = append(fs, k+":"+compactSchema(root, resolveRef(root, props[k]), depth+1))
		}
		if extra > 0 {
			fs = append(fs, fmt.Sprintf("+%d", extra))
		}
		return "{" + strings.Join(fs, ", ") + "}"
	}
	if t != "" {
		return t
	}
	return "any"
}

func asMap(v any) (map[string]any, bool) {
	if v == nil {
		return nil, false
	}
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	return nil, false
}

func asStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func compactText(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		return s[:max-1] + "…"
	}
	return s
}
