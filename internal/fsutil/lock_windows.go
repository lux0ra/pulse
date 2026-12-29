//go:build windows

package fsutil

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// WithFileLock acquires an exclusive OS file lock on lockPath for the duration of fn.
func WithFileLock(lockPath string, fn func() error) error {
	lm := getLocalLock(lockPath)
	lm.Lock()
	defer lm.Unlock()
	if dir := filepath.Dir(lockPath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fn()
	}
	defer f.Close()
	var ol windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		return fn()
	}
	defer func() {
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	}()
	return fn()
}
