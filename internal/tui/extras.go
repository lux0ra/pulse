package tui

import (
	"encoding/base64"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/atotto/clipboard"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/curl"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
)

type envKV struct {
	Key string
	Val string
}

var osc52Mu sync.Mutex

// renderWaterfall renders a compact, color-coded 1-line HTTP timing waterfall bar
// using the httptrace breakdown already collected by internal/http.
func renderWaterfall(t store.Timings, maxW int) string {
	total := t.TotalMs
	if total <= 0 {
		total = 1
	}
	bodyMs := total - t.TTFBMs
	if bodyMs < 0 {
		bodyMs = 0
	}

	barW := 24
	if maxW < 76 {
		barW = 12
	}

	seg := func(ms int64, col string) string {
		if ms <= 0 {
			return ""
		}
		n := int((ms * int64(barW)) / total)
		if n < 1 {
			n = 1
		}
		return lipgloss.NewStyle().Foreground(lipgloss.Color(col)).Render(strings.Repeat("━", n))
	}

	var bar strings.Builder
	bar.WriteString(seg(t.DNSMs, colLavender))
	bar.WriteString(seg(t.ConnectMs, colOrchid))
	bar.WriteString(seg(t.TLSMs, colPink))
	waitMs := t.TTFBMs - t.DNSMs - t.ConnectMs - t.TLSMs
	if waitMs < 0 {
		waitMs = t.TTFBMs
	}
	bar.WriteString(seg(waitMs, colViolet))
	bar.WriteString(seg(bodyMs, colMint))
	if bar.Len() == 0 {
		bar.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(colMint)).Render(strings.Repeat("━", 4)))
	}

	lbl := lipgloss.NewStyle().Foreground(lipgloss.Color(colMuted))
	var parts []string
	if t.DNSMs > 0 {
		parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color(colLavender)).Render(fmt.Sprintf("DNS %dms", t.DNSMs)))
	}
	if t.ConnectMs > 0 {
		parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color(colOrchid)).Render(fmt.Sprintf("Conn %dms", t.ConnectMs)))
	}
	if t.TLSMs > 0 {
		parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color(colPink)).Render(fmt.Sprintf("TLS %dms", t.TLSMs)))
	}
	parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color(colViolet)).Render(fmt.Sprintf("TTFB %dms", t.TTFBMs)))
	if bodyMs > 0 {
		parts = append(parts, lipgloss.NewStyle().Foreground(lipgloss.Color(colMint)).Render(fmt.Sprintf("Body %dms", bodyMs)))
	}

	line := bar.String() + "  " + strings.Join(parts, lbl.Render(" · "))
	if maxW > 0 {
		return lipgloss.NewStyle().MaxWidth(maxW).Render(line)
	}
	return line
}

// highlightJSON applies fast, zero-dependency pink/purple syntax highlighting to pretty JSON.
func highlightJSON(s string) string {
	trim := strings.TrimSpace(s)
	if len(trim) == 0 || (trim[0] != '{' && trim[0] != '[') {
		return s
	}

	keySt := lipgloss.NewStyle().Foreground(lipgloss.Color(colPink))
	strSt := lipgloss.NewStyle().Foreground(lipgloss.Color("#6EE7B7"))
	numSt := lipgloss.NewStyle().Foreground(lipgloss.Color(colLavender))
	kwSt := lipgloss.NewStyle().Foreground(lipgloss.Color(colOrchid)).Bold(true)
	punSt := lipgloss.NewStyle().Foreground(lipgloss.Color(colMuted))

	var b strings.Builder
	b.Grow(len(s) * 2)
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		switch {
		case c == '"':
			start := i
			i++
			for i < n {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				i++
			}
			tok := s[start:i]
			// Look ahead past whitespace for ':' to distinguish object keys from string values.
			j := i
			for j < n && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			if j < n && s[j] == ':' {
				b.WriteString(keySt.Render(tok))
			} else {
				b.WriteString(strSt.Render(tok))
			}

		case c == '{' || c == '}' || c == '[' || c == ']' || c == ':' || c == ',':
			b.WriteString(punSt.Render(string(c)))
			i++

		case (c >= '0' && c <= '9') || (c == '-' && i+1 < n && s[i+1] >= '0' && s[i+1] <= '9'):
			start := i
			i++
			for i < n && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.' || s[i] == 'e' || s[i] == 'E' || s[i] == '+' || s[i] == '-') {
				i++
			}
			b.WriteString(numSt.Render(s[start:i]))

		case strings.HasPrefix(s[i:], "true"):
			b.WriteString(kwSt.Render("true"))
			i += 4
		case strings.HasPrefix(s[i:], "false"):
			b.WriteString(kwSt.Render("false"))
			i += 5
		case strings.HasPrefix(s[i:], "null"):
			b.WriteString(kwSt.Render("null"))
			i += 4
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// copyOSC52 copies text to the system clipboard (using native OS clipboard first via
// atotto/clipboard for macOS Terminal.app/Linux/Windows, plus tmux-aware ANSI OSC 52 for SSH).
func copyOSC52(text string, interactive bool) tea.Cmd {
	return func() tea.Msg {
		if !interactive || text == "" {
			return nil
		}
		if len(text) > 64*1024 {
			text = text[:64*1024]
		}
		_ = clipboard.WriteAll(text)
		enc := base64.StdEncoding.EncodeToString([]byte(text))
		osc52Mu.Lock()
		if os.Getenv("TMUX") != "" {
			_, _ = fmt.Fprintf(os.Stderr, "\x1bPtmux;\x1b\x1b]52;c;%s\a\x1b\\", enc)
		} else {
			_, _ = fmt.Fprintf(os.Stderr, "\x1b]52;c;%s\a", enc)
		}
		osc52Mu.Unlock()
		return nil
	}
}

type paletteItem struct {
	id       string
	title    string
	shortcut string
	desc     string
}

var defaultPaletteItems = []paletteItem{
	{id: "send", title: "Send Request", shortcut: "Enter", desc: "Execute the current HTTP request"},
	{id: "method", title: "Cycle HTTP Method", shortcut: "Ctrl+T", desc: "Switch GET / POST / PUT / PATCH / DELETE"},
	{id: "extras", title: "Toggle Headers & Body", shortcut: "Ctrl+B", desc: "Show or hide request headers and body inputs"},
	{id: "edit_body", title: "Edit Body in $EDITOR", shortcut: "Ctrl+O", desc: "Open multiline JSON/text request body in external editor"},
	{id: "save_req", title: "Save Request to Collection", shortcut: "Ctrl+S", desc: "Save/update request in active .pulse.yaml (secrets masked)"},
	{id: "filter", title: "Filter JSON (--pick)", shortcut: "Ctrl+F", desc: "Extract fields offline from cached response"},
	{id: "copy_resp", title: "Copy Response", shortcut: "Ctrl+Y", desc: "Copy current response view to clipboard"},
	{id: "copy_curl", title: "Copy as curl", shortcut: "C", desc: "Copy reproducible redacted curl command"},
	{id: "view_send", title: "Go to Send", shortcut: "F1", desc: "Request composer and response inspector"},
	{id: "view_tests", title: "Go to Tests", shortcut: "F2", desc: "YAML API test collections runner"},
	{id: "view_history", title: "Go to History", shortcut: "F3", desc: "Browse offline cached responses & diffs"},
	{id: "view_mcp", title: "Setup MCP (AI Agents)", shortcut: "F4", desc: "Connect Pulse MCP to Antigravity, Codex, Claude Code"},
	{id: "env", title: "Environments & Variables", shortcut: "Ctrl+E", desc: "Switch active env and inspect masked variables"},
	{id: "clear_history", title: "Clear History", shortcut: "c", desc: "Delete cached responses (keeps token stats)"},
	{id: "reset_stats", title: "Reset Token Stats", shortcut: "", desc: "Reset saved-token counter (keeps history)"},
	{id: "clear_cache", title: "Clear Everything", shortcut: "", desc: "Delete both cached responses and token stats"},
	{id: "check_update", title: "Check for Updates", shortcut: "", desc: "Check latest GitHub release (read-only)"},
	{id: "quit", title: "Quit Pulse", shortcut: "Ctrl+C", desc: "Exit TUI"},
}

func filterPalette(query string) []paletteItem {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return defaultPaletteItems
	}
	var out []paletteItem
	for _, it := range defaultPaletteItems {
		hay := strings.ToLower(it.title + " " + it.desc + " " + it.shortcut)
		if strings.Contains(hay, q) {
			out = append(out, it)
		}
	}
	return out
}

func collectEnvPreview(cols []*collection.Collection, envName string) []envKV {
	red := security.NewRedactor()
	arg := envName
	if arg == "default" {
		arg = ""
	}
	vars := security.LoadEnv(".", arg, red)
	display := make(map[string]string)
	for _, c := range cols {
		if c.BaseURL != "" {
			display["base_url"] = c.BaseURL
		}
		for k, v := range c.Vars {
			display[k] = v
		}
		if arg != "" && c.Environments != nil {
			for k, v := range c.Environments[arg] {
				display[k] = v
			}
		}
	}
	for k, v := range vars {
		u := strings.ToUpper(k)
		if strings.HasPrefix(u, "PULSE_") || strings.HasPrefix(u, "API_") || strings.Contains(u, "BASE_URL") || strings.Contains(u, "TOKEN") || strings.Contains(u, "SECRET") {
			display[k] = v
		}
	}
	keys := make([]string, 0, len(display))
	for k := range display {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]envKV, 0, len(keys))
	for _, k := range keys {
		val := display[k]
		if security.IsSensitiveKey(k) {
			val = "[REDACTED]"
		}
		out = append(out, envKV{Key: k, Val: val})
	}
	return out
}

func (m model) updatePalette(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	items := filterPalette(m.paletteInput.Value())
	switch msg.String() {
	case "esc":
		m.showPalette = false
		m.paletteInput.Blur()
		m.restoreFocus()
		return m, nil
	case "up", "ctrl+p":
		if m.paletteIdx > 0 {
			m.paletteIdx--
		}
		return m, nil
	case "down", "ctrl+n":
		if m.paletteIdx < len(items)-1 {
			m.paletteIdx++
		}
		return m, nil
	case "enter":
		m.showPalette = false
		m.paletteInput.Blur()
		if m.paletteIdx >= 0 && m.paletteIdx < len(items) {
			return m.execPaletteAction(items[m.paletteIdx].id)
		}
		m.restoreFocus()
		return m, nil
	}
	var cmd tea.Cmd
	m.paletteInput, cmd = m.paletteInput.Update(msg)
	m.paletteIdx = 0
	return m, cmd
}

func (m model) execPaletteAction(id string) (tea.Model, tea.Cmd) {
	switch id {
	case "send":
		m.view = viewSend
		return m, m.sendRequestCmd()
	case "method":
		m.methodIdx = (m.methodIdx + 1) % len(httpMethods)
		m.restoreFocus()
	case "extras":
		m.view = viewSend
		m.showExtras = !m.showExtras
		m.resizeLayout()
		m.restoreFocus()
	case "edit_body":
		m.view = viewSend
		return m, m.openBodyInEditorCmd()
	case "save_req":
		name, file, err := m.saveCurrentRequestToCollection()
		if err != nil {
			m.notice = "Save failed: " + err.Error()
		} else {
			m.notice = fmt.Sprintf("Saved %q -> %s", name, file)
		}
		m.restoreFocus()
	case "filter":
		if m.hasResp {
			m.view = viewSend
			m.showFilter = true
			m.setFocus(4)
			m.resizeLayout()
		} else {
			m.restoreFocus()
		}
	case "copy_resp":
		if m.hasResp {
			m.notice = "Copied response to clipboard"
			m.restoreFocus()
			return m, copyOSC52(m.currentResponseCopyText(), m.interactive)
		}
		m.restoreFocus()
	case "copy_curl":
		if m.hasResp {
			m.notice = "Copied curl command to clipboard"
			m.restoreFocus()
			return m, copyOSC52(curl.ExportCurl(m.curMeta), m.interactive)
		}
		m.restoreFocus()
	case "view_send":
		return m, m.switchView(viewSend)
	case "view_tests":
		return m, m.switchView(viewTests)
	case "view_history":
		return m, m.switchView(viewHistory)
	case "view_mcp":
		return m, m.switchView(viewMCP)
	case "env":
		m.showEnvModal = true
		m.refreshEnvPreview()
	case "clear_history":
		if m.store != nil {
			_ = m.store.ClearHistory()
			m.refreshHistory()
			m.hasResp = false
			m.notice = "History cleared (token stats kept)"
		}
		m.restoreFocus()
	case "reset_stats":
		if m.store != nil {
			_ = m.store.ResetStats()
			m.stats = m.store.ReadStats()
			m.notice = "Token stats reset"
		}
		m.restoreFocus()
	case "clear_cache":
		if m.store != nil {
			_ = m.store.Clear()
			m.refreshHistory()
			m.stats = m.store.ReadStats()
			m.hasResp = false
			m.notice = "History and token stats cleared"
		}
		m.restoreFocus()
	case "check_update":
		m.notice = "Checking for updates…"
		m.restoreFocus()
		return m, m.checkUpdateCmd(true)
	case "quit":
		if m.cancelReq != nil {
			m.cancelReq()
		}
		return m, tea.Quit
	default:
		m.restoreFocus()
	}
	return m, nil
}

func (m model) updateEnvModal(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		m.showEnvModal = false
		m.restoreFocus()
		return m, nil
	case "j", "down":
		if m.envIdx < len(m.envNames)-1 {
			m.envIdx++
			m.activeEnv = m.envNames[m.envIdx]
			m.refreshEnvPreview()
		}
	case "k", "up":
		if m.envIdx > 0 {
			m.envIdx--
			m.activeEnv = m.envNames[m.envIdx]
			m.refreshEnvPreview()
		}
	case "enter":
		if len(m.envNames) > 0 {
			m.activeEnv = m.envNames[m.envIdx]
			m.notice = "Environment: " + m.activeEnv
		}
		m.showEnvModal = false
		m.restoreFocus()
	}
	return m, nil
}

func (m model) viewPaletteOverlay(w, availH int) string {
	boxW := w - 12
	if boxW > 72 {
		boxW = 72
	}
	if boxW < 34 {
		boxW = w - 2
	}

	items := filterPalette(m.paletteInput.Value())
	var rows []string
	rows = append(rows, m.theme.label.Render("Command Palette")+"  "+m.theme.muted.Render("Esc to close"))
	rows = append(rows, m.theme.hr(boxW-4))
	rows = append(rows, m.paletteInput.View())
	rows = append(rows, "")

	maxShow := availH - 8
	if maxShow < 3 {
		maxShow = 3
	}
	if len(items) == 0 {
		rows = append(rows, m.theme.muted.Render("No matching commands"))
	}
	startIdx := 0
	if m.paletteIdx >= maxShow {
		startIdx = m.paletteIdx - maxShow + 1
	}
	endIdx := startIdx + maxShow
	if endIdx > len(items) {
		endIdx = len(items)
	}
	for i := startIdx; i < endIdx; i++ {
		it := items[i]
		bar := m.theme.dimBar.Render(" ")
		title := m.theme.soft.Render(it.title)
		if i == m.paletteIdx {
			bar = m.theme.accentBar.Render("┃")
			title = m.theme.highlight.Render(it.title)
		}
		sc := ""
		if it.shortcut != "" {
			sc = m.theme.chip.Render(it.shortcut)
		}
		left := fmt.Sprintf("%s %-24s %s", bar, title, m.theme.muted.Render(it.desc))
		if lipgloss.Width(left)+lipgloss.Width(sc)+2 > boxW-4 {
			left = fmt.Sprintf("%s %s", bar, title)
		}
		gap := (boxW - 4) - lipgloss.Width(left) - lipgloss.Width(sc)
		if gap < 1 {
			gap = 1
		}
		rows = append(rows, left+strings.Repeat(" ", gap)+sc)
	}

	card := m.theme.cardActive.Width(boxW).Render(strings.Join(rows, "\n"))
	return lipgloss.Place(w, availH, lipgloss.Center, lipgloss.Center, card)
}

func (m model) viewEnvOverlay(w, availH int) string {
	boxW := w - 10
	if boxW > 78 {
		boxW = 78
	}
	if boxW < 34 {
		boxW = w - 2
	}

	var rows []string
	rows = append(rows, m.theme.label.Render("Environments & Variables")+"  "+m.theme.muted.Render("↑/↓ select · Enter apply · Esc close"))
	rows = append(rows, m.theme.hr(boxW-4))

	envChips := make([]string, len(m.envNames))
	for i, name := range m.envNames {
		if i == m.envIdx {
			envChips[i] = m.theme.chipActive.Render("✓ " + name)
		} else {
			envChips[i] = m.theme.chip.Render(name)
		}
	}
	rows = append(rows, strings.Join(envChips, " "), "")

	vars := m.envPreview
	if len(vars) == 0 {
		rows = append(rows, m.theme.muted.Render("No .env or collection variables defined for this environment."))
	} else {
		maxV := availH - 10
		if maxV < 3 {
			maxV = 3
		}
		for i, kv := range vars {
			if i >= maxV {
				rows = append(rows, m.theme.muted.Render(fmt.Sprintf("...+%d more", len(vars)-i)))
				break
			}
			val := m.theme.soft.Render(kv.Val)
			if kv.Val == "[REDACTED]" {
				val = m.theme.errBadge.Render("REDACTED")
			}
			rows = append(rows, m.theme.highlight.Render(kv.Key)+m.theme.muted.Render(" = ")+val)
		}
	}

	card := m.theme.cardActive.Width(boxW).Render(strings.Join(rows, "\n"))
	return lipgloss.Place(w, availH, lipgloss.Center, lipgloss.Center, card)
}

func (m model) currentResponseCopyText() string {
	if !m.hasResp || m.curAnalysis == nil {
		return ""
	}
	switch m.respMode {
	case 0:
		return agent.FormatResponse(m.curMeta, m.curAnalysis, agent.FormatOptions{MaxTokens: 500})
	case 1:
		return m.curAnalysis.Schema
	case 2:
		var b strings.Builder
		for _, kv := range m.curAnalysis.Headers {
			b.WriteString(kv.Key + ": " + kv.Value + "\n")
		}
		return strings.TrimSpace(b.String())
	case 3:
		return m.curRaw
	case 4:
		return m.curDiff
	default:
		return m.curRaw
	}
}
