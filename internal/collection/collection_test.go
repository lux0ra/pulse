package collection_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/collection"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/store"
)

func TestChainedCollectionRunAndSecretProtection(t *testing.T) {
	const issuedToken = "tok_secret_chain_987654321"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": issuedToken,
				"expires_in":   3600,
			})
		case "/me":
			if r.Header.Get("Authorization") != "Bearer "+issuedToken {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   42,
				"role": "admin",
				"echo": r.Header.Get("Authorization"),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "auth.pulse.yaml")
	yamlContent := `name: Auth Flow
environments:
  local:
    base_url: ` + srv.URL + `
requests:
  - name: login
    method: POST
    url: "{{base_url}}/login"
    body:
      user: ada
    extract:
      auth_token:
        path: $.access_token
        secret: true
    assert:
      status: 200
      json:
        - path: $.access_token
          exists: true
  - name: profile
    method: GET
    url: "{{base_url}}/me"
    headers:
      Authorization: "Bearer {{auth_token}}"
    assert:
      status: 200
      json:
        - path: $.role
          equals: admin
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatal(err)
	}

	col, err := collection.Load(yamlPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := collection.Run(context.Background(), col, httpclient.NewClient(), st, collection.RunOptions{
		Env: "local",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Failed != 0 || rep.Passed != 2 {
		t.Fatalf("expected 2/2 passed, got %+v", rep)
	}

	// Verify 1-line pass output!
	out := agent.FormatRunReport(rep, false, agent.FormatOptions{MaxTokens: 400})
	if strings.Contains(out, "\n") || !strings.HasPrefix(out, "PASS 2/2") {
		t.Fatalf("expected single-line PASS summary, got: %q", out)
	}

	// Verify extracted secret token was redacted in the cached second response body!
	f, _, err := st.OpenBody("@last")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	buf := make([]byte, 1024)
	n, _ := f.Read(buf)
	if strings.Contains(string(buf[:n]), issuedToken) {
		t.Fatalf("extracted chain secret leaked into disk cache: %s", string(buf[:n]))
	}
}

func TestAuditCollectionExtractHeaderAndScrubLoginCache(t *testing.T) {
	const headerSecret = "hdr_secret_token_888777"
	const bodySecret = "body_secret_token_555444"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login":
			w.Header().Set("X-Auth-Token", headerSecret)
			_ = json.NewEncoder(w).Encode(map[string]any{"token": bodySecret})
		case "/verify":
			if r.Header.Get("X-Auth-Token") != headerSecret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "hdr.pulse.yaml")
	yamlContent := `name: Header Secret Flow
base_url: ` + srv.URL + `
requests:
  - name: login
    method: POST
    url: "{{base_url}}/login"
    extract:
      sess_hdr:
        header: X-Auth-Token
        secret: true
      sess_body:
        path: $.token
        secret: true
    assert:
      status: 200
  - name: verify
    method: GET
    url: "{{base_url}}/verify"
    headers:
      X-Auth-Token: "{{sess_hdr}}"
    assert:
      status: 200
`
	_ = os.WriteFile(yamlPath, []byte(yamlContent), 0o600)
	col, err := collection.Load(yamlPath)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(filepath.Join(dir, "cache"))
	rep, err := collection.Run(context.Background(), col, httpclient.NewClient(), st, collection.RunOptions{})
	if err != nil || rep.Failed != 0 || rep.Passed != 2 {
		t.Fatalf("expected sensitive header extract chain to pass 2/2, got %+v (err=%v)", rep, err)
	}
	// Login step's cached body must be re-scrubbed so bodySecret is NOT plaintext on disk.
	f, _, err := st.OpenBody(rep.Steps[0].Ref)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1024)
	n, _ := f.Read(buf)
	_ = f.Close()
	if strings.Contains(string(buf[:n]), bodySecret) {
		t.Fatalf("login step extracted secret leaked in cache file: %s", string(buf[:n]))
	}
}

func TestCollectionDependsOnCookiesDynamicVarsTypedExtractAndAsserts(t *testing.T) {
	var gotCookie, gotFormField, gotQueryPage, gotBasicAuth, gotUUID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Trace-ID", "tr-98765")
		switch r.URL.Path {
		case "/session":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "cookie_ok_123", Path: "/"})
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"created_id": 4096, "code": "ORD-42"})
		case "/orders":
			if c, err := r.Cookie("sid"); err == nil {
				gotCookie = c.Value
			}
			gotQueryPage = r.URL.Query().Get("page")
			gotUUID = r.Header.Get("X-Idempotency-Key")
			if u, p, ok := r.BasicAuth(); ok {
				gotBasicAuth = u + ":" + p
			}
			_ = r.ParseForm()
			gotFormField = r.FormValue("item")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"order_id": 4096,
				"status":   "confirmed",
				"score":    87.5,
				"tag":      "ORD-42",
				"items":    []string{"a", "b"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "flow.pulse.yaml")
	yamlContent := `name: Full Feature Flow
base_url: ` + srv.URL + `
cookies: true
requests:
  - name: init_session
    method: POST
    url: /session
    extract:
      created_id:
        path: $.created_id
        strict: true
      ord_num:
        path: $.code
        regex: "ORD-([0-9]+)"
    assert:
      status: [200, 201]
  - name: create_order
    depends_on: [init_session]
    method: POST
    url: /orders
    query:
      page: "2"
      ref: "{{ord_num}}"
    basic_auth: "alice:secret123"
    headers:
      X-Idempotency-Key: "{{$uuid}}"
      X-Ts: "{{$timestamp}}"
      X-Iso: "{{$isoTimestamp}}"
      X-Rand: "{{$randomInt}}"
    urlencoded:
      item: "widget-{{created_id}}"
    assert:
      status: [200, 201]
      headers:
        X-Trace-ID: ""
      json:
        - path: $.order_id
          equals: "{{created_id}}"
        - path: $.status
          not_equals: failed
          not_contains: err
          matches: "^conf.*$"
        - path: $.score
          gt: 50
          gte: 87.5
          lt: 100
          lte: 87.5
        - path: $.items
          min_length: 1
          max_length: 3
  - name: unrelated_step
    method: GET
    url: /should-not-run
    assert:
      status: 200
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatal(err)
	}
	col, err := collection.Load(yamlPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	st, _ := store.Open(filepath.Join(dir, "cache"))

	// Running with --only create_order MUST pull in depends_on init_session and skip unrelated_step!
	rep, err := collection.Run(context.Background(), col, httpclient.NewClient(), st, collection.RunOptions{
		Only: "create_order",
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if rep.Total != 2 || rep.Passed != 2 || rep.Failed != 0 {
		t.Fatalf("expected 2/2 passed (init_session + create_order), got %+v", rep)
	}
	if gotCookie != "cookie_ok_123" {
		t.Fatalf("shared cookie jar did not send sid cookie: %q", gotCookie)
	}
	if gotFormField != "widget-4096" || gotQueryPage != "2" || gotBasicAuth != "alice:secret123" {
		t.Fatalf("request params mismatch: form=%q page=%q auth=%q", gotFormField, gotQueryPage, gotBasicAuth)
	}
	if len(gotUUID) != 36 || strings.Contains(gotUUID, "{{") {
		t.Fatalf("expected expanded UUIDv4, got %q", gotUUID)
	}

	// Verify WriteJUnit creates nested parent directories cleanly.
	junitPath := filepath.Join(dir, "reports", "junit", "results.xml")
	if err := collection.WriteJUnit(junitPath, []*collection.RunReport{rep}); err != nil {
		t.Fatalf("WriteJUnit: %v", err)
	}
	jb, err := os.ReadFile(junitPath)
	if err != nil || !strings.Contains(string(jb), `name="create_order"`) {
		t.Fatalf("unexpected junit output: err=%v xml=%s", err, string(jb))
	}

	// Verify depends_on cycle returns an error.
	cycleCol := &collection.Collection{
		Name: "Cycle",
		Requests: []collection.RequestSpec{
			{Name: "a", Method: "GET", URL: srv.URL, DependsOn: []string{"b"}},
			{Name: "b", Method: "GET", URL: srv.URL, DependsOn: []string{"a"}},
		},
	}
	if _, err := collection.Run(context.Background(), cycleCol, httpclient.NewClient(), st, collection.RunOptions{Only: "a"}); err == nil || !strings.Contains(err.Error(), "cyclic") {
		t.Fatalf("expected depends_on cycle error, got %v", err)
	}

	// Verify strict: true fails step when extract path is missing.
	strictCol := &collection.Collection{
		Name: "StrictExtract",
		Requests: []collection.RequestSpec{
			{
				Name:   "missing",
				Method: "POST",
				URL:    srv.URL + "/session",
				Extract: map[string]collection.ExtractSpec{
					"nope": {Path: "$.does_not_exist", Strict: true},
				},
			},
		},
	}
	srep, err := collection.Run(context.Background(), strictCol, httpclient.NewClient(), st, collection.RunOptions{})
	if err != nil || srep.Failed != 1 {
		t.Fatalf("expected strict extract failure, got rep=%+v err=%v", srep, err)
	}
}
