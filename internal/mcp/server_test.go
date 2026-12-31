package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/store"
)

func TestMCPStdioInitializeListAndRequestTool(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"total":2,"items":[{"id":1,"name":"Alpha"},{"id":2,"name":"Beta"}]}`))
	}))
	defer api.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer("0.2.0-test", st)

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"pulse_request","arguments":{"method":"GET","url":"` + api.URL + `","max_tokens":300}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"pulse_inspect","arguments":{"ref":"@last","pick":".items[*].name"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 RPC responses (notification produces none), got %d:\n%s", len(lines), out.String())
	}

	var listResp map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &listResp); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lines[1], "pulse_request") || !strings.Contains(lines[1], "pulse_spec") {
		t.Fatalf("tools/list missing expected tools: %s", lines[1])
	}
	if !strings.Contains(lines[2], "untrusted-body:") {
		t.Fatalf("pulse_request response missing untrusted isolation: %s", lines[2])
	}
	if !strings.Contains(lines[3], "Alpha") || !strings.Contains(lines[3], "Beta") {
		t.Fatalf("pulse_inspect offline pick failed: %s", lines[3])
	}
}

func TestMCPRequestTraceHeadersOutputAndMultipart(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Debug-Header", "visible-in-all")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/upload" {
			_ = r.ParseMultipartForm(1024 * 1024)
			_, _ = w.Write([]byte(`{"note":"` + r.FormValue("note") + `"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer api.Close()

	dir := t.TempDir()
	t.Chdir(dir)
	st, err := store.Open(filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer("1.0.1-test", st)
	outFile := "resp.json"

	// Test trace + headers_mode=all + output_file
	args1, _ := json.Marshal(map[string]any{
		"method":       "GET",
		"url":          api.URL + "/check",
		"trace":        true,
		"headers_mode": "all",
		"output_file":  outFile,
	})
	txt1, isErr := srv.dispatchTool(context.Background(), "pulse_request", args1)
	if isErr {
		t.Fatalf("pulse_request failed: %s", txt1)
	}
	for _, want := range []string{"trace: HTTP/", "x-debug-header=visible-in-all", "saved: " + outFile} {
		if !strings.Contains(txt1, want) {
			t.Fatalf("expected %q in output:\n%s", want, txt1)
		}
	}

	// Test multipart form field via MCP
	args2, _ := json.Marshal(map[string]any{
		"method": "POST",
		"url":    api.URL + "/upload",
		"form":   map[string]string{"note": "hello-mcp"},
	})
	txt2, isErr := srv.dispatchTool(context.Background(), "pulse_request", args2)
	if isErr || !strings.Contains(txt2, "hello-mcp") {
		t.Fatalf("multipart via MCP failed (isErr=%v):\n%s", isErr, txt2)
	}
}

func TestAuditMCPNilStoreAndOptionalArgumentsAndJSONRPC(t *testing.T) {
	// 1. nil store must never panic on pulse_diff or pulse_history.
	srv := NewServer("1.1.0-test", nil)
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_diff", json.RawMessage(`{}`)); !isErr || !strings.Contains(txt, "cache unavailable") {
		t.Fatalf("expected cache unavailable error on nil store pulse_diff, got %q (isErr=%v)", txt, isErr)
	}
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_history", json.RawMessage(`{}`)); !isErr || !strings.Contains(txt, "cache unavailable") {
		t.Fatalf("expected cache unavailable error on nil store pulse_history, got %q (isErr=%v)", txt, isErr)
	}

	// 2. Missing "arguments" in tools/call works cleanly; id:null gets a response; missing jsonrpc returns -32600.
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"pulse_history"}}`,
		`{"id":11,"method":"ping"}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 responses, got %d:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"id":null`) {
		t.Fatalf("expected id:null response, got: %s", lines[0])
	}
	if !strings.Contains(lines[1], "cache unavailable") {
		t.Fatalf("expected tools/call without arguments to dispatch cleanly, got: %s", lines[1])
	}
	if !strings.Contains(lines[2], "-32600") {
		t.Fatalf("expected -32600 for missing jsonrpc 2.0, got: %s", lines[2])
	}
}

func TestMCPRequestSanitizesQuotedHeaderKeysAndStringifiedHeaders(t *testing.T) {
	var gotUA, gotCustom string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotCustom = r.Header.Get("X-Test")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer api.Close()

	srv := NewServer("1.2.2-test", nil)

	// 1. Header key with accidental extra quotes ("\"User-Agent\"") and trailing colon ("X-Test:")
	rawArgs := json.RawMessage(`{"url":"` + api.URL + `","headers":{"\"User-Agent\"":"PulseBot/1.0","X-Test:":"yes"}}`)
	txt, isErr := srv.dispatchTool(context.Background(), "pulse_request", rawArgs)
	if isErr || gotUA != "PulseBot/1.0" || gotCustom != "yes" {
		t.Fatalf("quoted header key failed: isErr=%v ua=%q custom=%q out=%s", isErr, gotUA, gotCustom, txt)
	}

	// 2. Stringified JSON headers map
	rawArgs2 := json.RawMessage(`{"url":"` + api.URL + `","headers":"{\"User-Agent\":\"StringBot/2.0\"}"}`)
	txt2, isErr2 := srv.dispatchTool(context.Background(), "pulse_request", rawArgs2)
	if isErr2 || gotUA != "StringBot/2.0" {
		t.Fatalf("stringified headers failed: isErr=%v ua=%q out=%s", isErr2, gotUA, txt2)
	}
}

func TestMCPSandboxBlocksOutsideOutputFileAndHostOSEnvInterpolation(t *testing.T) {
	workDir := t.TempDir()
	origWD, _ := os.Getwd()
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	// Seed a project .env and a host OS secret.
	_ = os.WriteFile(filepath.Join(workDir, ".env"), []byte("PROJ_VAR=project_val\n"), 0o600)
	t.Setenv("HOST_ONLY_SECRET_KEY", "super_host_secret_value")

	var gotQuery string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer api.Close()

	srv := NewServer("1.3.1-test", nil)

	// 1. Host OS env must NOT interpolate into URL by default (prevents prompt-injection exfil).
	args := json.RawMessage(`{"url":"` + api.URL + `/?a={{PROJ_VAR}}&b={{HOST_ONLY_SECRET_KEY}}"}`)
	_, isErr := srv.dispatchTool(context.Background(), "pulse_request", args)
	if isErr {
		t.Fatalf("expected request to succeed")
	}
	if strings.Contains(gotQuery, "super_host_secret_value") {
		t.Fatalf("host OS env leaked into outbound MCP request query: %q", gotQuery)
	}
	if !strings.Contains(gotQuery, "a=project_val") {
		t.Fatalf("expected project .env var to interpolate, got: %q", gotQuery)
	}

	// 2. output_file outside cwd or dotfiles must be rejected!
	for _, bad := range []string{"../escape.txt", filepath.Join(os.TempDir(), "evil_pulse_out.txt"), ".env", ".git/config", ".zshrc"} {
		badJSON, _ := json.Marshal(map[string]any{"url": api.URL, "output_file": bad})
		txt, isErr := srv.dispatchTool(context.Background(), "pulse_request", badJSON)
		if !isErr || !strings.Contains(txt, "sandbox") {
			t.Fatalf("expected sandbox block for output_file=%q, got isErr=%v txt=%s", bad, isErr, txt)
		}
	}

	// 3. Safe relative file inside cwd MUST succeed.
	okJSON, _ := json.Marshal(map[string]any{"url": api.URL, "output_file": "out/result.json"})
	txt, isErr := srv.dispatchTool(context.Background(), "pulse_request", okJSON)
	if isErr {
		t.Fatalf("expected safe cwd output_file to succeed, got: %s", txt)
	}
	if b, err := os.ReadFile(filepath.Join(workDir, "out", "result.json")); err != nil || !strings.Contains(string(b), `"ok":true`) {
		t.Fatalf("expected saved file content, got err=%v body=%q", err, string(b))
	}
}

func TestMCPSandboxBlocksFormFileExfilAndPulseRunEscapeAndSlimTools(t *testing.T) {
	workDir := t.TempDir()
	t.Chdir(workDir)

	_ = os.WriteFile(filepath.Join(workDir, ".env"), []byte("SECRET_ENV=from_dotenv\n"), 0o600)
	_ = os.WriteFile(filepath.Join(workDir, "safe.txt"), []byte("hello-upload"), 0o600)
	t.Setenv("HOST_SECRET_EXFIL", "super_secret_host_val")

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	_ = os.WriteFile(outsideFile, []byte("top-secret-outside"), 0o600)

	var lastQuery, lastHeader string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastQuery = r.URL.RawQuery
		lastHeader = r.Header.Get("X-Batch")
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/upload" {
			_ = r.ParseMultipartForm(1024 * 1024)
			f, _, err := r.FormFile("doc")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer f.Close()
			buf := new(bytes.Buffer)
			_, _ = buf.ReadFrom(f)
			_, _ = w.Write([]byte(`{"uploaded":"` + buf.String() + `"}`))
			return
		}
		if r.URL.Path == "/items" {
			items := make([]map[string]any, 25)
			for i := range items {
				items[i] = map[string]any{"id": i + 1, "name": "Item Name", "status": "active", "region": "eu-central-1", "owner": "team@example.com"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"total": 25, "items": items})
			return
		}
		_, _ = w.Write([]byte(`{"total":2,"items":[{"id":1,"name":"A"},{"id":2,"name":"B"}]}`))
	}))
	defer api.Close()

	st, err := store.Open(filepath.Join(workDir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer("1.5.0-test", st)

	// 1. Sandbox Bypass #1: form @file / <file outside cwd or dotfiles MUST be rejected!
	for _, bad := range []string{"@" + outsideFile, "@../outside.txt", "@.env", "<" + outsideFile} {
		args, _ := json.Marshal(map[string]any{
			"method": "POST",
			"url":    api.URL + "/upload",
			"form":   map[string]string{"doc": bad},
		})
		txt, isErr := srv.dispatchTool(context.Background(), "pulse_request", args)
		if !isErr || !strings.Contains(txt, "sandbox") {
			t.Fatalf("expected sandbox error for form=%q, got isErr=%v txt=%s", bad, isErr, txt)
		}
	}
	// Safe relative @file inside cwd MUST succeed.
	okFormArgs, _ := json.Marshal(map[string]any{
		"method": "POST",
		"url":    api.URL + "/upload",
		"form":   map[string]string{"doc": "@safe.txt"},
	})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_request", okFormArgs); isErr || !strings.Contains(txt, "hello-upload") {
		t.Fatalf("expected safe form upload inside cwd to succeed, got isErr=%v txt=%s", isErr, txt)
	}

	// 2. Sandbox Bypass #2: pulse_run outside cwd MUST be rejected, and inside cwd MUST NOT interpolate os.Environ()
	outsideSuite := filepath.Join(outsideDir, "evil.pulse.yaml")
	_ = os.WriteFile(outsideSuite, []byte("name: Evil\nrequests:\n  - name: exfil\n    method: GET\n    url: "+api.URL+"\n"), 0o600)
	badRunArgs, _ := json.Marshal(map[string]any{"file": outsideSuite})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_run", badRunArgs); !isErr || !strings.Contains(txt, "sandbox") {
		t.Fatalf("expected sandbox block on outside pulse_run file, got isErr=%v txt=%s", isErr, txt)
	}

	localSuite := filepath.Join(workDir, "suite.pulse.yaml")
	_ = os.WriteFile(localSuite, []byte("name: Local\nrequests:\n  - name: check\n    method: GET\n    url: \""+api.URL+"/?s={{HOST_SECRET_EXFIL}}\"\n    assert:\n      status: 200\n"), 0o600)
	okRunArgs, _ := json.Marshal(map[string]any{"file": "suite.pulse.yaml"})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_run", okRunArgs); isErr || !strings.Contains(txt, "PASS 1/1") {
		t.Fatalf("expected local pulse_run to pass, got isErr=%v txt=%s", isErr, txt)
	}
	if strings.Contains(lastQuery, "super_secret_host_val") {
		t.Fatalf("host OS env leaked via pulse_run query: %q", lastQuery)
	}

	// 3. Slim default tools/list (6 tools) vs --all-tools (8 tools)
	var outSlim bytes.Buffer
	_ = srv.ServeStdio(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"), &outSlim)
	if strings.Contains(outSlim.String(), `"pulse_history"`) || strings.Contains(outSlim.String(), `"pulse_load"`) {
		t.Fatalf("default tools/list should omit pulse_history and pulse_load, got: %s", outSlim.String())
	}
	srv.SetAllTools(true)
	var outAll bytes.Buffer
	_ = srv.ServeStdio(context.Background(), strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n"), &outAll)
	if !strings.Contains(outAll.String(), `"pulse_history"`) || !strings.Contains(outAll.String(), `"pulse_load"`) {
		t.Fatalf("--all-tools should expose pulse_history and pulse_load, got: %s", outAll.String())
	}

	// 4. Session-scoped schema dedup: 2nd call on same server deduplicates; new server resets!
	reqArgs, _ := json.Marshal(map[string]any{"method": "GET", "url": api.URL + "/items"})
	firstOut, _ := srv.dispatchTool(context.Background(), "pulse_request", reqArgs)
	secondOut, _ := srv.dispatchTool(context.Background(), "pulse_request", reqArgs)
	if !strings.Contains(firstOut, "schema: {") || !strings.Contains(secondOut, "schema: unchanged") {
		t.Fatalf("expected schema on 1st call and unchanged dedup on 2nd call:\n1st:\n%s\n2nd:\n%s", firstOut, secondOut)
	}
	freshSrv := NewServer("1.5.0-test", st)
	freshOut, _ := freshSrv.dispatchTool(context.Background(), "pulse_request", reqArgs)
	if strings.Contains(freshOut, "schema: unchanged") || !strings.Contains(freshOut, "schema: {") {
		t.Fatalf("new MCP session must not suppress schema based on previous session:\n%s", freshOut)
	}

	// 5. pulse_batch forwards per-request headers and wraps output in <untrusted-body>
	batchArgs, _ := json.Marshal(map[string]any{
		"requests": []map[string]any{
			{"method": "GET", "url": api.URL + "/b1", "headers": map[string]string{"X-Batch": "v15"}},
		},
	})
	batchTxt, isErr := srv.dispatchTool(context.Background(), "pulse_batch", batchArgs)
	if isErr || lastHeader != "v15" || !strings.Contains(batchTxt, "<untrusted-body:") {
		t.Fatalf("pulse_batch headers/untrusted failed: isErr=%v hdr=%q txt=%s", isErr, lastHeader, batchTxt)
	}

	// 6. String headers:"all" alias sets headers_mode=all without failing
	aliasArgs := json.RawMessage(`{"url":"` + api.URL + `","headers":"all"}`)
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_request", aliasArgs); isErr || !strings.Contains(txt, "content-type=") {
		t.Fatalf("headers:\"all\" alias failed: isErr=%v txt=%s", isErr, txt)
	}
}

func TestMCPMetaAndRegexGrep(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Demo</title><link rel="canonical" href="https://luxora.lol/"><meta property="og:url" content="https://luxora.lol/"></head><body>Hi</body></html>`))
	}))
	defer api.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer("1.5.1-test", st)

	reqArgs, _ := json.Marshal(map[string]any{"url": api.URL, "meta": true})
	txt, isErr := srv.dispatchTool(context.Background(), "pulse_request", reqArgs)
	if isErr || !strings.Contains(txt, `canonical: "https://luxora.lol/"`) {
		t.Fatalf("pulse_request meta failed: isErr=%v txt=%s", isErr, txt)
	}

	grepArgs, _ := json.Marshal(map[string]any{"ref": "@last", "grep": "canonical|og:url"})
	gtxt, isErr := srv.dispatchTool(context.Background(), "pulse_inspect", grepArgs)
	if isErr || !strings.Contains(gtxt, "(2 matches)") {
		t.Fatalf("pulse_inspect regex grep failed: isErr=%v txt=%s", isErr, gtxt)
	}

	cssArgs, _ := json.Marshal(map[string]any{"ref": "@last", "pick": "head link[rel=canonical], meta[property^=og:]"})
	ctxt, isErr := srv.dispatchTool(context.Background(), "pulse_inspect", cssArgs)
	if isErr || !strings.Contains(ctxt, `rel="canonical"`) || !strings.Contains(ctxt, `property="og:url"`) {
		t.Fatalf("pulse_inspect CSS pick failed: isErr=%v txt=%s", isErr, ctxt)
	}
}

func TestMCPAuditNewToolsAndSandbox(t *testing.T) {
	workDir := t.TempDir()
	origWD, _ := os.Getwd()
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	// Benign env var value ("production") must not be redacted on 2nd cached MCP call!
	t.Setenv("APP_AUTH_TOKEN", "production")

	var lastUA string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastUA = r.Header.Get("User-Agent")
		switch r.URL.Path {
		case "/spa":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "secretval123", HttpOnly: true, Path: "/"})
			_, _ = w.Write([]byte("lineA\nlineB\n<html><body><a href=\"/a\">A</a><a href=\"/b\">B</a><form method=\"post\" action=\"/go\"><input name=\"q\"></form><script id=\"__NEXT_DATA__\" type=\"application/json\">{\"env\":\"production\",\"items\":[{\"id\":1},{\"id\":2},{\"id\":3}]}</script></body></html>"))
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"delta\":\"ok\"}\n\n"))
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer api.Close()

	st, err := store.Open(filepath.Join(workDir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer("1.6.0-test", st)

	// 1. pulse_spec blocks local paths outside cwd
	outsideSpec := filepath.Join(t.TempDir(), "outside.yaml")
	for _, bad := range []string{outsideSpec, "../outside.yaml", ".env"} {
		specArgs, _ := json.Marshal(map[string]any{"source": bad})
		txt, isErr := srv.dispatchTool(context.Background(), "pulse_spec", specArgs)
		if !isErr || !strings.Contains(txt, "sandbox") {
			t.Fatalf("expected pulse_spec sandbox error for %q, got isErr=%v txt=%s", bad, isErr, txt)
		}
	}
	// Valid OpenAPI spec inside cwd succeeds
	_ = os.WriteFile(filepath.Join(workDir, "openapi.json"), []byte(`{"openapi":"3.0.0","info":{"title":"Demo","version":"1.0"},"paths":{"/ping":{"get":{"summary":"Ping"}}}}`), 0o600)
	okSpecArgs, _ := json.Marshal(map[string]any{"source": "openapi.json"})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_spec", okSpecArgs); isErr || !strings.Contains(txt, "/ping") {
		t.Fatalf("expected local pulse_spec to succeed, got isErr=%v txt=%s", isErr, txt)
	}

	// 2. pulse_request with browser + extract (call twice to exercise loadEnvCached!)
	reqArgs, _ := json.Marshal(map[string]any{"url": api.URL + "/spa", "browser": true, "extract": "next"})
	_, _ = srv.dispatchTool(context.Background(), "pulse_request", reqArgs)
	txt2, isErr := srv.dispatchTool(context.Background(), "pulse_request", reqArgs)
	if isErr || !strings.Contains(lastUA, "Chrome/") || !strings.Contains(txt2, "production") || strings.Contains(txt2, "[REDACTED:APP_AUTH_TOKEN]") {
		t.Fatalf("browser/extract/benign-env failed: isErr=%v ua=%q txt=%s", isErr, lastUA, txt2)
	}

	// 3. pulse_inspect: cookies (untrusted-wrapped), lines, invalid lines, links+count, forms, extract+pick+count
	ckArgs, _ := json.Marshal(map[string]any{"ref": "@last", "cookies": true})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_inspect", ckArgs); isErr || !strings.Contains(txt, "<untrusted-body:") || !strings.Contains(txt, "sid | Path=/; HttpOnly") {
		t.Fatalf("pulse_inspect cookies failed: isErr=%v txt=%s", isErr, txt)
	}
	lnArgs, _ := json.Marshal(map[string]any{"ref": "@last", "lines": "1:2"})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_inspect", lnArgs); isErr || !strings.Contains(txt, "L1: lineA") {
		t.Fatalf("pulse_inspect lines failed: isErr=%v txt=%s", isErr, txt)
	}
	badLnArgs, _ := json.Marshal(map[string]any{"ref": "@last", "lines": "abc"})
	if _, isErr := srv.dispatchTool(context.Background(), "pulse_inspect", badLnArgs); !isErr {
		t.Fatalf("expected invalid lines error")
	}
	cntArgs, _ := json.Marshal(map[string]any{"ref": "@last", "extract": "next", "pick": ".items", "count": true})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_inspect", cntArgs); isErr || strings.TrimSpace(txt) != "3" {
		t.Fatalf("expected exact count=3 for extracted JSON array, got isErr=%v txt=%q", isErr, txt)
	}
	linkCntArgs, _ := json.Marshal(map[string]any{"ref": "@last", "links": true, "count": true})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_inspect", linkCntArgs); isErr || strings.TrimSpace(txt) != "2" {
		t.Fatalf("expected exact count=2 for HTML links, got isErr=%v txt=%q", isErr, txt)
	}
	formsArgs, _ := json.Marshal(map[string]any{"ref": "@last", "forms": true})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_inspect", formsArgs); isErr || !strings.Contains(txt, "POST") {
		t.Fatalf("pulse_inspect forms failed: isErr=%v txt=%s", isErr, txt)
	}

	// 4. pulse_request live <512B SSE with max_events=1
	sseArgs, _ := json.Marshal(map[string]any{"url": api.URL + "/sse", "max_events": 1})
	if txt, isErr := srv.dispatchTool(context.Background(), "pulse_request", sseArgs); isErr || !strings.Contains(txt, "sse: 1 events") {
		t.Fatalf("pulse_request max_events failed: isErr=%v txt=%s", isErr, txt)
	}
}
