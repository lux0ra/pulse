package collection

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/lux0ra/pulse/internal/assert"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
)

// Collection represents a YAML API test & request collection stored in the project.
type Collection struct {
	Name         string                       `yaml:"name" json:"name"`
	BaseURL      string                       `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	Env          string                       `yaml:"env,omitempty" json:"env,omitempty"`
	Vars         map[string]string            `yaml:"vars,omitempty" json:"vars,omitempty"`
	Environments map[string]map[string]string `yaml:"environments,omitempty" json:"environments,omitempty"`
	Headers      map[string]string            `yaml:"headers,omitempty" json:"headers,omitempty"`
	Requests     []RequestSpec                `yaml:"requests" json:"requests"`
	FilePath     string                       `yaml:"-" json:"file_path,omitempty"`
}

// RequestSpec defines a single step in a collection or request chain.
type RequestSpec struct {
	Name            string                 `yaml:"name" json:"name"`
	Method          string                 `yaml:"method" json:"method"`
	URL             string                 `yaml:"url" json:"url"`
	Headers         map[string]string      `yaml:"headers,omitempty" json:"headers,omitempty"`
	Body            any                    `yaml:"body,omitempty" json:"body,omitempty"`
	Timeout         string                 `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	FollowRedirects *bool                  `yaml:"follow_redirects,omitempty" json:"follow_redirects,omitempty"`
	Extract         map[string]ExtractSpec `yaml:"extract,omitempty" json:"extract,omitempty"`
	Assert          *assert.Spec           `yaml:"assert,omitempty" json:"assert,omitempty"`
}

// ExtractSpec extracts a value from a step's response into the runtime variable bag for chaining.
type ExtractSpec struct {
	Path   string `yaml:"path,omitempty" json:"path,omitempty"`     // JSON path (e.g. $.token)
	Header string `yaml:"header,omitempty" json:"header,omitempty"` // Response header name
	Secret bool   `yaml:"secret,omitempty" json:"secret,omitempty"` // Mask in all subsequent output & cache
}

// StepResult is the outcome of a single step execution.
type StepResult struct {
	Name       string           `json:"name"`
	Method     string           `json:"method"`
	URL        string           `json:"url"`
	StatusCode int              `json:"status_code,omitempty"`
	DurationMs int64            `json:"duration_ms"`
	Ref        string           `json:"ref,omitempty"`
	Passed     bool             `json:"passed"`
	Failures   []assert.Failure `json:"failures,omitempty"`
	Error      string           `json:"error,omitempty"`
	Analysis   *shrink.Analysis `json:"-"`
	Meta       store.EntryMeta  `json:"-"`
}

// RunReport summarizes a full collection run.
type RunReport struct {
	Collection string       `json:"collection"`
	File       string       `json:"file"`
	Env        string       `json:"env,omitempty"`
	Total      int          `json:"total"`
	Passed     int          `json:"passed"`
	Failed     int          `json:"failed"`
	DurationMs int64        `json:"duration_ms"`
	Steps      []StepResult `json:"steps"`
}

// RunOptions configures collection execution.
type RunOptions struct {
	Env      string
	Only     string // Run only step matching this name (plus earlier steps if needed? exact match when set)
	FailFast bool
	Vars     map[string]string
	Insecure bool
}

// Load reads and parses a YAML collection file.
func Load(path string) (*Collection, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var col Collection
	if err := yaml.Unmarshal(data, &col); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	col.FilePath = path
	if col.Name == "" {
		col.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return &col, nil
}

// Discover finds collection YAML files in dir (non-recursive + common subdirs like api/, collections/, .pulse/).
func Discover(dir string) []string {
	if dir == "" {
		dir = "."
	}
	candidates := []string{
		filepath.Join(dir, "pulse.yaml"),
		filepath.Join(dir, "pulse.yml"),
		filepath.Join(dir, ".pulse.yaml"),
		filepath.Join(dir, ".pulse.yml"),
	}
	var found []string
	seen := make(map[string]bool)
	add := func(p string) {
		abs, err := filepath.Abs(p)
		if err != nil {
			abs = p
		}
		if seen[abs] {
			return
		}
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			seen[abs] = true
			found = append(found, p)
		}
	}
	for _, c := range candidates {
		add(c)
	}
	globs := []string{
		filepath.Join(dir, "*.pulse.yaml"),
		filepath.Join(dir, "*.pulse.yml"),
		filepath.Join(dir, "api", "*.yaml"),
		filepath.Join(dir, "api", "*.yml"),
		filepath.Join(dir, "collections", "*.yaml"),
		filepath.Join(dir, "collections", "*.yml"),
		filepath.Join(dir, ".pulse", "*.yaml"),
		filepath.Join(dir, ".pulse", "*.yml"),
	}
	for _, g := range globs {
		if matches, err := filepath.Glob(g); err == nil {
			for _, m := range matches {
				add(m)
			}
		}
	}
	return found
}

// BuildVars resolves variables in priority order: .env < os.Environ < collection.Vars < environment < CLI overrides.
func (c *Collection) BuildVars(baseDir, envName string, overrides map[string]string, redactor *security.Redactor) (map[string]string, string) {
	if envName == "" {
		envName = c.Env
	}
	vars := security.LoadEnv(baseDir, envName, redactor)
	if c.BaseURL != "" {
		vars["base_url"] = c.BaseURL
	}
	for k, v := range c.Vars {
		vars[k] = Interpolate(v, vars)
		if security.IsSensitiveKey(k) {
			redactor.Register(k, vars[k])
		}
	}
	if envName != "" && c.Environments != nil {
		if envVars, ok := c.Environments[envName]; ok {
			for k, v := range envVars {
				vars[k] = Interpolate(v, vars)
				if security.IsSensitiveKey(k) {
					redactor.Register(k, vars[k])
				}
			}
		}
	}
	for k, v := range overrides {
		vars[k] = v
		if security.IsSensitiveKey(k) {
			redactor.Register(k, v)
		}
	}
	return vars, envName
}

var varRe = regexp.MustCompile(`\{\{\s*([A-Za-z0-9_.-]+)\s*\}\}|\$\{([A-Za-z0-9_.-]+)\}`)

// Interpolate expands {{var}} and ${var} placeholders using vars.
func Interpolate(s string, vars map[string]string) string {
	if s == "" || (!strings.Contains(s, "{{") && !strings.Contains(s, "${")) {
		return s
	}
	return varRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := varRe.FindStringSubmatch(match)
		key := sub[1]
		if key == "" {
			key = sub[2]
		}
		if val, ok := vars[key]; ok {
			return val
		}
		return match
	})
}

// Run executes the collection sequentially with variable chaining and assertions.
func Run(ctx context.Context, col *Collection, client *httpclient.Client, st *store.Store, opts RunOptions) (*RunReport, error) {
	baseDir := "."
	if col.FilePath != "" {
		baseDir = filepath.Dir(col.FilePath)
	}
	redactor := security.NewRedactor()
	vars, resolvedEnv := col.BuildVars(baseDir, opts.Env, opts.Vars, redactor)

	startAll := time.Now()
	report := &RunReport{
		Collection: col.Name,
		File:       col.FilePath,
		Env:        resolvedEnv,
	}

	for _, step := range col.Requests {
		if opts.Only != "" && !strings.EqualFold(step.Name, opts.Only) {
			continue
		}
		res := ExecuteStep(ctx, col, step, vars, client, st, redactor, opts.Insecure)
		report.Steps = append(report.Steps, res)
		report.Total++
		if res.Passed {
			report.Passed++
		} else {
			report.Failed++
			if opts.FailFast {
				break
			}
		}
	}
	report.DurationMs = time.Since(startAll).Milliseconds()
	return report, nil
}

// ExecuteStep runs a single RequestSpec, applies extractions into vars, and evaluates assertions.
func ExecuteStep(
	ctx context.Context,
	col *Collection,
	step RequestSpec,
	vars map[string]string,
	client *httpclient.Client,
	st *store.Store,
	redactor *security.Redactor,
	insecure bool,
) StepResult {
	method := strings.ToUpper(strings.TrimSpace(step.Method))
	if method == "" {
		method = http.MethodGet
	}
	rawURL := Interpolate(step.URL, vars)
	if !strings.Contains(rawURL, "://") && vars["base_url"] != "" {
		rawURL = strings.TrimRight(vars["base_url"], "/") + "/" + strings.TrimLeft(rawURL, "/")
	}

	headers := make(http.Header)
	for k, v := range col.Headers {
		headers.Set(k, Interpolate(v, vars))
	}
	for k, v := range step.Headers {
		headers.Set(k, Interpolate(v, vars))
	}

	var bodyReader io.Reader
	if step.Body != nil {
		bodyBytes, isJSON := encodeBody(step.Body, vars)
		bodyReader = bytes.NewReader(bodyBytes)
		if isJSON && headers.Get("Content-Type") == "" {
			headers.Set("Content-Type", "application/json")
		}
	}

	timeout := httpclient.DefaultTimeout
	if step.Timeout != "" {
		if d, err := time.ParseDuration(step.Timeout); err == nil {
			timeout = d
		}
	}
	follow := true
	if step.FollowRedirects != nil {
		follow = *step.FollowRedirects
	}

	req := httpclient.Request{
		Method:          method,
		URL:             rawURL,
		Headers:         headers,
		Body:            bodyReader,
		Timeout:         timeout,
		FollowRedirects: follow,
		Insecure:        insecure,
	}

	// Capture bounded body bytes only when assertions or JSON extractions require them;
	// otherwise stream directly through shrink.Analyze.
	needBodyBuf := (step.Assert != nil && (len(step.Assert.JSON) > 0 || len(step.Assert.Contains) > 0 || len(step.Assert.NotContains) > 0))
	for _, ex := range step.Extract {
		if ex.Path != "" {
			needBodyBuf = true
			break
		}
	}

	var (
		captured []byte
		analysis *shrink.Analysis
	)
	res, err := client.Do(ctx, req, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
		if needBodyBuf {
			var buf bytes.Buffer
			tee := io.TeeReader(body, &limitedBuf{w: &buf, max: 4 * 1024 * 1024})
			a, aErr := shrink.Analyze(meta, tee, shrink.Options{MaxTokens: 400})
			analysis = a
			captured = buf.Bytes()
			return aErr
		}
		a, aErr := shrink.Analyze(meta, body, shrink.Options{MaxTokens: 400})
		analysis = a
		return aErr
	})

	stepRes := StepResult{
		Name:   step.Name,
		Method: method,
		URL:    redactor.RedactURL(rawURL),
	}
	if err != nil {
		stepRes.Error = err.Error()
		stepRes.Passed = false
		return stepRes
	}

	stepRes.StatusCode = res.Meta.StatusCode
	stepRes.DurationMs = res.Meta.Timings.TotalMs
	stepRes.Ref = res.Meta.ID
	stepRes.Analysis = analysis
	stepRes.Meta = res.Meta

	// Extract values for downstream chaining (never printed!).
	for varName, ex := range step.Extract {
		var extracted string
		if ex.Header != "" {
			extracted = res.Meta.Headers.Get(ex.Header)
		} else if ex.Path != "" && len(captured) > 0 {
			val, pErr := shrink.Pick(bytes.NewReader(captured), ex.Path)
			if pErr == nil && val != nil {
				extracted = fmt.Sprint(val)
			}
		}
		if extracted != "" {
			vars[varName] = extracted
			if ex.Secret || security.IsSensitiveKey(varName) {
				redactor.Register(varName, extracted)
			}
		}
	}

	// Evaluate assertions.
	if step.Assert != nil {
		spec := interpolateAssert(*step.Assert, vars)
		stepRes.Failures = assert.Evaluate(spec, res.Meta, captured)
		stepRes.Passed = len(stepRes.Failures) == 0
	} else {
		// Default expectation when no explicit assert block: HTTP 2xx/3xx.
		if res.Meta.StatusCode >= 400 {
			stepRes.Failures = []assert.Failure{{
				Check:    "status",
				Expected: "<400",
				Actual:   fmt.Sprintf("%d", res.Meta.StatusCode),
			}}
			stepRes.Passed = false
		} else {
			stepRes.Passed = true
		}
	}
	return stepRes
}

func encodeBody(body any, vars map[string]string) ([]byte, bool) {
	switch v := body.(type) {
	case string:
		s := Interpolate(v, vars)
		trim := strings.TrimSpace(s)
		return []byte(s), strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[")
	default:
		expanded := interpolateAny(v, vars)
		b, err := json.Marshal(expanded)
		if err != nil {
			return []byte(fmt.Sprint(expanded)), false
		}
		return b, true
	}
}

func interpolateAny(v any, vars map[string]string) any {
	switch x := v.(type) {
	case string:
		return Interpolate(x, vars)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = interpolateAny(val, vars)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = interpolateAny(val, vars)
		}
		return out
	default:
		return v
	}
}

func interpolateAssert(spec assert.Spec, vars map[string]string) assert.Spec {
	if len(spec.Headers) > 0 {
		h := make(map[string]string, len(spec.Headers))
		for k, v := range spec.Headers {
			h[k] = Interpolate(v, vars)
		}
		spec.Headers = h
	}
	if len(spec.JSON) > 0 {
		jc := make([]assert.JSONCheck, len(spec.JSON))
		copy(jc, spec.JSON)
		for i := range jc {
			if s, ok := jc[i].Equals.(string); ok {
				jc[i].Equals = Interpolate(s, vars)
			}
			jc[i].Contains = Interpolate(jc[i].Contains, vars)
		}
		spec.JSON = jc
	}
	return spec
}

type limitedBuf struct {
	w   *bytes.Buffer
	max int
}

func (l *limitedBuf) Write(p []byte) (int, error) {
	rem := l.max - l.w.Len()
	if rem > 0 {
		if len(p) > rem {
			l.w.Write(p[:rem])
		} else {
			l.w.Write(p)
		}
	}
	return len(p), nil
}
