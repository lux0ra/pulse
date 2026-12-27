//go:build no_tui

package main

import "errors"

func runTUI(version string) error {
	return errors.New("TUI disabled in this build (compiled with -tags no_tui)")
}
