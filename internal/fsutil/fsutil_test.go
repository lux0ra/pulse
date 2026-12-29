package fsutil

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestAtomicWriteFileAndLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "file.txt")
	if err := AtomicWriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("AtomicWriteFile: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "hello" {
		t.Fatalf("got %q, err=%v", got, err)
	}

	lockPath := filepath.Join(dir, ".lock")
	var wg sync.WaitGroup
	counter := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = WithFileLock(lockPath, func() error {
				counter++
				return nil
			})
		}()
	}
	wg.Wait()
	if counter != 8 {
		t.Fatalf("expected 8 locked calls, got %d", counter)
	}
}
