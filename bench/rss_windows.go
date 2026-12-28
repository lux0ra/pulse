//go:build windows

package main

import "os"

func extractPeakRSSMB(_ *os.ProcessState) float64 {
	return 0
}
