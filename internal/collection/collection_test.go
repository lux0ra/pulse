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
