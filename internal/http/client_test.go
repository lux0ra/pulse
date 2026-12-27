package httpclient

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
)

func TestHTTPMultipartRetrySaveCookiesAndPagination(t *testing.T) {
	var retryHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload":
			if err := r.ParseMultipartForm(1024 * 1024); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			f, hdr, err := r.FormFile("file")
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			defer f.Close()
			b, _ := io.ReadAll(f)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"field":    r.FormValue("note"),
				"filename": hdr.Filename,
				"content":  string(b),
				"q":        r.URL.Query().Get("tag"),
			})
		case "/flaky":
			if retryHits.Add(1) < 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"recovered":true}`))
		case "/cookie-set":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "abc123", Path: "/"})
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/cookie-check":
			c, err := r.Cookie("sid")
			if err != nil || c.Value != "abc123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"cookie":"ok"}`))
		case "/pages":
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("cursor") == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items":       []map[string]any{{"id": 1}, {"id": 2}},
					"next_cursor": "p2",
				})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{{"id": 3}},
				})
			}
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	client := NewClient()
	red := security.NewRedactor()

	// 1. Multipart upload + query + output file (-o)
	uploadSrc := filepath.Join(dir, "hello.txt")
	_ = os.WriteFile(uploadSrc, []byte("pulse-upload-bytes"), 0o600)
	outFile := filepath.Join(dir, "saved.json")
	res, err := client.Do(context.Background(), Request{
		Method: http.MethodPost,
		URL:    srv.URL + "/upload",
		Query:  url.Values{"tag": []string{"v1"}},
		FormFields: []FormField{
			{Key: "note", Value: "hi"},
			{Key: "file", Value: "@" + uploadSrc},
		},
		OutputFile: outFile,
	}, nil, red, nil)
	if err != nil || res.Meta.StatusCode != 200 {
		t.Fatalf("multipart failed: err=%v meta=%+v", err, res)
	}
	saved, err := os.ReadFile(outFile)
	if err != nil || !strings.Contains(string(saved), "pulse-upload-bytes") || !strings.Contains(string(saved), `"q":"v1"`) {
		t.Fatalf("unexpected saved output: %s (err=%v)", saved, err)
	}

	// 2. Retry backoff recovery
	res2, err := client.Do(context.Background(), Request{
		Method:     http.MethodGet,
		URL:        srv.URL + "/flaky",
		Retries:    2,
		RetryDelay: 10 * time.Millisecond,
	}, nil, red, nil)
	if err != nil || res2.Meta.StatusCode != 200 || res2.Attempts != 2 {
		t.Fatalf("retry failed: err=%v res=%+v", err, res2)
	}

	// 3. Persistent cookie jar across separate requests
	jarFile := filepath.Join(dir, "cookies.json")
	_, err = client.Do(context.Background(), Request{Method: "GET", URL: srv.URL + "/cookie-set", CookieFile: jarFile}, nil, red, nil)
	if err != nil {
		t.Fatal(err)
	}
	res3, err := client.Do(context.Background(), Request{Method: "GET", URL: srv.URL + "/cookie-check", CookieFile: jarFile}, nil, red, nil)
	if err != nil || res3.Meta.StatusCode != 200 {
		t.Fatalf("cookie persistence failed: err=%v meta=%+v", err, res3)
	}

	// 4. Auto-pagination (--paginate)
	st, _ := store.Open(filepath.Join(dir, "cache"))
	pr, err := client.DoPaginated(context.Background(), Request{Method: "GET", URL: srv.URL + "/pages"}, 5, st, red)
	if err != nil || pr.Pages != 2 || pr.ItemCount != 3 {
		t.Fatalf("pagination failed: err=%v pr=%+v", err, pr)
	}
}

func TestUnixDomainSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "pulse.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix socket unavailable: %v", err)
	}
	defer ln.Close()

	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"socket":"ok"}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	client := NewClient()
	res, err := client.Do(context.Background(), Request{
		Method:     "GET",
		URL:        "/containers/json",
		UnixSocket: sock,
	}, nil, security.NewRedactor(), nil)
	if err != nil || res.Meta.StatusCode != 200 {
		t.Fatalf("unix socket request failed: err=%v res=%+v", err, res)
	}
}

func TestTraceCapturesRedirectsAndRemoteAddr(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	client := NewClient()
	res, err := client.Do(context.Background(), Request{
		Method:          "GET",
		URL:             srv.URL + "/old",
		FollowRedirects: true,
	}, nil, security.NewRedactor(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Meta.Trace == nil || res.Meta.Trace.Proto == "" || res.Meta.Trace.RemoteAddr == "" || len(res.Meta.Trace.Redirects) != 1 {
		t.Fatalf("expected trace with proto/remoteAddr/1 redirect, got %+v", res.Meta.Trace)
	}
}

func TestAuditHTTPRegressions(t *testing.T) {
	// 1. Cross-origin redirect strips custom sensitive headers (X-Api-Key) and Authorization.
	var leakedAuth, leakedKey string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedAuth = r.Header.Get("Authorization")
		leakedKey = r.Header.Get("X-Api-Key")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir":
			http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusFound)
		case "/always-503":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"overloaded"}`))
		case "/host":
			_, _ = w.Write([]byte(r.Host))
		case "/evil-page":
			w.Header().Set("Link", `<`+targetSrv.URL+`/steal>; rel="next"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"id":1}]}`))
		}
	}))
	defer originSrv.Close()

	client := NewClient()
	red := security.NewRedactor()

	hdrs := http.Header{
		"Authorization": []string{"Bearer top_secret_bearer_123"},
		"X-Api-Key":     []string{"sk_live_secret_key_999"},
	}
	_, err := client.Do(context.Background(), Request{
		Method:          "GET",
		URL:             originSrv.URL + "/redir",
		Headers:         hdrs.Clone(),
		FollowRedirects: true,
	}, nil, red, nil)
	if err != nil {
		t.Fatal(err)
	}
	if leakedAuth != "" || leakedKey != "" {
		t.Fatalf("credentials leaked across origins: auth=%q key=%q", leakedAuth, leakedKey)
	}

	// 2. Final --retry attempt returns actual HTTP 503 response instead of transport error.
	res503, err := client.Do(context.Background(), Request{
		Method:     "GET",
		URL:        originSrv.URL + "/always-503",
		Retries:    1,
		RetryDelay: 5 * time.Millisecond,
	}, nil, red, nil)
	if err != nil || res503 == nil || res503.Meta.StatusCode != 503 {
		t.Fatalf("expected HTTP 503 response on final retry, got res=%+v err=%v", res503, err)
	}

	// 3. Custom Host header sets httpReq.Host.
	var hostBody string
	_, err = client.Do(context.Background(), Request{
		Method:  "GET",
		URL:     originSrv.URL + "/host",
		Headers: http.Header{"Host": []string{"api.internal.local"}},
	}, nil, red, func(_ store.EntryMeta, body io.Reader) error {
		b, _ := io.ReadAll(body)
		hostBody = string(b)
		return nil
	})
	if err != nil || hostBody != "api.internal.local" {
		t.Fatalf("custom Host header ignored: got %q (err=%v)", hostBody, err)
	}

	// 4. Cross-origin pagination Link is blocked.
	pr, err := client.DoPaginated(context.Background(), Request{
		Method:  "GET",
		URL:     originSrv.URL + "/evil-page",
		Headers: hdrs.Clone(),
	}, 3, nil, red)
	if err != nil || pr.Pages != 1 || !strings.Contains(pr.StopReason, "cross-origin") {
		t.Fatalf("expected cross-origin pagination blocked at page 1, got %+v (err=%v)", pr, err)
	}
}
