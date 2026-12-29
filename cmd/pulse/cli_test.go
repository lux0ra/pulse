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
	os.Stdout = w
	code := fn()
	_ = w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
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
