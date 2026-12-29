package collection

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	Cookies      bool                         `yaml:"cookies,omitempty" json:"cookies,omitempty"`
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
	Query           map[string]string      `yaml:"query,omitempty" json:"query,omitempty"`
	Headers         map[string]string      `yaml:"headers,omitempty" json:"headers,omitempty"`
	BasicAuth       string                 `yaml:"basic_auth,omitempty" json:"basic_auth,omitempty"`
	Body            any                    `yaml:"body,omitempty" json:"body,omitempty"`
	Form            map[string]string      `yaml:"form,omitempty" json:"form,omitempty"`
	URLEncoded      map[string]string      `yaml:"urlencoded,omitempty" json:"urlencoded,omitempty"`
	Timeout         string                 `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	FollowRedirects *bool                  `yaml:"follow_redirects,omitempty" json:"follow_redirects,omitempty"`
	DependsOn       []string               `yaml:"depends_on,omitempty" json:"depends_on,omitempty"`
	Extract         map[string]ExtractSpec `yaml:"extract,omitempty" json:"extract,omitempty"`
	Assert          *assert.Spec           `yaml:"assert,omitempty" json:"assert,omitempty"`
}

// ExtractSpec extracts a value from a step's response into the runtime variable bag for chaining.
type ExtractSpec struct {
	Path   string `yaml:"path,omitempty" json:"path,omitempty"`     // JSON path (e.g. $.token)
	Header string `yaml:"header,omitempty" json:"header,omitempty"` // Response header name
	Regex  string `yaml:"regex,omitempty" json:"regex,omitempty"`   // Optional regex extraction (group 1 or full match)
	Secret bool   `yaml:"secret,omitempty" json:"secret,omitempty"` // Mask in all subsequent output & cache
	Strict bool   `yaml:"strict,omitempty" json:"strict,omitempty"` // Fail step if extraction yields empty/not found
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
	Env            string
	Only           string
	FailFast       bool
	Vars           map[string]string
	Insecure       bool
	ProjectEnvOnly bool // When true (MCP default), never interpolate host os.Environ() into requests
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

// BuildVars resolves variables deterministically in priority order:
// .env < os.Environ < collection.Vars < environment < CLI overrides.
func (c *Collection) BuildVars(baseDir, envName string, overrides map[string]string, redactor *security.Redactor) (map[string]string, string) {
	return c.buildVarsMode(baseDir, envName, overrides, redactor, false)
}

func (c *Collection) buildVarsMode(baseDir, envName string, overrides map[string]string, redactor *security.Redactor, projectEnvOnly bool) (map[string]string, string) {
	if envName == "" {
		envName = c.Env
	}
	var vars map[string]string
	if projectEnvOnly {
		vars = security.LoadProjectEnv(baseDir, envName, redactor)
	} else {
		vars = security.LoadEnv(baseDir, envName, redactor)
	}
	if c.BaseURL != "" {
		vars["base_url"] = c.BaseURL
	}
	applyLayer := func(layer map[string]string) {
		if len(layer) == 0 {
			return
		}
		keys := make([]string, 0, len(layer))
		for k := range layer {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		// Copy raw values first, then perform 2 deterministic interpolation passes so cross-references resolve regardless of order.
		for _, k := range keys {
			vars[k] = layer[k]
		}
		for pass := 0; pass < 2; pass++ {
			for _, k := range keys {
				vars[k] = Interpolate(vars[k], vars)
			}
		}
		for _, k := range keys {
			if security.IsSensitiveKey(k) {
				redactor.Register(k, vars[k])
			}
		}
	}
	applyLayer(c.Vars)
	if envName != "" && c.Environments != nil {
		applyLayer(c.Environments[envName])
	}
	for k, v := range overrides {
		vars[k] = v
		if security.IsSensitiveKey(k) {
			redactor.Register(k, v)
		}
	}
	return vars, envName
}

var (
	varReOnce sync.Once
	varRe     *regexp.Regexp
)

func getVarRe() *regexp.Regexp {
	varReOnce.Do(func() {
		varRe = regexp.MustCompile(`\{\{\s*(\$?[A-Za-z0-9_.-]+)\s*\}\}|\$\{([A-Za-z0-9_.-]+)\}`)
	})
	return varRe
}

func evalDynamicVar(key string) (string, bool) {
	switch key {
	case "$uuid":
		var b [16]byte
		_, _ = rand.Read(b[:])
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), true
	case "$timestamp":
		return strconv.FormatInt(time.Now().Unix(), 10), true
	case "$isoTimestamp":
		return time.Now().UTC().Format(time.RFC3339), true
	case "$randomInt":
		var b [4]byte
		_, _ = rand.Read(b[:])
		return strconv.FormatUint(uint64(binary.BigEndian.Uint32(b[:])%1000000), 10), true
	}
	return "", false
}

// Interpolate expands {{var}}, ${var}, and built-in dynamic generators ({{$uuid}}, {{$timestamp}}, {{$isoTimestamp}}, {{$randomInt}}).
func Interpolate(s string, vars map[string]string) string {
	if s == "" || (!strings.Contains(s, "{{") && !strings.Contains(s, "${")) {
		return s
	}
	re := getVarRe()
	return re.ReplaceAllStringFunc(s, func(match string) string {
		sub := re.FindStringSubmatch(match)
		key := sub[1]
		if key == "" {
			key = sub[2]
		}
		if strings.HasPrefix(key, "$") {
			if dv, ok := evalDynamicVar(key); ok {
				return dv
			}
		}
		if val, ok := vars[key]; ok {
			return val
		}
		return match
	})
}

// Run executes the collection sequentially with variable chaining, optional shared cookies, depends_on, and assertions.
func Run(ctx context.Context, col *Collection, client *httpclient.Client, st *store.Store, opts RunOptions) (*RunReport, error) {
	baseDir := "."
	if col.FilePath != "" {
		baseDir = filepath.Dir(col.FilePath)
	}
	redactor := security.NewRedactor()
	vars, resolvedEnv := col.buildVarsMode(baseDir, opts.Env, opts.Vars, redactor, opts.ProjectEnvOnly)
	typedVars := make(map[string]any)

	var sharedJar *cookiejar.Jar
	if col.Cookies {
		sharedJar, _ = httpclient.NewCookieJar()
	}

	stepsToRun, err := selectStepsWithDeps(col.Requests, opts.Only)
	if err != nil {
		return nil, err
	}

	startAll := time.Now()
	report := &RunReport{
		Collection: col.Name,
		File:       col.FilePath,
		Env:        resolvedEnv,
	}

	for _, step := range stepsToRun {
		res := executeStepInternal(ctx, col, step, vars, typedVars, sharedJar, client, st, redactor, opts.Insecure)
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

func selectStepsWithDeps(all []RequestSpec, only string) ([]RequestSpec, error) {
	if only == "" {
		return all, nil
	}
	byName := make(map[string]RequestSpec, len(all))
	for _, s := range all {
		byName[strings.ToLower(s.Name)] = s
	}
	target, ok := byName[strings.ToLower(only)]
	if !ok {
		return nil, nil
	}
	var ordered []RequestSpec
	visited := make(map[string]int) // 1=visiting, 2=done
	var dfs func(step RequestSpec) error
	dfs = func(step RequestSpec) error {
		key := strings.ToLower(step.Name)
		if visited[key] == 2 {
			return nil
		}
		if visited[key] == 1 {
			return fmt.Errorf("cyclic depends_on detected involving step %q", step.Name)
		}
		visited[key] = 1
		for _, dep := range step.DependsOn {
			depSpec, exists := byName[strings.ToLower(dep)]
			if !exists {
				return fmt.Errorf("step %q depends_on unknown step %q", step.Name, dep)
			}
			if err := dfs(depSpec); err != nil {
				return err
			}
		}
		visited[key] = 2
		ordered = append(ordered, step)
		return nil
	}
	if err := dfs(target); err != nil {
		return nil, err
	}
	return ordered, nil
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
	return executeStepInternal(ctx, col, step, vars, nil, nil, client, st, redactor, insecure)
}

func executeStepInternal(
	ctx context.Context,
	col *Collection,
	step RequestSpec,
	vars map[string]string,
	typedVars map[string]any,
	sharedJar *cookiejar.Jar,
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

	var qVals url.Values
	if len(step.Query) > 0 {
		qVals = make(url.Values, len(step.Query))
		qKeys := make([]string, 0, len(step.Query))
		for k := range step.Query {
			qKeys = append(qKeys, k)
		}
		sort.Strings(qKeys)
		for _, k := range qKeys {
			qVals.Add(k, Interpolate(step.Query[k], vars))
		}
	}

	headers := make(http.Header)
	for k, v := range col.Headers {
		val := Interpolate(v, vars)
		headers.Set(k, val)
		if redactor != nil && security.IsSensitiveHeader(k) {
			redactor.RegisterHeaderSecrets(k, val)
		}
	}
	for k, v := range step.Headers {
		if v == "" {
			headers.Del(k)
			continue
		}
		val := Interpolate(v, vars)
		headers.Set(k, val)
		if redactor != nil && security.IsSensitiveHeader(k) {
			redactor.RegisterHeaderSecrets(k, val)
		}
	}

	var bodyReader io.Reader
	var formFields []httpclient.FormField
	switch {
	case len(step.Form) > 0:
		fKeys := make([]string, 0, len(step.Form))
		for k := range step.Form {
			fKeys = append(fKeys, k)
		}
		sort.Strings(fKeys)
		for _, k := range fKeys {
			formFields = append(formFields, httpclient.FormField{Key: k, Value: Interpolate(step.Form[k], vars)})
		}
	case len(step.URLEncoded) > 0:
		uv := url.Values{}
		uKeys := make([]string, 0, len(step.URLEncoded))
		for k := range step.URLEncoded {
			uKeys = append(uKeys, k)
		}
		sort.Strings(uKeys)
		for _, k := range uKeys {
			uv.Add(k, Interpolate(step.URLEncoded[k], vars))
		}
		bodyReader = strings.NewReader(uv.Encode())
		if headers.Get("Content-Type") == "" {
			headers.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	case step.Body != nil:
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

	// Capture unredacted headers when step extracts headers (so sensitive headers like Set-Cookie / X-Auth-Token work!).
	var rawRespHeaders http.Header
	needHeaderExtract := false
	for _, ex := range step.Extract {
		if ex.Header != "" {
			needHeaderExtract = true
			break
		}
	}

	req := httpclient.Request{
		Method:          method,
		URL:             rawURL,
		Query:           qVals,
		Headers:         headers,
		Body:            bodyReader,
		FormFields:      formFields,
		BasicAuth:       Interpolate(step.BasicAuth, vars),
		Jar:             sharedJar,
		Timeout:         timeout,
		FollowRedirects: follow,
		Insecure:        insecure,
	}
	if needHeaderExtract {
		req.OnRawHeaders = func(h http.Header) {
			rawRespHeaders = h
		}
	}

	// Capture bounded body bytes only when assertions or body extractions require them;
	// otherwise stream directly through shrink.Analyze.
	needBodyBuf := (step.Assert != nil && (len(step.Assert.JSON) > 0 || len(step.Assert.Contains) > 0 || len(step.Assert.NotContains) > 0))
	for _, ex := range step.Extract {
		if ex.Path != "" || (ex.Regex != "" && ex.Header == "") {
			needBodyBuf = true
			break
		}
	}

	var (
		captured          []byte
		capturedTruncated bool
		analysis          *shrink.Analysis
	)
	res, err := client.Do(ctx, req, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
		if needBodyBuf {
			var buf bytes.Buffer
			lb := &limitedBuf{w: &buf, max: 4 * 1024 * 1024}
			tee := io.TeeReader(body, lb)
			a, aErr := shrink.Analyze(meta, tee, shrink.Options{MaxTokens: 400})
			analysis = a
			captured = buf.Bytes()
			capturedTruncated = lb.truncated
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
		stepRes.Error = redactor.RedactString(err.Error())
		stepRes.Passed = false
		return stepRes
	}

	stepRes.StatusCode = res.Meta.StatusCode
	stepRes.DurationMs = res.Meta.Timings.TotalMs
	stepRes.Ref = res.Meta.ID
	stepRes.Analysis = analysis
	stepRes.Meta = res.Meta

	// Extract values for downstream chaining (never printed!).
	registeredNewSecret := false
	var extractFailures []assert.Failure
	exKeys := make([]string, 0, len(step.Extract))
	for k := range step.Extract {
		exKeys = append(exKeys, k)
	}
	sort.Strings(exKeys)
	for _, varName := range exKeys {
		ex := step.Extract[varName]
		var (
			extracted string
			rawVal    any
			extractOK bool
		)
		if ex.Header != "" {
			var vals []string
			if rawRespHeaders != nil {
				vals = rawRespHeaders.Values(ex.Header)
			} else {
				vals = res.Meta.Headers.Values(ex.Header)
			}
			if len(vals) > 0 {
				if strings.EqualFold(ex.Header, "set-cookie") {
					extracted = strings.Join(vals, "; ")
				} else {
					extracted = vals[0]
				}
				extractOK = true
			}
			if extractOK && ex.Regex != "" {
				if re, rErr := regexp.Compile(ex.Regex); rErr == nil {
					if m := re.FindStringSubmatch(extracted); len(m) >= 2 {
						extracted = m[1]
					} else if len(m) == 1 {
						extracted = m[0]
					} else {
						extracted = ""
						extractOK = false
					}
				}
			}
		} else if ex.Path != "" && len(captured) > 0 {
			val, pErr := shrink.Pick(bytes.NewReader(captured), ex.Path)
			if pErr == nil && val != nil {
				rawVal = val
				extracted = fmt.Sprint(val)
				extractOK = true
			}
		} else if ex.Regex != "" && len(captured) > 0 {
			if re, rErr := regexp.Compile(ex.Regex); rErr == nil {
				if m := re.FindStringSubmatch(string(captured)); len(m) >= 2 {
					extracted = m[1]
					extractOK = true
				} else if len(m) == 1 {
					extracted = m[0]
					extractOK = true
				}
			}
		}
		if extractOK && extracted != "" {
			vars[varName] = extracted
			if typedVars != nil && rawVal != nil {
				typedVars[varName] = rawVal
			}
			if ex.Secret || security.IsSensitiveKey(varName) || (ex.Header != "" && security.IsSensitiveHeader(ex.Header)) {
				if redactor != nil {
					if ex.Header != "" {
						redactor.RegisterHeaderSecrets(ex.Header, extracted)
					}
					redactor.Register(varName, extracted)
				}
				registeredNewSecret = true
			}
		} else if ex.Strict {
			src := ex.Path
			if src == "" {
				src = ex.Header
			}
			if src == "" {
				src = ex.Regex
			}
			extractFailures = append(extractFailures, assert.Failure{
				Check:    "extract." + varName,
				Expected: "match " + src,
				Actual:   "not found",
			})
		}
	}

	// Scrub newly extracted secrets from the cached body on disk & in-memory analysis so plaintext tokens never linger!
	if registeredNewSecret && redactor != nil {
		if st != nil && res.Meta.ID != "" {
			_ = st.ReRedactBody(res.Meta.ID, redactor)
		}
		if analysis != nil {
			analysis.Sample = redactor.RedactString(analysis.Sample)
			analysis.Text = redactor.RedactString(analysis.Text)
			analysis.Picked = redactor.RedactString(analysis.Picked)
			analysis.ErrorHint = redactor.RedactString(analysis.ErrorHint)
		}
	}

	// Evaluate assertions.
	if step.Assert != nil {
		spec := interpolateAssert(*step.Assert, vars, typedVars)
		stepRes.Failures = append(extractFailures, assert.Evaluate(spec, res.Meta, captured)...)
		if capturedTruncated && (len(stepRes.Failures) > 0 || len(spec.NotContains) > 0) {
			stepRes.Failures = append(stepRes.Failures, assert.Failure{
				Check:    "body_capture",
				Expected: "<=4MB",
				Actual:   "truncated at 4MB cap",
			})
		}
		if redactor != nil {
			for i := range stepRes.Failures {
				stepRes.Failures[i].Expected = redactor.RedactString(stepRes.Failures[i].Expected)
				stepRes.Failures[i].Actual = redactor.RedactString(stepRes.Failures[i].Actual)
			}
		}
		stepRes.Passed = len(stepRes.Failures) == 0
	} else {
		stepRes.Failures = extractFailures
		if res.Meta.StatusCode >= 400 {
			stepRes.Failures = append(stepRes.Failures, assert.Failure{
				Check:    "status",
				Expected: "<400",
				Actual:   fmt.Sprintf("%d", res.Meta.StatusCode),
			})
		}
		stepRes.Passed = len(stepRes.Failures) == 0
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
	case map[any]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[fmt.Sprint(k)] = interpolateAny(val, vars)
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

func interpolateAssert(spec assert.Spec, vars map[string]string, typedVars map[string]any) assert.Spec {
	if len(spec.Headers) > 0 {
		h := make(map[string]string, len(spec.Headers))
		for k, v := range spec.Headers {
			h[k] = Interpolate(v, vars)
		}
		spec.Headers = h
	}
	if len(spec.Contains) > 0 {
		c := make([]string, len(spec.Contains))
		for i, s := range spec.Contains {
			c[i] = Interpolate(s, vars)
		}
		spec.Contains = c
	}
	if len(spec.NotContains) > 0 {
		nc := make([]string, len(spec.NotContains))
		for i, s := range spec.NotContains {
			nc[i] = Interpolate(s, vars)
		}
		spec.NotContains = nc
	}
	resolveTypedVal := func(v any) any {
		s, ok := v.(string)
		if !ok {
			return v
		}
		trim := strings.TrimSpace(s)
		if typedVars != nil && strings.HasPrefix(trim, "{{") && strings.HasSuffix(trim, "}}") && strings.Count(trim, "{{") == 1 {
			key := strings.TrimSpace(trim[2 : len(trim)-2])
			if tv, exists := typedVars[key]; exists {
				return tv
			}
		}
		return Interpolate(s, vars)
	}
	if len(spec.JSON) > 0 {
		jc := make([]assert.JSONCheck, len(spec.JSON))
		copy(jc, spec.JSON)
		for i := range jc {
			jc[i].Path = Interpolate(jc[i].Path, vars)
			if jc[i].Equals != nil {
				jc[i].Equals = resolveTypedVal(jc[i].Equals)
			}
			if jc[i].NotEquals != nil {
				jc[i].NotEquals = resolveTypedVal(jc[i].NotEquals)
			}
			jc[i].Contains = Interpolate(jc[i].Contains, vars)
			jc[i].NotContains = Interpolate(jc[i].NotContains, vars)
		}
		spec.JSON = jc
	}
	return spec
}

type limitedBuf struct {
	w         *bytes.Buffer
	max       int
	truncated bool
}

func (l *limitedBuf) Write(p []byte) (int, error) {
	rem := l.max - l.w.Len()
	if rem > 0 {
		if len(p) > rem {
			l.w.Write(p[:rem])
			l.truncated = true
		} else {
			l.w.Write(p)
		}
	} else if len(p) > 0 {
		l.truncated = true
	}
	return len(p), nil
}
