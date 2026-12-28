//go:build !windows

package main

import (
	"os"
	"runtime"
	"syscall"
)

func extractPeakRSSMB(ps *os.ProcessState) float64 {
	if ps == nil {
		return 0
	}
	if ru, ok := ps.SysUsage().(*syscall.Rusage); ok {
		if runtime.GOOS == "darwin" {
			return float64(ru.Maxrss) / (1024 * 1024)
		}
		return float64(ru.Maxrss) / 1024.0
	}
	return 0
}
