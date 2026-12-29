package httpclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestParseResolveSpecAndSanitizeAcceptEncoding(t *testing.T) {
	hp, target, err := ParseResolveSpec("api.prod.example:443:127.0.0.1")
	if err != nil || hp != "api.prod.example:443" || target != "127.0.0.1:443" {
		t.Fatalf("unexpected resolve parse: hp=%q target=%q err=%v", hp, target, err)
	}
	hp6, target6, err := ParseResolveSpec("api.prod.example:443:[::1]")
	if err != nil || hp6 != "api.prod.example:443" || target6 != "[::1]:443" {
		t.Fatalf("unexpected IPv6 resolve parse: hp=%q target=%q err=%v", hp6, target6, err)
	}
	if _, _, err := ParseResolveSpec("bad-spec"); err == nil {
		t.Fatalf("expected error on invalid resolve spec")
	}

	if got := SanitizeAcceptEncoding("gzip, deflate, br, zstd"); got != "gzip, deflate" {
		t.Fatalf("expected 'gzip, deflate', got %q", got)
	}
	if got := SanitizeAcceptEncoding("br, zstd"); got != "gzip, deflate" {
		t.Fatalf("expected fallback 'gzip, deflate', got %q", got)
	}
}

func TestResolveOverrideRoutesFakeDomainToLocalServerPreservingHost(t *testing.T) {
	var gotHost, gotAE string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotAE = r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resolved":true}`))
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port := u.Port()
	hp, target, err := ParseResolveSpec("fake.internal.test:" + port + ":" + u.Hostname())
	if err != nil {
		t.Fatal(err)
	}

	c := NewClient()
	defer c.CloseIdleConnections()

	hdrs := make(http.Header)
	hdrs.Set("Accept-Encoding", "gzip, deflate, br, zstd")

	res, err := c.Do(context.Background(), Request{
		Method:  http.MethodGet,
		URL:     "http://fake.internal.test:" + port + "/ping",
		Headers: hdrs,
		Resolve: map[string]string{hp: target},
	}, nil, nil, nil)
	if err != nil {
		t.Fatalf("Do with --resolve failed: %v", err)
	}
	if res.Meta.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", res.Meta.StatusCode)
	}
	if !strings.HasPrefix(gotHost, "fake.internal.test") {
		t.Fatalf("expected Host header fake.internal.test, got %q", gotHost)
	}
	if strings.Contains(gotAE, "br") || strings.Contains(gotAE, "zstd") {
		t.Fatalf("unsupported encoding leaked in Accept-Encoding: %q", gotAE)
	}
}

func TestLookupDNSLocalhost(t *testing.T) {
	res, err := LookupDNS(context.Background(), "localhost", "")
	if err != nil {
		t.Fatalf("LookupDNS(localhost): %v", err)
	}
	if len(res.A) == 0 && len(res.AAAA) == 0 {
		t.Fatalf("expected at least one IP for localhost, got %+v", res)
	}
	out := res.FormatCompact()
	if !strings.Contains(out, "dns: localhost") {
		t.Fatalf("unexpected DNS output:\n%s", out)
	}
}
