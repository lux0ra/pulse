package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	st, err := store.Open(filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer("1.0.1-test", st)
	outFile := filepath.Join(dir, "resp.json")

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
