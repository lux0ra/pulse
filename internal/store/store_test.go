package store

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lux0ra/pulse/internal/security"
)

func TestStoreStreamWriteResolveAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	red := security.NewRedactor()
	red.Register("SECRET_TOKEN", "very_secret_token_999")

	// Write first entry
	ws1, err := st.BeginWrite(red)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ws1.Write([]byte(`{"ok":true,"echo":"very_secret_token_999"}`))
	meta1, err := ws1.Commit(EntryMeta{Method: "GET", URL: "http://example.test/1", StatusCode: 200})
	if err != nil {
		t.Fatal(err)
	}

	// Write second entry
	ws2, err := st.BeginWrite(red)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ws2.Write([]byte(`{"ok":true,"n":2}`))
	meta2, err := ws2.Commit(EntryMeta{Method: "GET", URL: "http://example.test/2", StatusCode: 200})
	if err != nil {
		t.Fatal(err)
	}

	// Resolve @last and @prev
	last, err := st.Resolve("@last")
	if err != nil || last.ID != meta2.ID {
		t.Fatalf("expected @last=%s, got %+v (err=%v)", meta2.ID, last, err)
	}
	prev, err := st.Resolve("@prev")
	if err != nil || prev.ID != meta1.ID {
		t.Fatalf("expected @prev=%s, got %+v (err=%v)", meta1.ID, prev, err)
	}

	// Verify secret was scrubbed before hitting disk!
	f, _, err := st.OpenBody("@prev")
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(f)
	_ = f.Close()
	if strings.Contains(string(bodyBytes), "very_secret_token_999") {
		t.Fatalf("secret written to disk cache unredacted: %s", bodyBytes)
	}

	// Verify 0600 file permissions (POSIX only; Windows NTFS reports 0666).
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, meta1.ID+".body"))
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("expected 0600 perms, got %o", perm)
		}
	}
}

func TestSplitHistoryAndStatsResetAndSchemaDedup(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "cache"))
	if err != nil {
		t.Fatal(err)
	}
	st.RecordSavings(1000, 50)
	ws, _ := st.BeginWrite(security.NewRedactor())
	_, _ = ws.Write([]byte(`{"ok":true}`))
	_, _ = ws.Commit(EntryMeta{Method: "GET", URL: "http://x.test/a", StatusCode: 200})

	// ClearHistory preserves stats
	if err := st.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	if list, _ := st.List(10); len(list) != 0 {
		t.Fatalf("expected empty history after ClearHistory, got %d", len(list))
	}
	if ts := st.ReadStats(); ts.SavedTokens() != 950 {
		t.Fatalf("expected stats preserved (950), got %+v", ts)
	}

	// ResetStats resets stats without touching new history
	ws2, _ := st.BeginWrite(security.NewRedactor())
	_, _ = ws2.Write([]byte(`{"ok":true}`))
	_, _ = ws2.Commit(EntryMeta{Method: "GET", URL: "http://x.test/b", StatusCode: 200})
	if err := st.ResetStats(); err != nil {
		t.Fatal(err)
	}
	if ts := st.ReadStats(); ts.Requests != 0 {
		t.Fatalf("expected reset stats, got %+v", ts)
	}
	if list, _ := st.List(10); len(list) != 1 {
		t.Fatalf("expected history preserved after ResetStats, got %d", len(list))
	}

	// Schema dedup
	same1, id1 := st.CheckSchemaSeen("GET:/users", "{id:int}")
	same2, id2 := st.CheckSchemaSeen("GET:/users", "{id:int}")
	same3, _ := st.CheckSchemaSeen("GET:/users", "{id:str}")
	if same1 || !same2 || same3 || id1 != id2 {
		t.Fatalf("unexpected schema dedup: s1=%v s2=%v s3=%v id1=%s id2=%s", same1, same2, same3, id1, id2)
	}
}

func TestAuditStoreConcurrencyPathTraversalAndReRedact(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent BeginWrite + Commit from 20 goroutines must not corrupt index.json.
	errCh := make(chan error, 20)
	for i := 0; i < 20; i++ {
		go func() {
			ws, err := st.BeginWrite(security.NewRedactor())
			if err != nil {
				errCh <- err
				return
			}
			_, _ = ws.Write([]byte(`{"ok":true}`))
			_, err = ws.Commit(EntryMeta{Method: "GET", URL: "https://example.test/ok", StatusCode: 200})
			errCh <- err
		}()
	}
	for i := 0; i < 20; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent commit failed: %v", err)
		}
	}
	list, err := st.List(50)
	if err != nil || len(list) != 20 {
		t.Fatalf("expected 20 entries after concurrent commits, got %d (err=%v)", len(list), err)
	}

	// 2. Tampered meta.ID attempting path traversal is rejected.
	tamperedID := "r_deadbeef1234"
	if err := os.WriteFile(filepath.Join(dir, tamperedID+".meta.json"), []byte(`{"id":"../../etc/passwd"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.OpenBody(tamperedID); err == nil {
		t.Fatalf("expected tampered meta.ID traversal to be rejected")
	}

	// 3. ReRedactBody scrubs newly discovered secret from disk cache.
	ws, _ := st.BeginWrite(security.NewRedactor())
	_, _ = ws.Write([]byte(`{"token":"newly_discovered_secret_777"}`))
	meta, err := ws.Commit(EntryMeta{Method: "POST", URL: "https://example.test/login", StatusCode: 200})
	if err != nil {
		t.Fatal(err)
	}
	red := security.NewRedactor()
	red.Register("TOKEN", "newly_discovered_secret_777")
	if err := st.ReRedactBody(meta.ID, red); err != nil {
		t.Fatalf("ReRedactBody: %v", err)
	}
	f, _, err := st.OpenBody(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	_ = f.Close()
	if strings.Contains(string(b), "newly_discovered_secret_777") {
		t.Fatalf("ReRedactBody left secret on disk: %s", b)
	}
}
