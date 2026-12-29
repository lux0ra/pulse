package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/collection"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/load"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/snapshot"
	"github.com/lux0ra/pulse/internal/spec"
	"github.com/lux0ra/pulse/internal/store"
)

const maxMCPMessageBytes = 32 * 1024 * 1024 // 32 MiB soft cap per JSON-RPC message

// Server is a lightweight, zero-dependency MCP stdio server exposing Pulse directly to AI agents.
// It reuses one pooled HTTP client and cache across the entire session for sub-millisecond dispatch.
type envCacheEntry struct {
	cwd       string
	allowOS   bool
	envMTime  int64
	locMTime  int64
	vars      map[string]string
	secrets   [][2]string
}

type Server struct {
	version    string
	client     *httpclient.Client
	store      *store.Store
	allowOSEnv bool
	envMu      sync.Mutex
	envCache   *envCacheEntry
}

// NewServer constructs an MCP server instance.
func NewServer(version string, st *store.Store) *Server {
	return &Server{
		version: version,
		client:  httpclient.NewClient(),
		store:   st,
	}
}

// SetAllowOSEnv toggles whether MCP pulse_request may interpolate host os.Environ() variables
// in addition to project .env files. Default is false for prompt-injection defense.
func (s *Server) SetAllowOSEnv(allow bool) {
	s.allowOSEnv = allow
}

type rpcID struct {
	present bool
	raw     json.RawMessage
}

func (id *rpcID) UnmarshalJSON(b []byte) error {
	id.present = true
	id.raw = append(json.RawMessage(nil), b...)
	return nil
}

func (id rpcID) MarshalJSON() ([]byte, error) {
	if !id.present || len(id.raw) == 0 {
		return []byte("null"), nil
	}
	return id.raw, nil
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      rpcID           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      rpcID     `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

var nullRPCID = rpcID{present: true, raw: json.RawMessage("null")}

// ServeStdio reads newline-delimited JSON-RPC 2.0 messages from r and writes responses to w.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	br := bufio.NewReaderSize(r, 64*1024)
	enc := json.NewEncoder(w)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rawLine, tooLong, err := readLineSoftCap(br, maxMCPMessageBytes)
		if err != nil && errors.Is(err, io.EOF) && len(rawLine) == 0 {
			return nil
		}
		if tooLong {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      nullRPCID,
				Error:   &rpcError{Code: -32700, Message: "message exceeds 32 MiB limit"},
			})
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			continue
		}
		line := bytes.TrimSpace(rawLine)
		if len(line) > 0 {
			var req rpcRequest
			if uErr := json.Unmarshal(line, &req); uErr != nil {
				_ = enc.Encode(rpcResponse{
					JSONRPC: "2.0",
					ID:      nullRPCID,
					Error:   &rpcError{Code: -32700, Message: "parse error: " + uErr.Error()},
				})
			} else if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
				respID := req.ID
				if !respID.present {
					respID = nullRPCID
				}
				_ = enc.Encode(rpcResponse{
					JSONRPC: "2.0",
					ID:      respID,
					Error:   &rpcError{Code: -32600, Message: "invalid request: jsonrpc \"2.0\" and non-empty method required"},
				})
			} else if !req.ID.present {
				// JSON-RPC 2.0 notification (no "id" field): never send a response and don't trigger side-effecting tool calls.
			} else {
				resp := s.handle(ctx, req)
				if eErr := enc.Encode(resp); eErr != nil {
					return eErr
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func readLineSoftCap(br *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var line []byte
	tooLong := false
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 && !tooLong {
			if len(line)+len(frag) > maxBytes {
				tooLong = true
				line = nil
			} else {
				line = append(line, frag...)
			}
		}
		if err == nil {
			return line, tooLong, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return line, tooLong, err
	}
}

func (s *Server) handle(ctx context.Context, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "pulse", "version": s.version},
			},
		}
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": toolDefinitions()}}
	case "tools/call":
		return s.handleToolCall(ctx, req)
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func (s *Server) handleToolCall(ctx context.Context, req rpcRequest) rpcResponse {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32602, Message: "invalid params: " + err.Error()},
		}
	}
	// Per MCP spec, "arguments" is optional when a tool has no required params.
	args := bytes.TrimSpace(params.Arguments)
	if len(args) == 0 || bytes.Equal(args, []byte("null")) {
		args = json.RawMessage("{}")
	}

	text, isErr := s.dispatchTool(ctx, params.Name, args)
	return rpcResponse{
		JSONRPC: "2.0",
		ID:      req.ID,
		Result: map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isErr,
		},
	}
}

type flexibleStringMap map[string]string

// UnmarshalJSON accepts either a JSON object (with string or scalar values) or a JSON-encoded
// object string (common LLM tool-call quirk) and normalizes keys.
func (m *flexibleStringMap) UnmarshalJSON(data []byte) error {
	trim := bytes.TrimSpace(data)
	if len(trim) == 0 || bytes.Equal(trim, []byte("null")) {
		return nil
	}
	// Handle stringified JSON object: "{\"User-Agent\":\"...\"}"
	if trim[0] == '"' {
		var s string
		if err := json.Unmarshal(trim, &s); err != nil {
			return err
		}
		trim = bytes.TrimSpace([]byte(s))
		if len(trim) == 0 {
			return nil
		}
	}
	var raw map[string]any
	if err := json.Unmarshal(trim, &raw); err != nil {
		return err
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		if v == nil {
			continue
		}
		if sv, ok := v.(string); ok {
			out[k] = sv
		} else {
			out[k] = fmt.Sprint(v)
		}
	}
	*m = out
	return nil
}

// cleanHeaderKey strips accidental whitespace, surrounding quotes (e.g. "\"User-Agent\""), and trailing ':'.
func cleanHeaderKey(k string) string {
	k = strings.TrimSpace(k)
	for len(k) >= 2 && ((k[0] == '"' && k[len(k)-1] == '"') || (k[0] == '\'' && k[len(k)-1] == '\'')) {
		k = strings.TrimSpace(k[1 : len(k)-1])
	}
	k = strings.TrimRight(k, ":")
	return strings.TrimSpace(k)
}

func (s *Server) dispatchTool(ctx context.Context, name string, rawArgs json.RawMessage) (string, bool) {
	switch name {
	case "pulse_request":
		var a struct {
			Method          string            `json:"method"`
			URL             string            `json:"url"`
			Headers         flexibleStringMap `json:"headers"`
			Body            string            `json:"body"`
			Form            flexibleStringMap `json:"form"`
			Pick            string            `json:"pick"`
			Schema          bool              `json:"schema"`
			DOM             bool              `json:"dom"`
			Trace           bool              `json:"trace"`
			HeadersMode     string            `json:"headers_mode"`
			OutputFile      string            `json:"output_file"`
			FollowRedirects *bool             `json:"follow_redirects"`
			Retries         int               `json:"retries"`
			Insecure        bool              `json:"insecure"`
			MaxTokens       int               `json:"max_tokens"`
			DiffRef         string            `json:"diff_ref"`
			Paginate        bool              `json:"paginate"`
			MaxPages        int               `json:"max_pages"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
		if strings.TrimSpace(a.URL) == "" {
			return "invalid arguments: url is required", true
		}
		if a.MaxTokens <= 0 {
			a.MaxTokens = 400
		}
		follow := true
		if a.FollowRedirects != nil {
			follow = *a.FollowRedirects
		}
		red := security.NewRedactor()
		vars := s.loadEnvCached(red)
		safeOutFile := ""
		if strings.TrimSpace(a.OutputFile) != "" {
			validated, vErr := validateMCPOutputPath(a.OutputFile)
			if vErr != nil {
				return "output_file blocked by MCP sandbox: " + vErr.Error(), true
			}
			if mkErr := os.MkdirAll(filepath.Dir(validated), 0o755); mkErr != nil {
				return "output_file mkdir failed: " + mkErr.Error(), true
			}
			safeOutFile = validated
		}
		hdrs := make(http.Header)
		for rawK, v := range a.Headers {
			k := cleanHeaderKey(rawK)
			if k == "" {
				continue
			}
			exp := collection.Interpolate(v, vars)
			hdrs.Set(k, exp)
			if security.IsSensitiveHeader(k) {
				red.RegisterHeaderSecrets(k, exp)
			}
		}
		var formFields []httpclient.FormField
		for k, v := range a.Form {
			formFields = append(formFields, httpclient.FormField{Key: k, Value: collection.Interpolate(v, vars)})
		}
		req := httpclient.Request{
			Method:          a.Method,
			URL:             collection.Interpolate(a.URL, vars),
			Headers:         hdrs,
			FormFields:      formFields,
			FollowRedirects: follow,
			Retries:         a.Retries,
			Insecure:        a.Insecure,
			OutputFile:      safeOutFile,
		}
		if a.Body != "" {
			exp := collection.Interpolate(a.Body, vars)
			req.Body = strings.NewReader(exp)
			if hdrs.Get("Content-Type") == "" && (strings.HasPrefix(strings.TrimSpace(exp), "{") || strings.HasPrefix(strings.TrimSpace(exp), "[")) {
				hdrs.Set("Content-Type", "application/json")
			}
		}

		if a.Paginate {
			pr, err := s.client.DoPaginated(ctx, req, a.MaxPages, s.store, red)
			if err != nil {
				return security.StripANSI(red.RedactString(err.Error())), true
			}
			return red.RedactString(httpclient.FormatPaginated(pr, a.Pick, a.MaxTokens)), false
		}

		var prevID string
		if a.DiffRef != "" && s.store != nil {
			if pm, err := s.store.Resolve(a.DiffRef); err == nil {
				prevID = pm.ID
			}
		}

		var analysis *shrink.Analysis
		res, err := s.client.Do(ctx, req, s.store, red, func(meta store.EntryMeta, body io.Reader) error {
			an, anErr := shrink.Analyze(meta, body, shrink.Options{
				MaxTokens:  a.MaxTokens,
				HeaderMode: shrink.HeaderMode(strings.ToLower(a.HeadersMode)),
				SchemaOnly: a.Schema,
				DOM:        a.DOM,
				Pick:       a.Pick,
			})
			analysis = an
			return anErr
		})
		if err != nil {
			return security.StripANSI(red.RedactString(err.Error())), true
		}

		if prevID != "" && s.store != nil && res.Cached {
			fA, mA, eA := s.store.OpenBody(prevID)
			if eA == nil {
				defer fA.Close()
			}
			fB, mB, eB := s.store.OpenBody(res.Meta.ID)
			if eB == nil {
				defer fB.Close()
			}
			if eA == nil && eB == nil {
				if d, err := shrink.Diff(mA, fA, mB, fB); err == nil {
					out := shrink.FormatDiff(d)
					out, _ = shrink.TruncateToTokens(out, a.MaxTokens, "\n...[truncated]")
					return security.WrapUntrusted(red.RedactString(out), security.NewNonce()), false
				}
			}
		}

		if !a.Schema && a.Pick == "" && analysis != nil && analysis.Schema != "" && !agent.OmitRedundantSchema(res.Meta, analysis) && s.store != nil {
			epKey := snapshot.KeyFromRequest(res.Meta.Method, res.Meta.URL)
			if same, hashID := s.store.CheckSchemaSeen(epKey, analysis.Schema); same {
				analysis.Schema = "unchanged (" + hashID + ", schema=true to expand)"
			}
		}

		out := agent.FormatResponse(res.Meta, analysis, agent.FormatOptions{
			MaxTokens: a.MaxTokens,
			Trace:     a.Trace,
		})
		if safeOutFile != "" {
			out += fmt.Sprintf("\nsaved: %s (%d bytes)", a.OutputFile, res.Meta.BodySize)
		}
		out = red.RedactString(out)
		if s.store != nil {
			rawTok := (res.Meta.BodySize + 300) * 10 / 34
			s.store.RecordSavings(rawTok, int64(shrink.EstimateTokens(out)))
		}
		return out, false

	case "pulse_inspect":
		var a struct {
			Ref       string `json:"ref"`
			Pick      string `json:"pick"`
			Grep      string `json:"grep"`
			Schema    bool   `json:"schema"`
			DOM       bool   `json:"dom"`
			Trace     bool   `json:"trace"`
			Headers   string `json:"headers"`
			Raw       bool   `json:"raw"`
			MaxTokens int    `json:"max_tokens"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
		if a.Ref == "" {
			a.Ref = "@last"
		}
		if a.MaxTokens <= 0 {
			a.MaxTokens = 500
		}
		if s.store == nil {
			return "cache unavailable", true
		}
		f, meta, err := s.store.OpenBody(a.Ref)
		if err != nil {
			return err.Error(), true
		}
		defer f.Close()
		if a.Grep != "" {
			matches, total := shrink.GrepStream(f, a.Grep, 30)
			body := strings.Join(matches, "\n")
			if total > len(matches) {
				body += fmt.Sprintf("\n...(+%d more)", total-len(matches))
			}
			body, _ = shrink.TruncateToTokens(body, a.MaxTokens, "\n...[truncated]")
			return fmt.Sprintf("grep %q in %s (%d matches)\n%s", a.Grep, meta.ID, total, security.WrapUntrusted(body, security.NewNonce())), false
		}
		an, err := shrink.Analyze(meta, f, shrink.Options{
			MaxTokens:  a.MaxTokens,
			HeaderMode: shrink.HeaderMode(a.Headers),
			SchemaOnly: a.Schema,
			DOM:        a.DOM,
			Pick:       a.Pick,
			Raw:        a.Raw,
		})
		if err != nil {
			return err.Error(), true
		}
		return agent.FormatResponse(meta, an, agent.FormatOptions{
			MaxTokens: a.MaxTokens,
			Trace:     a.Trace,
		}), false

	case "pulse_diff":
		var a struct {
			RefA      string `json:"ref_a"`
			RefB      string `json:"ref_b"`
			MaxTokens int    `json:"max_tokens"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
		if s.store == nil {
			return "cache unavailable", true
		}
		if a.RefA == "" {
			a.RefA = "@prev"
		}
		if a.RefB == "" {
			a.RefB = "@last"
		}
		if a.MaxTokens <= 0 {
			a.MaxTokens = 400
		}
		fA, mA, err := s.store.OpenBody(a.RefA)
		if err != nil {
			return err.Error(), true
		}
		defer fA.Close()
		fB, mB, err := s.store.OpenBody(a.RefB)
		if err != nil {
			return err.Error(), true
		}
		defer fB.Close()
		d, err := shrink.Diff(mA, fA, mB, fB)
		if err != nil {
			return err.Error(), true
		}
		out := shrink.FormatDiff(d)
		out, _ = shrink.TruncateToTokens(out, a.MaxTokens, "\n...[truncated]")
		return security.WrapUntrusted(out, security.NewNonce()), false

	case "pulse_run":
		var a struct {
			File     string `json:"file"`
			Env      string `json:"env"`
			Only     string `json:"only"`
			FailFast bool   `json:"fail_fast"`
			Verbose  bool   `json:"verbose"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
		if a.File == "" {
			files := collection.Discover(".")
			if len(files) == 0 {
				return "no pulse.yaml collection found", true
			}
			a.File = files[0]
		}
		col, err := collection.Load(a.File)
		if err != nil {
			return err.Error(), true
		}
		rep, err := collection.Run(ctx, col, s.client, s.store, collection.RunOptions{
			Env:      a.Env,
			Only:     a.Only,
			FailFast: a.FailFast,
		})
		if err != nil {
			return err.Error(), true
		}
		out := agent.FormatRunReport(rep, a.Verbose, agent.FormatOptions{MaxTokens: 600})
		return out, rep.Failed > 0

	case "pulse_history":
		var a struct {
			Limit int `json:"limit"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
		if s.store == nil {
			return "cache unavailable", true
		}
		if a.Limit <= 0 {
			a.Limit = 10
		}
		list, err := s.store.List(a.Limit)
		if err != nil {
			return err.Error(), true
		}
		return agent.FormatHistory(list, false), false

	case "pulse_spec":
		var a struct {
			Source    string `json:"source"`
			Grep      string `json:"grep"`
			Endpoint  string `json:"endpoint"`
			MaxTokens int    `json:"max_tokens"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
		if strings.TrimSpace(a.Source) == "" {
			return "invalid arguments: source is required", true
		}
		if a.MaxTokens <= 0 {
			a.MaxTokens = 600
		}
		doc, err := spec.Load(ctx, a.Source)
		if err != nil {
			return security.StripANSI(err.Error()), true
		}
		eps := doc.Filter(a.Grep, a.Endpoint)
		out := doc.FormatCompact(eps, a.Endpoint != "" || a.Grep != "")
		out, _ = shrink.TruncateToTokens(out, a.MaxTokens, "\n...[truncated, narrow with grep/endpoint]")
		return security.WrapUntrusted(out, security.NewNonce()), false

	case "pulse_load":
		var a struct {
			URL         string `json:"url"`
			Method      string `json:"method"`
			Requests    int    `json:"requests"`
			Concurrency int    `json:"concurrency"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
		if strings.TrimSpace(a.URL) == "" {
			return "invalid arguments: url is required", true
		}
		if a.Requests > 10000 {
			a.Requests = 10000
		}
		if a.Concurrency > 100 {
			a.Concurrency = 100
		}
		rep, err := load.Run(ctx, load.Options{
			Method:      a.Method,
			URL:         a.URL,
			Requests:    a.Requests,
			Concurrency: a.Concurrency,
		})
		if err != nil {
			return security.StripANSI(err.Error()), true
		}
		return rep.FormatOneLine(), rep.Errors > 0

	case "pulse_batch":
		var a struct {
			Requests []struct {
				Method string `json:"method"`
				URL    string `json:"url"`
			} `json:"requests"`
		}
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
		if len(a.Requests) == 0 {
			return "requests array is empty", true
		}
		red := security.NewRedactor()
		vars := s.loadEnvCached(red)
		lines := make([]string, len(a.Requests))
		var failCnt atomic.Int64
		sem := make(chan struct{}, 16)
		var wg sync.WaitGroup
		for i, r := range a.Requests {
			wg.Add(1)
			go func(idx int, method, rawU string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if method == "" {
					method = http.MethodGet
				}
				u := collection.Interpolate(rawU, vars)
				var an *shrink.Analysis
				res, err := s.client.Do(ctx, httpclient.Request{
					Method:          method,
					URL:             u,
					FollowRedirects: true,
				}, s.store, red, func(meta store.EntryMeta, body io.Reader) error {
					x, xErr := shrink.Analyze(meta, body, shrink.Options{MaxTokens: 120})
					an = x
					return xErr
				})
				if err != nil {
					failCnt.Add(1)
					lines[idx] = security.StripANSI(fmt.Sprintf("ERR  %-6s %s  %s", method, red.RedactURL(u), red.RedactString(err.Error())))
					return
				}
				hint := ""
				if an != nil && an.Schema != "" {
					hint = an.Schema
					if len(hint) > 70 {
						hint = shrink.SafeUTF8Slice(hint, 67) + "..."
					}
				}
				lines[idx] = security.StripANSI(fmt.Sprintf("%-3d %4dms ref:%-14s %-6s %s %s", res.Meta.StatusCode, res.Meta.Timings.TotalMs, res.Meta.ID, method, res.Meta.URL, hint))
			}(i, r.Method, r.URL)
		}
		wg.Wait()
		allFailed := int(failCnt.Load()) == len(a.Requests)
		return red.RedactString(strings.Join(lines, "\n")), allFailed

	default:
		return "unknown tool: " + name, true
	}
}

func toolDefinitions() []map[string]any {
	return []map[string]any{
		{
			"name":        "pulse_request",
			"description": "Send a token-efficient HTTP request. Automatically folds JSON arrays, strips HTML noise, redacts secrets, caches full body under ref:r_xxxxxx, and isolates untrusted body content.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"url"},
				"properties": map[string]any{
					"method":           map[string]any{"type": "string", "description": "HTTP method (GET, POST, PUT, PATCH, DELETE, HEAD)"},
					"url":              map[string]any{"type": "string", "description": "Target URL (supports {{ENV_VAR}})"},
					"headers":          map[string]any{"type": "object", "description": "Request headers map"},
					"body":             map[string]any{"type": "string", "description": "Request body"},
					"form":             map[string]any{"type": "object", "description": "Multipart form fields (prefix value with '@' to upload file)"},
					"pick":             map[string]any{"type": "string", "description": "JSON path selector (e.g. .items[0:3].{id,name})"},
					"schema":           map[string]any{"type": "boolean", "description": "Return JSON schema only"},
					"dom":              map[string]any{"type": "boolean", "description": "HTML compact DOM skeleton (#id, .class, href, data-*, folded cards)"},
					"trace":            map[string]any{"type": "boolean", "description": "Include proto, IP, TLS cert, redirect hops, and phase timings"},
					"headers_mode":     map[string]any{"type": "string", "description": "Response headers: signal (default) | all | none"},
					"output_file":      map[string]any{"type": "string", "description": "Stream raw response body directly to file path"},
					"follow_redirects": map[string]any{"type": "boolean", "description": "Follow HTTP redirects (default true)"},
					"retries":          map[string]any{"type": "integer", "description": "Retry count on 429/5xx/network errors"},
					"insecure":         map[string]any{"type": "boolean", "description": "Skip TLS verification"},
					"max_tokens":       map[string]any{"type": "integer", "description": "Hard output token cap (default 400)"},
					"diff_ref":         map[string]any{"type": "string", "description": "Semantic diff against cached ref (e.g. @last)"},
					"paginate":         map[string]any{"type": "boolean", "description": "Follow Link rel=next or next_cursor"},
					"max_pages":        map[string]any{"type": "integer", "description": "Max pages when paginate=true (default 5)"},
				},
			},
		},
		{
			"name":        "pulse_inspect",
			"description": "Inspect a cached HTTP response offline (0ms network time) using --pick, --schema, --grep, or --raw.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ref":        map[string]any{"type": "string", "description": "Cache handle (@last, @prev, r_xxxxxx)"},
					"pick":       map[string]any{"type": "string", "description": "JSON path projection (e.g. .users[0:3].{id,email})"},
					"grep":       map[string]any{"type": "string", "description": "Case-insensitive streaming substring search"},
					"schema":     map[string]any{"type": "boolean", "description": "Show inferred JSON schema only"},
					"dom":        map[string]any{"type": "boolean", "description": "HTML compact DOM skeleton"},
					"trace":      map[string]any{"type": "boolean", "description": "Show proto, IP, TLS cert, redirects, and phase timings"},
					"headers":    map[string]any{"type": "string", "description": "signal | all | none"},
					"raw":        map[string]any{"type": "boolean", "description": "Show raw body snippet (budget-capped)"},
					"max_tokens": map[string]any{"type": "integer", "description": "Hard token budget (default 500)"},
				},
			},
		},
		{
			"name":        "pulse_diff",
			"description": "Compute semantic JSON & metadata diff between two cached responses.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ref_a":      map[string]any{"type": "string", "description": "Baseline ref (default @prev)"},
					"ref_b":      map[string]any{"type": "string", "description": "New ref (default @last)"},
					"max_tokens": map[string]any{"type": "integer", "description": "Max output tokens"},
				},
			},
		},
		{
			"name":        "pulse_run",
			"description": "Run a YAML API test collection (.pulse.yaml). Returns 1 line on PASS and details only on FAIL.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"file":      map[string]any{"type": "string", "description": "Path to .pulse.yaml collection"},
					"env":       map[string]any{"type": "string", "description": "Environment name"},
					"only":      map[string]any{"type": "string", "description": "Run only this step name"},
					"fail_fast": map[string]any{"type": "boolean", "description": "Stop on first failure"},
					"verbose":   map[string]any{"type": "boolean", "description": "List passing steps too"},
				},
			},
		},
		{
			"name":        "pulse_history",
			"description": "List recent cached HTTP responses with ref handles.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"limit": map[string]any{"type": "integer", "description": "Max entries (default 10)"},
				},
			},
		},
		{
			"name":        "pulse_spec",
			"description": "Read an OpenAPI/Swagger JSON or YAML spec (file or URL) as an ultra-compact endpoint & schema map.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"source"},
				"properties": map[string]any{
					"source":     map[string]any{"type": "string", "description": "Local path or URL to OpenAPI/Swagger spec"},
					"grep":       map[string]any{"type": "string", "description": "Filter endpoints by keyword"},
					"endpoint":   map[string]any{"type": "string", "description": "Exact endpoint filter (e.g. 'POST /users')"},
					"max_tokens": map[string]any{"type": "integer", "description": "Max output tokens (default 600)"},
				},
			},
		},
		{
			"name":        "pulse_load",
			"description": "Run a lightweight concurrent HTTP load test and return a 1-line p50/p95/p99/RPS report.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"url"},
				"properties": map[string]any{
					"url":         map[string]any{"type": "string", "description": "Target URL"},
					"method":      map[string]any{"type": "string", "description": "HTTP method (default GET)"},
					"requests":    map[string]any{"type": "integer", "description": "Total requests (default 50, max 10000)"},
					"concurrency": map[string]any{"type": "integer", "description": "Parallel workers (default 5, max 100)"},
				},
			},
		},
		{
			"name":        "pulse_batch",
			"description": "Execute multiple HTTP requests in parallel in a single tool call and return 1 compact line per URL.",
			"inputSchema": map[string]any{
				"type":     "object",
				"required": []string{"requests"},
				"properties": map[string]any{
					"requests": map[string]any{
						"type":        "array",
						"description": "List of {method, url} objects",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"method": map[string]any{"type": "string"},
								"url":    map[string]any{"type": "string"},
							},
						},
					},
				},
			},
		},
	}
}

var blockedMCPPathSegments = map[string]bool{
	".git":      true,
	".ssh":      true,
	".gnupg":    true,
	".aws":      true,
	".claude":   true,
	".cursor":   true,
	".codex":    true,
	".gemini":   true,
	".config":   true,
	".env":      true,
	".env.local": true,
	".bashrc":   true,
	".zshrc":    true,
	".profile":  true,
	".zprofile": true,
	".bash_profile": true,
}

// validateMCPOutputPath restricts MCP output_file writes to non-hidden/non-sensitive paths
// strictly inside the current working directory (preventing prompt-injection file overwrites).
func validateMCPOutputPath(rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", errors.New("empty path")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve working dir: %w", err)
	}
	realCwd := cwd
	if eval, err := filepath.EvalSymlinks(cwd); err == nil && eval != "" {
		realCwd = eval
	}
	absTarget := p
	if !filepath.IsAbs(absTarget) {
		absTarget = filepath.Join(realCwd, p)
	}
	absTarget = filepath.Clean(absTarget)

	// Resolve symlinks on the deepest existing ancestor to block symlink escapes.
	resolvedTarget, err := resolveDeepestAncestor(absTarget)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(realCwd, resolvedTarget)
	if err != nil {
		return "", errors.New("path must be inside working directory")
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q escapes working directory", rawPath)
	}
	// Block writes to sensitive dotfiles/directories (.git, .env, .ssh, .zshrc, etc.).
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		low := strings.ToLower(seg)
		if blockedMCPPathSegments[low] || strings.HasPrefix(low, ".env.") {
			return "", fmt.Errorf("writing to sensitive path segment %q is disallowed", seg)
		}
	}
	return resolvedTarget, nil
}

func (s *Server) loadEnvCached(red *security.Redactor) map[string]string {
	cwd, _ := os.Getwd()
	envMT := fileModUnixNano(".env")
	locMT := fileModUnixNano(".env.local")

	s.envMu.Lock()
	defer s.envMu.Unlock()

	if !s.allowOSEnv && s.envCache != nil &&
		s.envCache.cwd == cwd &&
		s.envCache.allowOS == s.allowOSEnv &&
		s.envCache.envMTime == envMT &&
		s.envCache.locMTime == locMT {
		for _, kv := range s.envCache.secrets {
			red.Register(kv[0], kv[1])
		}
		return s.envCache.vars
	}

	var vars map[string]string
	if s.allowOSEnv {
		vars = security.LoadEnv(".", "", red)
		return vars
	}
	vars = security.LoadProjectEnv(".", "", red)
	var secrets [][2]string
	for k, v := range vars {
		if security.IsSensitiveKey(k) && len(v) >= 6 {
			secrets = append(secrets, [2]string{k, v})
		}
	}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && security.IsSensitiveKey(k) && len(v) >= 6 {
			secrets = append(secrets, [2]string{k, v})
		}
	}
	s.envCache = &envCacheEntry{
		cwd:      cwd,
		allowOS:  false,
		envMTime: envMT,
		locMTime: locMT,
		vars:     vars,
		secrets:  secrets,
	}
	return vars
}

func fileModUnixNano(path string) int64 {
	if st, err := os.Stat(path); err == nil {
		return st.ModTime().UnixNano()
	}
	return 0
}

func resolveDeepestAncestor(p string) (string, error) {
	cur := p
	var tail []string
	for {
		if eval, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				eval = filepath.Join(eval, tail[i])
			}
			return filepath.Clean(eval), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
