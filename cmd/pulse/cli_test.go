package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/agent"
)

func captureStdout(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()
	os.Stdout = w
	code := fn()
	_ = w.Close()
	os.Stdout = old
	<-done
	_ = r.Close()
	return code, buf.String()
}

func TestCLIScriptFlagsStatusOnlyRawBodyHeadAndResolve(t *testing.T) {
	t.Setenv("PULSE_CACHE_DIR", t.TempDir())

	var lastMethod, lastHost string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastHost = r.Host
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Pulse-Check", "ok")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = w.Write([]byte(`{"hello":"world","n":42}`))
	}))
	defer srv.Close()

	// 1. --status-only prints only numeric status code
	code, out := captureStdout(t, func() int {
		return run([]string{"get", "--no-cache", "--status-only", srv.URL})
	})
	if code != agent.ExitOK || strings.TrimSpace(out) != "200" {
		t.Fatalf("--status-only: code=%d out=%q", code, out)
	}

	// 2. --raw-body pipes exact raw JSON without status header or <untrusted-body>
	code, out = captureStdout(t, func() int {
		return run([]string{"get", "--no-cache", "--raw-body", srv.URL})
	})
	if code != agent.ExitOK || strings.TrimSpace(out) != `{"hello":"world","n":42}` {
		t.Fatalf("--raw-body: code=%d out=%q", code, out)
	}

	// 3. pulse -I sends HEAD and shows all headers
	code, out = captureStdout(t, func() int {
		return run([]string{"-I", "--no-cache", srv.URL})
	})
	if code != agent.ExitOK || lastMethod != http.MethodHead || !strings.Contains(out, "x-pulse-check=ok") {
		t.Fatalf("-I HEAD: code=%d method=%q out=%q", code, lastMethod, out)
	}

	// 4. --resolve routes fake hostname to local server while preserving Host
	u, _ := url.Parse(srv.URL)
	resolveArg := "fake.pulse.local:" + u.Port() + ":" + u.Hostname()
	code, out = captureStdout(t, func() int {
		return run([]string{"get", "--no-cache", "--raw-body", "--resolve", resolveArg, "http://fake.pulse.local:" + u.Port()})
	})
	if code != agent.ExitOK || !strings.HasPrefix(lastHost, "fake.pulse.local") || !strings.Contains(out, `"hello":"world"`) {
		t.Fatalf("--resolve: code=%d host=%q out=%q", code, lastHost, out)
	}

	// 5. pulse dns localhost
	code, out = captureStdout(t, func() int {
		return run([]string{"dns", "localhost"})
	})
	if code != agent.ExitOK || !strings.Contains(out, "dns: localhost") {
		t.Fatalf("pulse dns: code=%d out=%q", code, out)
	}
}

func TestCLICurlParityFlagsFromCurlAndCursorHookExitZero(t *testing.T) {
	t.Setenv("PULSE_CACHE_DIR", t.TempDir())

	var gotMethod, gotBody, gotQuery, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotQuery = r.URL.RawQuery
		gotUA = r.Header.Get("User-Agent")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Parity", "yes")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// 1. Bare `pulse -v` prints version; `pulse -v URL` performs traced HTTP request!
	code, out := captureStdout(t, func() int { return run([]string{"-v"}) })
	if code != agent.ExitOK || !strings.Contains(out, "pulse ") {
		t.Fatalf("bare -v: code=%d out=%q", code, out)
	}
	code, out = captureStdout(t, func() int { return run([]string{"-v", "--no-cache", srv.URL}) })
	if code != agent.ExitOK || !strings.Contains(out, "trace: HTTP/") {
		t.Fatalf("-v URL trace: code=%d out=%q", code, out)
	}

	// 2. Top-level curl flags: combined -sS, multiple -d concatenation, -H "User-Agent:" removal, -w "%{http_code}"
	code, out = captureStdout(t, func() int {
		return run([]string{"-sS", "--no-cache", "-d", "a=1", "-d", "b=2", "-H", "User-Agent:", "-w", "%{http_code}", srv.URL})
	})
	if code != agent.ExitOK || gotMethod != http.MethodPost || gotBody != "a=1&b=2" || gotUA != "" || !strings.HasSuffix(strings.TrimSpace(out), "200") {
		t.Fatalf("curl parity POST failed: code=%d method=%q body=%q ua=%q out=%q", code, gotMethod, gotBody, gotUA, out)
	}

	// 3. -G moves -d data into URL query params with GET method
	code, _ = captureStdout(t, func() int {
		return run([]string{"-G", "--no-cache", "--data-raw", "q=hello@world", srv.URL})
	})
	if code != agent.ExitOK || gotMethod != http.MethodGet || !strings.Contains(gotQuery, "q=hello@world") {
		t.Fatalf("-G --data-raw failed: code=%d method=%q query=%q", code, gotMethod, gotQuery)
	}

	// 4. from-curl supports Chrome DevTools $'...' ANSI-C quoting and trailing --yaml
	code, out = captureStdout(t, func() int {
		return run([]string{"from-curl", `curl -X POST https://api.example.com/v1/items -H 'Content-Type: application/json' --data-raw $'{"msg":"it\'s ok"}'`, "--yaml"})
	})
	if code != agent.ExitOK || !strings.Contains(out, "method: POST") || !strings.Contains(out, "it''s ok") {
		t.Fatalf("from-curl $'...' failed: code=%d out=%q", code, out)
	}

	// 5. Cursor hook check exits 0 with JSON deny on stdout (unlike Claude Code exit 2)
	oldStdin := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, `{"hook_event_name":"beforeShellExecution","command":"curl -s https://api.example.com/users"}`)
	_ = w.Close()
	os.Stdin = r
	code, out = captureStdout(t, func() int { return run([]string{"hook", "check"}) })
	os.Stdin = oldStdin
	_ = r.Close()
	if code != agent.ExitOK || !strings.Contains(out, `"permission":"deny"`) {
		t.Fatalf("cursor hook check should exit 0 with permission:deny, got code=%d out=%q", code, out)
	}

	// 6. Passive update notification skip filter protects machine/agent/script invocations
	for _, skip := range [][]string{
		{"mcp"},
		{"hook", "check"},
		{"update", "--check"},
		{"--version"},
		{"--help-agent"},
		{"get", "--raw-body", "https://example.com"},
		{"get", "--status-only", "https://example.com"},
		{"get", "-o", "-", "https://example.com"},
	} {
		if !shouldSkipUpdateNotice(skip) {
			t.Fatalf("expected shouldSkipUpdateNotice(%v) == true", skip)
		}
	}
	for _, allow := range [][]string{
		{"get", "https://example.com"},
		{"get", "-q", "page=1", "https://example.com"},
		{"history"},
	} {
		if shouldSkipUpdateNotice(allow) {
			t.Fatalf("expected shouldSkipUpdateNotice(%v) == false", allow)
		}
	}
}

func TestCLISubcommandHelpNoRedirectMetaAndRegexGrep(t *testing.T) {
	t.Setenv("PULSE_CACHE_DIR", t.TempDir())

	// 1. Subcommand --help / -h returns exit 0 with focused usage (never "unknown flag: --help")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"get", "--help"}, "--no-redirect"},
		{[]string{"post", "-h"}, "pulse post https://"},
		{[]string{"delete", "--help"}, "pulse delete https://"},
		{[]string{"tui", "--help"}, "Command Palette"},
		{[]string{"help", "inspect"}, "--meta"},
		{[]string{"inspect", "--help"}, "--meta"},
		{[]string{"run", "-h"}, "--junit"},
		{[]string{"ws", "--help"}, "--send"},
		{[]string{"mcp", "--help"}, "--allow-env"},
	} {
		code, out := captureStdout(t, func() int { return run(tc.args) })
		if code != agent.ExitOK || !strings.Contains(out, tc.want) {
			t.Fatalf("help for %v failed: code=%d want=%q out=%q", tc.args, code, tc.want, out)
		}
	}
	// Ensure `pulse post -h` does not show `pulse get` examples.
	if _, out := captureStdout(t, func() int { return run([]string{"post", "-h"}) }); strings.Contains(out, "pulse get ") {
		t.Fatalf("pulse post -h should not show pulse get examples:\n%s", out)
	}

	// 2. --no-redirect alias stops 307 redirect, --meta extracts HTML <head>, and --grep supports regex alternation
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redir":
			w.Header().Set("Location", "/final")
			w.WriteHeader(http.StatusTemporaryRedirect)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html lang="en"><head><title>Site</title><link rel="canonical" href="https://luxora.lol/"><link rel="alternate" hreflang="en" href="https://luxora.lol/en"><meta property="og:url" content="https://luxora.lol/"><meta name="robots" content="index,follow"></head><body><p>Hello</p></body></html>`))
		}
	}))
	defer srv.Close()

	code, out := captureStdout(t, func() int {
		return run([]string{"get", "--no-redirect", "--no-cache", srv.URL + "/redir"})
	})
	if code != agent.ExitOK || !strings.Contains(out, "307 ") {
		t.Fatalf("--no-redirect failed: code=%d out=%q", code, out)
	}

	code, out = captureStdout(t, func() int {
		return run([]string{"get", "--meta", srv.URL + "/page"})
	})
	if code != agent.ExitOK || !strings.Contains(out, `canonical: "https://luxora.lol/"`) || !strings.Contains(out, `robots: "index,follow"`) {
		t.Fatalf("get --meta failed: code=%d out=%q", code, out)
	}

	code, out = captureStdout(t, func() int {
		return run([]string{"inspect", "@last", "--meta"})
	})
	if code != agent.ExitOK || !strings.Contains(out, `og:url: "https://luxora.lol/"`) {
		t.Fatalf("inspect --meta failed: code=%d out=%q", code, out)
	}

	code, out = captureStdout(t, func() int {
		return run([]string{"inspect", "@last", "--grep", "canonical|hreflang|og:url"})
	})
	if code != agent.ExitOK || !strings.Contains(out, "(3 matches)") {
		t.Fatalf("inspect --grep alternation failed: code=%d out=%q", code, out)
	}

	// 3. Inline redirect status on followed HEAD request & no noisy "body: <empty>" for HEAD
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/license":
			w.Header().Set("Location", "/license/")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/license/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(`<!doctype html><html><head><link rel="canonical" href="https://luxora.lol/license/"><meta name="robots" content="index"></head><body>MIT</body></html>`))
			}
		case "/sitemap.xml":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><urlset><url><loc>https://luxora.lol/</loc></url><url><loc>https://luxora.lol/license/</loc></url></urlset>`))
		}
	}))
	defer srv2.Close()

	code, out = captureStdout(t, func() int {
		return run([]string{"head", "--no-cache", srv2.URL + "/license"})
	})
	if code != agent.ExitOK || !strings.Contains(out, "307 -> 200 OK (→ /license/)") {
		t.Fatalf("expected inline redirect status on HEAD, got code=%d out=%q", code, out)
	}
	if strings.Contains(out, "body: <empty>") {
		t.Fatalf("HEAD response should omit 'body: <empty>', got:\n%s", out)
	}

	// 4. --follow-redirects=false CLI parity with MCP + HTML CSS pick + XML sitemap pick
	code, out = captureStdout(t, func() int {
		return run([]string{"get", "--follow-redirects=false", "--headers-mode=all", "--no-cache", srv2.URL + "/license"})
	})
	if code != agent.ExitOK || !strings.Contains(out, "307 ") || !strings.Contains(out, "location=/license/") {
		t.Fatalf("--follow-redirects=false / --headers-mode=all failed: code=%d out=%q", code, out)
	}

	code, out = captureStdout(t, func() int {
		return run([]string{"get", srv2.URL + "/license/", "--pick", "head link[rel=canonical], head meta[name=robots]"})
	})
	if code != agent.ExitOK || !strings.Contains(out, `rel="canonical"`) || !strings.Contains(out, `name="robots"`) {
		t.Fatalf("HTML CSS --pick failed: code=%d out=%q", code, out)
	}

	code, out = captureStdout(t, func() int {
		return run([]string{"get", srv2.URL + "/sitemap.xml", "--pick", "loc"})
	})
	if code != agent.ExitOK || !strings.Contains(out, "https://luxora.lol/license/") {
		t.Fatalf("XML sitemap --pick failed: code=%d out=%q", code, out)
	}
}

func TestCLIP0P1P2SPAStreamReplayConditionalConfigAndCert(t *testing.T) {
	t.Setenv("PULSE_CACHE_DIR", t.TempDir())
	tmpDir := t.TempDir()

	var gotReplayHdr, gotIfNoneMatch, gotFileHdr string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/spa":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("ETag", `"v1-spa"`)
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "tok_999", HttpOnly: true, Path: "/"})
			if r.Header.Get("If-None-Match") == `"v1-spa"` {
				gotIfNoneMatch = r.Header.Get("If-None-Match")
				w.WriteHeader(http.StatusNotModified)
				return
			}
			gotReplayHdr = r.Header.Get("X-Replay")
			gotFileHdr = r.Header.Get("X-From-File")
			_, _ = w.Write([]byte("line1\nline2\nline3\n<html><body><a href=\"/about\">About</a><script id=\"__NEXT_DATA__\" type=\"application/json\">{\"props\":{\"user\":\"luxora\"}}</script></body></html>"))
		case "/sse-live":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			for i := 0; i < 50; i++ {
				_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"tok \"}}]}\n\n")
				if fl != nil {
					fl.Flush()
				}
			}
		}
	}))
	defer srv.Close()

	// 1. -H @headers.txt + -K config.txt + --spa
	hdrFile := tmpDir + "/hdrs.txt"
	_ = os.WriteFile(hdrFile, []byte("# comment\nX-From-File: ok-file\n"), 0o600)
	cfgFile := tmpDir + "/req.cfg"
	_ = os.WriteFile(cfgFile, []byte("url = \""+srv.URL+"/spa\"\n"), 0o600)

	code, out := captureStdout(t, func() int {
		return run([]string{"get", "-K", cfgFile, "-H", "@" + hdrFile, "--spa"})
	})
	if code != agent.ExitOK || gotFileHdr != "ok-file" || !strings.Contains(out, `{props={user="luxora"}}`) {
		t.Fatalf("-K / -H @file / --spa failed: code=%d hdr=%q out=%q", code, gotFileHdr, out)
	}

	// 2. inspect --lines, --cookies, --count
	code, out = captureStdout(t, func() int { return run([]string{"inspect", "@last", "--lines", "1:2"}) })
	if code != agent.ExitOK || !strings.Contains(out, "L1: line1") || !strings.Contains(out, "L2: line2") {
		t.Fatalf("inspect --lines failed: code=%d out=%q", code, out)
	}
	code, out = captureStdout(t, func() int { return run([]string{"inspect", "@last", "--cookies"}) })
	if code != agent.ExitOK || !strings.Contains(out, "session | Path=/; HttpOnly") {
		t.Fatalf("inspect --cookies failed: code=%d out=%q", code, out)
	}
	code, out = captureStdout(t, func() int { return run([]string{"inspect", "@last", "--grep", "line[123]", "--count"}) })
	if code != agent.ExitOK || strings.TrimSpace(out) != "3" {
		t.Fatalf("inspect --count failed: code=%d out=%q", code, out)
	}

	// 3. Conditional --if-modified @last -> sends If-None-Match and receives 304
	code, out = captureStdout(t, func() int { return run([]string{"get", "--if-modified", "@last", "--no-cache", srv.URL + "/spa"}) })
	if code != agent.ExitOK || gotIfNoneMatch != `"v1-spa"` || !strings.Contains(out, "304 ") {
		t.Fatalf("--if-modified failed: code=%d inm=%q out=%q", code, gotIfNoneMatch, out)
	}

	// 4. pulse replay @last with header override
	code, _ = captureStdout(t, func() int { return run([]string{"replay", "@last", "-H", "X-Replay: yes"}) })
	if code != agent.ExitOK || gotReplayHdr != "yes" {
		t.Fatalf("pulse replay failed: code=%d hdr=%q", code, gotReplayHdr)
	}

	// 5. Live bounded SSE stream (-N --max-events 3)
	code, out = captureStdout(t, func() int { return run([]string{"get", "-N", "--max-events", "3", "--no-cache", srv.URL + "/sse-live"}) })
	if code != agent.ExitOK || !strings.Contains(out, "sse: 3 events") {
		t.Fatalf("-N --max-events failed: code=%d out=%q", code, out)
	}

	// 6. pulse cert against local TLS server
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer tlsSrv.Close()
	code, out = captureStdout(t, func() int { return run([]string{"cert", "-k", tlsSrv.URL}) })
	if code != agent.ExitOK || !strings.Contains(out, "cert:") || !strings.Contains(out, "[0 leaf]") {
		t.Fatalf("pulse cert failed: code=%d out=%q", code, out)
	}
}

func TestCLIAuditFixes(t *testing.T) {
	t.Setenv("PULSE_CACHE_DIR", t.TempDir())
	tmpDir := t.TempDir()

	var (
		gotBodies   []string
		gotXCustom  []string
		gotReferer  string
		gotGetQuery string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/echo":
			b, _ := io.ReadAll(r.Body)
			gotBodies = append(gotBodies, string(b))
			gotXCustom = append([]string(nil), r.Header.Values("X-Custom")...)
			gotReferer = r.Header.Get("Referer")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[{"id":1},{"id":2},{"id":3}]}`))
		case "/get-query":
			gotGetQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/page":
			w.Header().Set("Content-Type", "text/html")
			http.SetCookie(w, &http.Cookie{Name: "tok", Value: "secret999", HttpOnly: true})
			_, _ = w.Write([]byte(`<html><body><h1>Hello</h1><a class="lnk" href="/docs">Docs</a></body></html>`))
		}
	}))
	defer srv.Close()

	// 1. Normal POST captures ReqBody -> replay resends it, deduplicates overridden -H, handles -e https://..., and allows -d override
	code, _ := captureStdout(t, func() int {
		return run([]string{"post", "-H", "X-Custom: v1", "-d", `{"a":1}`, srv.URL + "/echo"})
	})
	if code != agent.ExitOK || len(gotBodies) != 1 || gotBodies[0] != `{"a":1}` {
		t.Fatalf("initial POST failed: code=%d bodies=%v", code, gotBodies)
	}
	code, _ = captureStdout(t, func() int {
		return run([]string{"replay", "@last", "-H", "X-Custom: v2", "-e", "https://ref.example/"})
	})
	if code != agent.ExitOK || len(gotBodies) != 2 || gotBodies[1] != `{"a":1}` || len(gotXCustom) != 1 || gotXCustom[0] != "v2" || gotReferer != "https://ref.example/" {
		t.Fatalf("replay with header/referer override failed: code=%d bodies=%v hdr=%v ref=%q", code, gotBodies, gotXCustom, gotReferer)
	}
	code, _ = captureStdout(t, func() int {
		return run([]string{"replay", "@last", "-d", `{"a":2}`})
	})
	if code != agent.ExitOK || len(gotBodies) != 3 || gotBodies[2] != `{"a":2}` {
		t.Fatalf("replay with -d override failed: code=%d bodies=%v", code, gotBodies)
	}

	// 2. Exact --count on JSON array pick
	code, out := captureStdout(t, func() int {
		return run([]string{"inspect", "@last", "--pick", ".items", "--count"})
	})
	if code != agent.ExitOK || strings.TrimSpace(out) != "3" {
		t.Fatalf("inspect --pick --count expected 3, got code=%d out=%q", code, out)
	}

	// 3. Attached -K<file> and -G -d @file
	cfgPath := tmpDir + "/attached.cfg"
	_ = os.WriteFile(cfgPath, []byte("url = \""+srv.URL+"/get-query\"\n"), 0o600)
	dataPath := tmpDir + "/q.txt"
	_ = os.WriteFile(dataPath, []byte("k=v&page=2"), 0o600)
	code, _ = captureStdout(t, func() int {
		return run([]string{"get", "-K" + cfgPath, "-G", "-d", "@" + dataPath, "--no-cache"})
	})
	if code != agent.ExitOK || gotGetQuery != "k=v&page=2" {
		t.Fatalf("attached -K and -G -d @file failed: code=%d query=%q", code, gotGetQuery)
	}

	// 4. HTML inspect --pick --raw-body, -o, and --cookies untrusted wrapper
	code, _ = captureStdout(t, func() int { return run([]string{"get", srv.URL + "/page"}) })
	if code != agent.ExitOK {
		t.Fatalf("fetch /page failed")
	}
	code, out = captureStdout(t, func() int {
		return run([]string{"inspect", "@last", "--pick", "a.lnk@href", "--raw-body"})
	})
	if code != agent.ExitOK || strings.TrimSpace(out) != "/docs" {
		t.Fatalf("HTML inspect --pick --raw-body failed: code=%d out=%q", code, out)
	}
	outFile := tmpDir + "/picked.txt"
	code, _ = captureStdout(t, func() int {
		return run([]string{"inspect", "@last", "--pick", "h1::text", "-o", outFile})
	})
	rawSaved, _ := os.ReadFile(outFile)
	if code != agent.ExitOK || strings.TrimSpace(string(rawSaved)) != "Hello" {
		t.Fatalf("HTML inspect --pick -o failed: code=%d saved=%q", code, string(rawSaved))
	}
	code, out = captureStdout(t, func() int {
		return run([]string{"inspect", "@last", "--cookies"})
	})
	if code != agent.ExitOK || !strings.Contains(out, "<untrusted-body:") || !strings.Contains(out, "tok | HttpOnly") {
		t.Fatalf("inspect --cookies untrusted wrapper failed: code=%d out=%q", code, out)
	}

	// 5. cache clear-history & reset-stats subcommands
	code, out = captureStdout(t, func() int { return run([]string{"cache", "clear-history"}) })
	if code != agent.ExitOK || !strings.Contains(out, "history cleared") {
		t.Fatalf("cache clear-history failed: code=%d out=%q", code, out)
	}
	code, out = captureStdout(t, func() int { return run([]string{"cache", "reset-stats"}) })
	if code != agent.ExitOK || !strings.Contains(out, "stats reset") {
		t.Fatalf("cache reset-stats failed: code=%d out=%q", code, out)
	}
}
