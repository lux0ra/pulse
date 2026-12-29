//go:build !windows

package fsutil

import (
	"os"
	"path/filepath"
	"syscall"
)

// WithFileLock acquires an exclusive advisory OS file lock on lockPath for the duration of fn.
func WithFileLock(lockPath string, fn func() error) error {
	lm := getLocalLock(lockPath)
	lm.Lock()
	defer lm.Unlock()
	if dir := filepath.Dir(lockPath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		// Best-effort fallback if lock file cannot be opened.
		return fn()
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fn()
	}
	defer func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}()
	return fn()
}
