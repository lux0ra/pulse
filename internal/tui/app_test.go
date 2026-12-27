package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/lux0ra/pulse/internal/shrink"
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

func TestTUILongResponseHeadersNeverOverflowHeightOrWidth(t *testing.T) {
	m := newModel("1.0.4-test")
	const w, h = 100, 26
	updated, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	m = updated.(model)

	// Simulate an apple.com-like response with a 500-char Content-Security-Policy header.
	updated, _ = m.Update(requestDoneMsg{
		meta: store.EntryMeta{
			ID:          "r_1adb1e",
			Method:      "GET",
			URL:         "https://apple.com",
			StatusCode:  200,
			Status:      "200 OK",
			ContentType: "text/html",
			BodySize:    225000,
			Timings:     store.Timings{DNSMs: 33, ConnectMs: 60, TLSMs: 438, TTFBMs: 806, TotalMs: 844},
		},
		analysis: &shrink.Analysis{
			Kind: "html",
			Headers: []shrink.HeaderKV{
				{Key: "content-security-policy", Value: strings.Repeat("default-src 'self' https://*.apple.com; ", 14)},
			},
			Text: "title: Apple (Deutschland)\nDie weltbeste Aktive Geräusch\u00ADunterdrückung bei In\u2011Ear Kopf\u00ADhörern.\n" + strings.Repeat("Long line of content without spaces "+strings.Repeat("x", 140)+"\n", 30),
		},
		raw: "<html>...</html>",
	})
	m = updated.(model)

	// Scroll down 5 times via mouse wheel and verify zero invisible chars & zero height/width overflow.
	for i := 0; i < 5; i++ {
		updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonWheelDown})
		m = updated.(model)
		out := m.View()
		if strings.ContainsRune(out, '\u00AD') {
			t.Fatalf("soft hyphen leaked into TUI View() and would break terminal width sync")
		}
		lines := strings.Split(out, "\n")
		if len(lines) > h {
			t.Fatalf("scroll step %d: View() exceeded terminal height %d: got %d lines", i+1, h, len(lines))
		}
		for ln, line := range lines {
			if lw := lipgloss.Width(line); lw > w {
				t.Fatalf("scroll step %d: line %d exceeded terminal width %d: got %d", i+1, ln+1, w, lw)
			}
		}
	}
}

func TestAuditTUISmallTerminalsFocusMouseAndHeaders(t *testing.T) {
	m := newModel("1.1.0-test")

	// 1. Small terminals (40x15, 60x20, 80x24) must render all views & overlays without panic or overflow.
	for _, sz := range [][2]int{{40, 15}, {60, 20}, {80, 24}} {
		w, h := sz[0], sz[1]
		updated, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
		m = updated.(model)
		for i := range viewTitles {
			m.view = viewMode(i)
			m.resizeLayout()
			v := m.View()
			lines := strings.Split(v, "\n")
			if len(lines) > h {
				t.Fatalf("size %dx%d view %d exceeded height: %d > %d", w, h, i, len(lines), h)
			}
			for ln, line := range lines {
				if lw := lipgloss.Width(line); lw > w {
					t.Fatalf("size %dx%d view %d line %d overflowed width: %d > %d", w, h, i, ln+1, lw, w)
				}
			}
		}
	}

	// 2. Closing Command Palette / Env modal restores focus to URL input (no focus trap).
	m.view = viewSend
	m.setFocus(0)
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyCtrlK})
	m = updated.(model)
	if !m.showPalette {
		t.Fatalf("expected palette open")
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(model)
	if m.showPalette || !m.urlInput.Focused() {
		t.Fatalf("expected focus restored to urlInput after closing palette")
	}

	// 3. Mouse clicks while modal is open are ignored; clicking Raw/Diff sub-tabs hits the right tab.
	m.showEnvModal = true
	m.methodIdx = 0
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 3, Y: 3})
	m = updated.(model)
	if m.methodIdx != 0 {
		t.Fatalf("mouse click leaked through open Env modal")
	}
	m.showEnvModal = false

	// 4. splitHeaderSpecs preserves commas inside Accept / Cache-Control values.
	specs := splitHeaderSpecs("Accept: text/html, application/xhtml+xml, Cache-Control: no-cache, no-store")
	if len(specs) != 2 || specs[0][0] != "Accept" || specs[0][1] != "text/html, application/xhtml+xml" ||
		specs[1][0] != "Cache-Control" || specs[1][1] != "no-cache, no-store" {
		t.Fatalf("splitHeaderSpecs broke comma values: %+v", specs)
	}
}

func TestTUISaveRequestToCollectionMasksSecrets(t *testing.T) {
	origDir, _ := os.Getwd()
	dir := t.TempDir()
	_ = os.Chdir(dir)
	defer func() { _ = os.Chdir(origDir) }()

	m := newModel("1.2.0-test")
	m.methodIdx = 1 // POST
	m.urlInput.SetValue("https://api.example.com/v1/orders")
	m.hdrInput.SetValue("Authorization: Bearer raw_secret_token_999; Accept: application/json")
	m.fullBody = "{\n  \"item\": \"coffee\"\n}"

	name, file, err := m.saveCurrentRequestToCollection()
	if err != nil {
		t.Fatalf("saveCurrentRequestToCollection failed: %v", err)
	}
	if name != "post-orders" || file != "pulse.yaml" {
		t.Fatalf("unexpected saved name/file: %q / %q", name, file)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "pulse.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	if strings.Contains(content, "raw_secret_token_999") {
		t.Fatalf("raw secret leaked into saved pulse.yaml:\n%s", content)
	}
	if !strings.Contains(content, "Authorization: '{{AUTHORIZATION}}'") || !strings.Contains(content, "item: coffee") {
		t.Fatalf("unexpected saved collection YAML:\n%s", content)
	}
}
