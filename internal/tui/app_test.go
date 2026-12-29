package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
	"github.com/lux0ra/pulse/internal/update"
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
	if !strings.Contains(content, "Authorization: Bearer {{BEARER_TOKEN}}") || !strings.Contains(content, "item: coffee") {
		t.Fatalf("unexpected saved collection YAML:\n%s", content)
	}

	// Verify YAML comment preservation & in-place update when editing an existing step.
	commented := "# Top collection comment\nname: My Suite\nbase_url: https://api.example.com\nrequests:\n  # Keep this comment!\n  - name: get-users\n    method: GET\n    url: '{{base_url}}/users'\n    assert:\n      status: 200\n"
	if err := os.WriteFile(filepath.Join(dir, "pulse.yaml"), []byte(commented), 0o600); err != nil {
		t.Fatal(err)
	}
	m.loadCollections()
	m.colIdx = 0
	m.stepIdx = 0
	m.loadSelectedTestIntoSend()
	if m.urlInput.Value() != "{{base_url}}/users" {
		t.Fatalf("loadSelectedTestIntoSend mangled template URL: %q", m.urlInput.Value())
	}
	m.urlInput.SetValue("{{base_url}}/users?active=true")
	savedName, _, err := m.saveCurrentRequestToCollection()
	if err != nil || savedName != "get-users" {
		t.Fatalf("in-place save failed: name=%q err=%v", savedName, err)
	}
	raw2, _ := os.ReadFile(filepath.Join(dir, "pulse.yaml"))
	s2 := string(raw2)
	if !strings.Contains(s2, "# Top collection comment") || strings.Count(s2, "name: get-users") != 1 || !strings.Contains(s2, "status: 200") {
		t.Fatalf("in-place yaml.Node update lost comment/assert or duplicated step:\n%s", s2)
	}
}

func TestTUIPickOver64KBAndIdleTickAndHistoryReplay(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Create a >80 KB JSON response where target item is near the end (>64 KB offset).
	var b strings.Builder
	b.WriteString(`{"items":[`)
	for i := 0; i < 600; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"id":` + string(rune('0'+(i%10))) + `,"pad":"` + strings.Repeat("x", 120) + `"}`)
	}
	b.WriteString(`],"tail_marker":"found_past_64kb"}`)
	ws, err := st.BeginWrite(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ws.Write([]byte(b.String()))
	meta, err := ws.Commit(store.EntryMeta{
		Method:     "POST",
		URL:        "https://ex.io/big",
		StatusCode: 200,
		Status:     "200 OK",
		ReqHeaders: map[string][]string{"X-Demo": {"1"}},
		ReqBody:    `{"q":"big"}`,
	})
	if err != nil {
		t.Fatal(err)
	}

	m := newModel("1.5.0-test")
	m.store = st
	m.refreshHistory()

	// 1. Offline --pick on >80 KB cached body must succeed (not fail at 64 KB capWriter limit!).
	msg := m.inspectRefCmd(meta.ID, ".tail_marker")().(inspectDoneMsg)
	if msg.err != nil || !strings.Contains(msg.pickOut, "found_past_64kb") {
		t.Fatalf("TUI --pick >64KB failed: err=%v pickOut=%q", msg.err, msg.pickOut)
	}

	// 2. Idle tick stops once a response is shown (no 3.85 FPS CPU burn).
	m.hasResp = true
	m.loading = false
	_, cmd := m.Update(ambientTickMsg{})
	if cmd != nil {
		t.Fatalf("expected ambientTickMsg to stop ticking when idle with response")
	}

	// 3. History -> Open in Send restores ReqHeaders and ReqBody.
	m2, _ := m.openHistoryEntryInSend(0)
	gotM := m2.(model)
	if !strings.Contains(gotM.hdrInput.Value(), "X-Demo: 1") || gotM.effectiveBody() != `{"q":"big"}` {
		t.Fatalf("openHistoryEntryInSend lost headers/body: hdr=%q body=%q", gotM.hdrInput.Value(), gotM.effectiveBody())
	}

	// 4. splitEditorCommand preserves paths with spaces.
	parts := splitEditorCommand(`"/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code" --wait`)
	if len(parts) != 2 || parts[0] != "/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code" || parts[1] != "--wait" {
		t.Fatalf("splitEditorCommand broke quoted path with spaces: %#v", parts)
	}
}

func findRenderedPos(view, needle string) (x, y int, ok bool) {
	clean := security.StripANSI(view)
	for row, line := range strings.Split(clean, "\n") {
		if idx := strings.Index(line, needle); idx >= 0 {
			// Compute display column width before needle.
			col := lipgloss.Width(line[:idx])
			return col, row, true
		}
	}
	return 0, 0, false
}

func TestTUIFullMouseInteractivityMatchesRenderedCoordinates(t *testing.T) {
	m := newModel("1.2.3-test")
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	m.store = st
	// Save 2 entries (newest is returned first by List)
	for _, item := range []struct {
		meta store.EntryMeta
		body string
	}{
		{store.EntryMeta{Method: "GET", URL: "https://ex.io/first", StatusCode: 200, Status: "200 OK"}, `{"n":1}`},
		{store.EntryMeta{Method: "POST", URL: "https://ex.io/second", StatusCode: 201, Status: "201 Created"}, `{"n":2}`},
	} {
		ws, err := st.BeginWrite(nil)
		if err != nil {
			t.Fatalf("BeginWrite: %v", err)
		}
		_, _ = ws.Write([]byte(item.body))
		if _, err := ws.Commit(item.meta); err != nil {
			t.Fatalf("Commit: %v", err)
		}
	}
	m.collections = []*collection.Collection{{
		Name:    "Demo Suite",
		BaseURL: "https://ex.io",
		Requests: []collection.RequestSpec{
			{Name: "step-one", Method: "GET", URL: "/one"},
			{Name: "step-two", Method: "POST", URL: "/two"},
		},
	}}
	m.envNames = []string{"default", "dev", "prod"}
	m.envIdx = 0
	m.activeEnv = "default"

	const w, h = 110, 30
	updated, _ := m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	m = updated.(model)
	m.hasResp = true
	m.curMeta = store.EntryMeta{ID: "r_111111111111", Method: "GET", URL: "https://ex.io/first", StatusCode: 200, Status: "200 OK"}
	m.curAnalysis = &shrink.Analysis{Kind: "json", Schema: "{ok:bool}", Sample: "{ok=true}"}
	m.curRaw = `{"ok":true}`
	m.curDiff = "diff r_1 -> r_2"

	// 1. Send view: click every response sub-tab (Summary..Diff) + right/left click method chip.
	for wantIdx, tabName := range respModes {
		tx, ty, found := findRenderedPos(m.View(), tabName)
		if !found {
			t.Fatalf("Send sub-tab %q not found in rendered view", tabName)
		}
		updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: tx + 1, Y: ty})
		m = updated.(model)
		if m.respMode != wantIdx {
			t.Fatalf("clicking Send sub-tab %q at (%d,%d) expected respMode=%d, got %d", tabName, tx, ty, wantIdx, m.respMode)
		}
	}
	mx0, my0, found := findRenderedPos(m.View(), "GET ▾")
	if !found {
		t.Fatalf("method chip not found in Send view")
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: mx0 + 1, Y: my0})
	m = updated.(model)
	if m.methodIdx != 1 {
		t.Fatalf("left-clicking method chip expected methodIdx=1 (POST), got %d", m.methodIdx)
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonRight, X: mx0 + 1, Y: my0})
	m = updated.(model)
	if m.methodIdx != 0 {
		t.Fatalf("right-clicking method chip expected methodIdx=0 (GET), got %d", m.methodIdx)
	}

	// 2. Click "History" in top bar.
	x, y, ok := findRenderedPos(m.View(), "History")
	if !ok {
		t.Fatalf("History tab not found in rendered view")
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: x + 1, Y: y})
	m = updated.(model)
	if m.view != viewHistory {
		t.Fatalf("clicking History at (%d,%d) did not switch to viewHistory (got %d)", x, y, m.view)
	}

	// 3. Click every response sub-tab (Summary, Schema, Headers, Raw, Diff) directly in History!
	for wantIdx, tabName := range respModes {
		tx, ty, found := findRenderedPos(m.View(), tabName)
		if !found {
			t.Fatalf("History sub-tab %q not found in rendered view", tabName)
		}
		updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: tx + 1, Y: ty})
		m = updated.(model)
		if m.respMode != wantIdx {
			t.Fatalf("clicking History sub-tab %q at (%d,%d) expected respMode=%d, got %d", tabName, tx, ty, wantIdx, m.respMode)
		}
	}

	// 4. Click second item in History left list (single click selects, double click opens in Send).
	hx, hy, found := findRenderedPos(m.View(), "/fir")
	if !found {
		t.Fatalf("second history row (/fir) not found in view:\n%s", security.StripANSI(m.View()))
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: hx, Y: hy})
	m = updated.(model)
	if m.historyIdx != 1 {
		t.Fatalf("clicking second history row at (%d,%d) expected historyIdx=1, got %d", hx, hy, m.historyIdx)
	}
	// Second immediate click on same row triggers double-click -> opens in Send!
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: hx, Y: hy})
	m = updated.(model)
	if m.view != viewSend {
		t.Fatalf("double-clicking history row expected viewSend, got %d", m.view)
	}

	// 5. Switch to Tests view by clicking "Tests", click step-two, then click footer "Edit".
	tx, ty, _ := findRenderedPos(m.View(), "Tests")
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: tx, Y: ty})
	m = updated.(model)
	if m.view != viewTests {
		t.Fatalf("clicking Tests did not switch to viewTests")
	}
	stx, sty, found := findRenderedPos(m.View(), "step-two")
	if !found {
		t.Fatalf("step-two not found in Tests view")
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: stx, Y: sty})
	m = updated.(model)
	if m.stepIdx != 1 {
		t.Fatalf("clicking step-two expected stepIdx=1, got %d", m.stepIdx)
	}
	ex, ey, found := findRenderedPos(m.View(), "Edit")
	if !found {
		t.Fatalf("footer 'Edit' not found in Tests view")
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: ex, Y: ey})
	m = updated.(model)
	if m.view != viewSend || m.urlInput.Value() != "https://ex.io/two" {
		t.Fatalf("clicking footer Edit expected viewSend with https://ex.io/two, got view=%d url=%q", m.view, m.urlInput.Value())
	}

	// 6. Switch to MCP view by clicking "MCP" in top bar, then click "Codex" in left list.
	mx, my, _ := findRenderedPos(m.View(), "MCP")
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: mx, Y: my})
	m = updated.(model)
	if m.view != viewMCP {
		t.Fatalf("clicking MCP did not switch to viewMCP")
	}
	if len(m.mcpClients) >= 2 {
		cx, cy, found := findRenderedPos(m.View(), "Codex")
		if !found {
			t.Fatalf("Codex client row not found in MCP view")
		}
		updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: cx, Y: cy})
		m = updated.(model)
		if m.mcpIdx != 1 {
			t.Fatalf("clicking Codex at (%d,%d) expected mcpIdx=1, got %d", cx, cy, m.mcpIdx)
		}
	}

	// 7. Click env pill -> Env modal opens -> click "prod" chip -> switches env -> click outside closes.
	evx, evy, found := findRenderedPos(m.View(), "env: default")
	if !found {
		t.Fatalf("env pill not found in top bar")
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: evx + 1, Y: evy})
	m = updated.(model)
	if !m.showEnvModal {
		t.Fatalf("clicking env pill did not open Env modal")
	}
	px, py, found := findRenderedPos(m.View(), "prod")
	if !found {
		t.Fatalf("'prod' chip not found in Env modal")
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: px, Y: py})
	m = updated.(model)
	if m.activeEnv != "prod" {
		t.Fatalf("clicking 'prod' chip at (%d,%d) expected activeEnv=prod, got %q", px, py, m.activeEnv)
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 1, Y: 3})
	m = updated.(model)
	if m.showEnvModal {
		t.Fatalf("clicking outside Env modal did not close it")
	}

	// 8. Switch to Send view, open Command Palette by clicking footer "Commands",
	// click an actual palette item ("Toggle Headers"), then open again and click outside to close!
	sx, sy, _ := findRenderedPos(m.View(), "Send")
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: sx, Y: sy})
	m = updated.(model)
	fx, fy, found := findRenderedPos(m.View(), "Commands")
	if !found {
		t.Fatalf("footer 'Commands' not found")
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: fx, Y: fy})
	m = updated.(model)
	if !m.showPalette {
		t.Fatalf("clicking footer 'Commands' at (%d,%d) did not open Command Palette", fx, fy)
	}
	// Click "Toggle Headers" directly inside Command Palette
	thx, thy, found := findRenderedPos(m.View(), "Toggle Headers")
	if !found {
		t.Fatalf("'Toggle Headers' not found in Command Palette")
	}
	wasExtras := m.showExtras
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: thx + 1, Y: thy})
	m = updated.(model)
	if m.showPalette || m.showExtras == wasExtras {
		t.Fatalf("clicking 'Toggle Headers' at (%d,%d) expected palette closed & showExtras toggled (showPalette=%v, showExtras=%v)", thx, thy, m.showPalette, m.showExtras)
	}
	// Re-open palette and click outside to close
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: fx, Y: fy})
	m = updated.(model)
	if !m.showPalette {
		t.Fatalf("re-opening palette via footer failed")
	}
	updated, _ = m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 1, Y: 3})
	m = updated.(model)
	if m.showPalette {
		t.Fatalf("clicking outside palette did not close it")
	}
}

func TestTUIUpdateNotificationRendersWithoutBreakingLayout(t *testing.T) {
	m := newModel("1.5.0")
	updated, _ := m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
	m = updated.(model)

	updated, _ = m.Update(updateCheckMsg{
		notice: &update.Notice{
			CurrentVersion: "1.5.0",
			LatestVersion:  "1.6.0",
			Command:        "pulse update",
		},
	})
	m = updated.(model)

	plain := security.StripANSI(m.View())
	if !strings.Contains(plain, "v1.6.0") || !strings.Contains(plain, "pulse update") {
		t.Fatalf("expected update notice in TUI welcome/footer:\n%s", plain)
	}
	if lines := strings.Count(plain, "\n") + 1; lines != 30 {
		t.Fatalf("expected exact 30-line frame with update banner, got %d", lines)
	}
}
