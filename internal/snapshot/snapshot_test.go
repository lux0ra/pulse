package snapshot

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotSaveCheckAndDriftDetection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snapshots.json")
	st, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	ok, msg, err := st.Check("GET:/users", "{id:int, name:str}", false)
	if err != nil || !ok || !strings.Contains(msg, "SNAPSHOT SAVED") {
		t.Fatalf("expected save ok, got ok=%v msg=%q err=%v", ok, msg, err)
	}

	// Reload from disk and verify exact match passes.
	st2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	ok, msg, err = st2.Check("GET:/users", "{id:int, name:str}", false)
	if err != nil || !ok || !strings.Contains(msg, "SNAPSHOT OK") {
		t.Fatalf("expected snapshot ok, got ok=%v msg=%q err=%v", ok, msg, err)
	}

	// Breaking change should report SCHEMA DRIFT and ok=false.
	ok, msg, err = st2.Check("GET:/users", "{id:str, name:str}", false)
	if err != nil || ok || !strings.Contains(msg, "SCHEMA DRIFT") {
		t.Fatalf("expected schema drift, got ok=%v msg=%q err=%v", ok, msg, err)
	}
}
