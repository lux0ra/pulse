package fsutil

import (
	"os"
	"path/filepath"
	"sync"
)

var (
	localLockMu sync.Mutex
	localLocks  = make(map[string]*sync.Mutex)
)

func getLocalLock(path string) *sync.Mutex {
	clean := filepath.Clean(path)
	localLockMu.Lock()
	defer localLockMu.Unlock()
	m := localLocks[clean]
	if m == nil {
		m = &sync.Mutex{}
		localLocks[clean] = m
	}
	return m
}

// AtomicWriteFile writes data to a temporary file in the same directory and atomically renames it into place.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".pulse-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		// On Windows os.Rename may fail if destination exists and is read-only or raced;
		// retry once after removing destination on rename error if destination exists.
		if _, statErr := os.Stat(path); statErr == nil {
			_ = os.Remove(path)
			if err2 := os.Rename(tmpPath, path); err2 == nil {
				cleanup = false
				return nil
			}
		}
		return err
	}
	cleanup = false
	return nil
}
