package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/store"
)

func TestCmdInspectOutputAndPretty(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv("PULSE_CACHE_DIR", cacheDir)

	st, err := store.Open(cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := st.BeginWrite(nil)
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"status":"ok","data":[{"id":1,"platinum":45},{"id":2,"platinum":50}]}`
	_, _ = ws.Write([]byte(payload))
	if _, err := ws.Commit(store.EntryMeta{
		Method:      "GET",
		URL:         "https://api.example.com/orders",
		StatusCode:  200,
		Status:      "200 OK",
		ContentType: "application/json",
	}); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()

	// 1. Export full raw body offline via -o
	fullOut := filepath.Join(outDir, "orders.json")
	if code := cmdInspect([]string{"@last", "-o", fullOut}); code != agent.ExitOK {
		t.Fatalf("inspect -o exited %d", code)
	}
	b, err := os.ReadFile(fullOut)
	if err != nil || string(b) != payload {
		t.Fatalf("unexpected full export (err=%v): %q", err, string(b))
	}

	// 2. Export picked field (`data` without leading dot!) offline via --pick data -o data.json --pretty
	pickOut := filepath.Join(outDir, "data.json")
	if code := cmdInspect([]string{"@last", "--pick", "data", "-o", pickOut, "--pretty"}); code != agent.ExitOK {
		t.Fatalf("inspect --pick data -o exited %d", code)
	}
	pb, err := os.ReadFile(pickOut)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pb), "\n  {") {
		t.Fatalf("expected pretty-printed JSON with newlines, got:\n%s", pb)
	}
	var parsed []map[string]any
	if err := json.Unmarshal(pb, &parsed); err != nil || len(parsed) != 2 {
		t.Fatalf("expected valid 2-item JSON array in %s, err=%v content=%s", pickOut, err, pb)
	}
}
