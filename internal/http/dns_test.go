package httpclient

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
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

	if got := SanitizeAcceptEncoding("gzip, deflate, br, zstd, lzma"); got != "gzip, deflate, br, zstd" {
		t.Fatalf("expected 'gzip, deflate, br, zstd', got %q", got)
	}
	if got := SanitizeAcceptEncoding("lzma, compress"); got != "gzip, deflate, br, zstd" {
		t.Fatalf("expected fallback 'gzip, deflate, br, zstd', got %q", got)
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
	hdrs.Set("Accept-Encoding", "gzip, deflate, br, zstd, lzma")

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
	if !strings.Contains(gotAE, "br") || !strings.Contains(gotAE, "zstd") || strings.Contains(gotAE, "lzma") {
		t.Fatalf("expected br+zstd preserved and lzma stripped in Accept-Encoding, got: %q", gotAE)
	}
}

func TestBrotliZstdDigestBrowserTraceCertAndLimits(t *testing.T) {
	var lastDigestAuth, lastPostMethod, lastPostBody, lastUA, lastSecFetch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/br":
			w.Header().Set("Content-Encoding", "br")
			bw := brotli.NewWriter(w)
			_, _ = bw.Write([]byte(`{"codec":"brotli"}`))
			_ = bw.Close()
		case "/zstd":
			w.Header().Set("Content-Encoding", "zstd")
			zw, _ := zstd.NewWriter(w)
			_, _ = zw.Write([]byte(`{"codec":"zstd"}`))
			_ = zw.Close()
		case "/digest":
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "Digest ") {
				w.Header().Set("WWW-Authenticate", `Digest realm="pulse", nonce="n12345", qop="auth", algorithm=SHA-256`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			lastDigestAuth = auth
			_, _ = w.Write([]byte(`{"digest":"ok"}`))
		case "/redir301":
			http.SetCookie(w, &http.Cookie{Name: "hop_sid", Value: "secret_hop_123"})
			w.Header().Set("Location", "/after301")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/after301":
			lastPostMethod = r.Method
			b, _ := io.ReadAll(r.Body)
			lastPostBody = string(b)
			_, _ = w.Write([]byte(`{"after":true}`))
		case "/browser":
			lastUA = r.Header.Get("User-Agent")
			lastSecFetch = r.Header.Get("Sec-Fetch-Mode")
			_, _ = w.Write([]byte(`ok`))
		case "/big":
			_, _ = w.Write([]byte(strings.Repeat("x", 2048)))
		}
	}))
	defer srv.Close()

	c := NewClient()
	red := security.NewRedactor()

	// 1. Brotli
	var buf bytes.Buffer
	_, err := c.Do(context.Background(), Request{URL: srv.URL + "/br"}, nil, red, func(_ store.EntryMeta, body io.Reader) error {
		_, err := io.Copy(&buf, body)
		return err
	})
	if err != nil || buf.String() != `{"codec":"brotli"}` {
		t.Fatalf("brotli failed: body=%q err=%v", buf.String(), err)
	}

	// 2. Zstd
	buf.Reset()
	_, err = c.Do(context.Background(), Request{URL: srv.URL + "/zstd"}, nil, red, func(_ store.EntryMeta, body io.Reader) error {
		_, err := io.Copy(&buf, body)
		return err
	})
	if err != nil || buf.String() != `{"codec":"zstd"}` {
		t.Fatalf("zstd failed: body=%q err=%v", buf.String(), err)
	}

	// 3. HTTP Digest Auth
	buf.Reset()
	res, err := c.Do(context.Background(), Request{
		URL:        srv.URL + "/digest",
		BasicAuth:  "alice:supersecret99",
		DigestAuth: true,
	}, nil, red, func(_ store.EntryMeta, body io.Reader) error {
		_, err := io.Copy(&buf, body)
		return err
	})
	if err != nil || res.Meta.StatusCode != 200 || !strings.Contains(lastDigestAuth, `username="alice"`) || !strings.Contains(lastDigestAuth, `algorithm=SHA-256`) {
		t.Fatalf("digest auth failed: status=%d auth=%q err=%v", res.Meta.StatusCode, lastDigestAuth, err)
	}

	// 4. --post301 + extended TraceInfo (ReqHeaders + RedirectDetails with set-cookie)
	res, err = c.Do(context.Background(), Request{
		Method:          http.MethodPost,
		URL:             srv.URL + "/redir301",
		Body:            strings.NewReader(`{"hello":"post301"}`),
		FollowRedirects: true,
		Post301:         true,
	}, nil, red, nil)
	if err != nil || lastPostMethod != http.MethodPost || lastPostBody != `{"hello":"post301"}` {
		t.Fatalf("post301 failed: method=%q body=%q err=%v", lastPostMethod, lastPostBody, err)
	}
	if res.Meta.Trace == nil || len(res.Meta.Trace.RedirectDetails) == 0 || !strings.Contains(res.Meta.Trace.RedirectDetails[0], "set-cookie=hop_sid") {
		t.Fatalf("expected RedirectDetails with set-cookie=hop_sid, got %+v", res.Meta.Trace)
	}
	if res.Meta.Trace.ReqHost == "" || len(res.Meta.Trace.ReqHeaders) == 0 {
		t.Fatalf("expected TraceInfo ReqHost & ReqHeaders, got %+v", res.Meta.Trace)
	}

	// 5. Browser profile
	_, err = c.Do(context.Background(), Request{URL: srv.URL + "/browser", BrowserProfile: true}, nil, red, nil)
	if err != nil || !strings.Contains(lastUA, "Chrome/") || lastSecFetch != "navigate" {
		t.Fatalf("browser profile failed: ua=%q sec-fetch=%q err=%v", lastUA, lastSecFetch, err)
	}

	// 6. --max-filesize rejects oversized response
	if _, err := c.Do(context.Background(), Request{URL: srv.URL + "/big", MaxFileSize: 512}, nil, red, nil); err == nil {
		t.Fatalf("expected --max-filesize error on 2048B body")
	}

	// 7. InspectCert on local TLS test server
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer tlsSrv.Close()
	certRep, err := InspectCert(context.Background(), tlsSrv.URL, "", true, 3*time.Second)
	if err != nil || len(certRep.Chain) == 0 || certRep.TLSVersion == "" {
		t.Fatalf("InspectCert failed: rep=%+v err=%v", certRep, err)
	}
	if txt := FormatCertReport(certRep); !strings.Contains(txt, "cert:") || !strings.Contains(txt, "[0 leaf]") {
		t.Fatalf("unexpected FormatCertReport:\n%s", txt)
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

func TestAuditHTTPFixes(t *testing.T) {
	c := NewClient()
	defer c.CloseIdleConnections()
	red := security.NewRedactor()

	// 1. IPv6 --connect-to source and destination parsing & lookup
	src, dst, err := ParseConnectToSpec("[::1]:443:[2001:db8::1]:8443")
	if err != nil {
		t.Fatalf("ParseConnectToSpec IPv6 failed: %v", err)
	}
	mapped, ok := LookupConnectTo(map[string]string{src: dst}, "[::1]:443")
	if !ok || mapped != "[2001:db8::1]:8443" {
		t.Fatalf("LookupConnectTo IPv6 failed: mapped=%q ok=%v", mapped, ok)
	}

	// 2. Normal streaming POST captures meta.ReqBody + x-gzip + multi-header WWW-Authenticate Digest
	var gotDigestAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/post":
			b, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
		case "/xgzip":
			w.Header().Set("Content-Encoding", "x-gzip")
			w.Header().Set("Content-Type", "application/json")
			gw := gzip.NewWriter(w)
			_, _ = gw.Write([]byte(`{"enc":"x-gzip"}`))
			_ = gw.Close()
		case "/multi-digest":
			if r.Header.Get("Authorization") == "" {
				w.Header().Add("WWW-Authenticate", `Basic realm="fallback"`)
				w.Header().Add("WWW-Authenticate", `Digest realm="multi", nonce="n99", algorithm=SHA-256, qop="auth"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			gotDigestAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"auth":"ok"}`))
		}
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Do(context.Background(), Request{
		Method: http.MethodPost,
		URL:    srv.URL + "/post",
		Body:   strings.NewReader(`{"hello":"stored"}`),
	}, st, red, nil)
	if err != nil {
		t.Fatalf("streaming POST failed: %v", err)
	}
	if res.Meta.ReqBody != `{"hello":"stored"}` {
		t.Fatalf("expected captured ReqBody in meta, got %q", res.Meta.ReqBody)
	}

	var xgBody []byte
	_, err = c.Do(context.Background(), Request{URL: srv.URL + "/xgzip"}, nil, red, func(_ store.EntryMeta, r io.Reader) error {
		xgBody, _ = io.ReadAll(r)
		return nil
	})
	if err != nil || string(xgBody) != `{"enc":"x-gzip"}` {
		t.Fatalf("x-gzip decode failed: body=%q err=%v", xgBody, err)
	}

	resDig, err := c.Do(context.Background(), Request{
		URL:        srv.URL + "/multi-digest",
		BasicAuth:  "u:p",
		DigestAuth: true,
	}, nil, red, nil)
	if err != nil || resDig.Meta.StatusCode != 200 || !strings.HasPrefix(gotDigestAuth, "Digest ") {
		t.Fatalf("multi-header digest failed: status=%d hdr=%q err=%v", resDig.Meta.StatusCode, gotDigestAuth, err)
	}

	// 3. rateLimitReader throttles and honors canceled context
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	rl := newRateLimitReader(ctxCancel, bytes.NewReader(make([]byte, 4096)), 1024)
	if _, rErr := io.ReadAll(rl); rErr == nil {
		t.Fatalf("expected context cancellation error from rateLimitReader")
	}

	// 4. HTTP/2 prior knowledge (h2c) roundtrip
	var protos http.Protocols
	protos.SetUnencryptedHTTP2(true)
	h2cSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(r.Proto))
	}))
	h2cSrv.Config.Protocols = &protos
	h2cSrv.Start()
	defer h2cSrv.Close()
	var h2Body []byte
	resH2, err := c.Do(context.Background(), Request{
		URL:                 h2cSrv.URL,
		HTTP2PriorKnowledge: true,
	}, nil, red, func(_ store.EntryMeta, r io.Reader) error {
		h2Body, _ = io.ReadAll(r)
		return nil
	})
	if err != nil || resH2.Meta.Trace == nil || resH2.Meta.Trace.Proto != "HTTP/2.0" || string(h2Body) != "HTTP/2.0" {
		t.Fatalf("h2c failed: body=%q trace=%+v err=%v", h2Body, resH2.Meta.Trace, err)
	}

	// 5. ANSI stripping in FormatCertReport and DNSResult.FormatCompact
	certTxt := FormatCertReport(&CertReport{
		Host:       "a:443",
		RemoteAddr: "1.2.3.4:443",
		TLSVersion: "TLS 1.3",
		Chain:      []CertInfo{{Subject: "evil\x1b[31mCN", Issuer: "CA\x1b]0;pwn\x07", NotAfter: "2027-01-01", SANs: []string{"ok\x1b[2J.example"}}},
	})
	if strings.Contains(certTxt, "\x1b") {
		t.Fatalf("FormatCertReport leaked ANSI escape: %q", certTxt)
	}
	dnsTxt := (&DNSResult{Domain: "ex", TXT: []string{"v=spf1 \x1b[31mred"}}).FormatCompact()
	if strings.Contains(dnsTxt, "\x1b") {
		t.Fatalf("DNSResult.FormatCompact leaked ANSI escape: %q", dnsTxt)
	}
}
