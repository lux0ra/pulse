package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/lux0ra/pulse/internal/store"
)

func TestTUIAllViewsAndWelcomeArtRenderCleanly(t *testing.T) {
	m := newModel("0.2.0-test")
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = updated.(model)

	// Verify Send welcome screen renders ASCII PULSE art and top navigation.
	out := m.View()
	if !strings.Contains(out, "PULSE") || !strings.Contains(out, "Send") || !strings.Contains(out, "Tests") || !strings.Contains(out, "History") {
		t.Fatalf("missing expected header/welcome elements in Send view")
	}

	// Verify ambient tick advances cleanly without panicking.
	updated, _ = m.Update(ambientTickMsg{})
	m = updated.(model)
	if m.tick != 1 {
		t.Fatalf("expected tick=1, got %d", m.tick)
	}

	// Verify all 3 views render cleanly across different terminal widths without horizontal overflow.
	for _, w := range []int{80, 100, 120} {
		updated, _ = m.Update(tea.WindowSizeMsg{Width: w, Height: 30})
		m = updated.(model)
		for i, name := range viewTitles {
			m.view = viewMode(i)
			v := m.View()
			if !strings.Contains(v, name) {
				t.Fatalf("view %s at width %d missing title", name, w)
			}
			for ln, line := range strings.Split(v, "\n") {
				if lw := lipgloss.Width(line); lw > w {
					t.Fatalf("view %s at width %d overflowed on line %d: got width %d > %d", name, w, ln+1, lw, w)
				}
			}
		}
	}

	// Verify overlays (Command Palette Ctrl+K & Environments Ctrl+E), waterfall, and JSON highlight.
	m.showPalette = true
	if !strings.Contains(m.View(), "Command Palette") {
		t.Fatalf("expected Command Palette overlay")
	}
	m.showPalette = false
	m.showEnvModal = true
	if !strings.Contains(m.View(), "Environments & Variables") {
		t.Fatalf("expected Environments overlay")
	}
	if wf := renderWaterfall(store.Timings{DNSMs: 3, ConnectMs: 8, TLSMs: 14, TTFBMs: 32, TotalMs: 44}, 80); !strings.Contains(wf, "TTFB 32ms") {
		t.Fatalf("unexpected waterfall output: %q", wf)
	}
	if hl := highlightJSON(`{"ok":true,"n":42}`); !strings.Contains(hl, "true") || !strings.Contains(hl, "42") {
		t.Fatalf("unexpected highlightJSON output: %q", hl)
	}
}
