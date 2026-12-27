//go:build !no_tui

package main

import "github.com/lux0ra/pulse/internal/tui"

func runTUI(version string) error {
	return tui.Run(version)
}
