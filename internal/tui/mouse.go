package tui

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/lux0ra/pulse/internal/mcp"
)

type footerAction struct {
	key    string
	label  string
	action string
}

func (m model) footerActions() []footerAction {
	switch m.view {
	case viewSend:
		return []footerAction{
			{key: "Enter", label: "Send", action: "send"},
			{key: "Ctrl+K", label: "Commands", action: "palette"},
			{key: "Ctrl+B", label: "Body", action: "extras"},
			{key: "Ctrl+O", label: "Editor", action: "editor"},
			{key: "Ctrl+S", label: "Save", action: "save"},
			{key: "Ctrl+E", label: "Env", action: "env"},
			{key: "Ctrl+Y", label: "Copy", action: "copy"},
			{key: "Ctrl+C", label: "Quit", action: "quit"},
		}
	case viewTests:
		return []footerAction{
			{key: "↑/↓", label: "Select", action: ""},
			{key: "Enter", label: "Run step", action: "run_step"},
			{key: "r", label: "Run all", action: "run_all"},
			{key: "e", label: "Edit", action: "edit_step"},
			{key: "1-4", label: "Views", action: ""},
			{key: "q", label: "Quit", action: "quit"},
		}
	case viewHistory:
		return []footerAction{
			{key: "↑/↓", label: "Browse", action: ""},
			{key: "←/→", label: "View", action: "next_resp_mode"},
			{key: "d", label: "Diff", action: "diff_mode"},
			{key: "c", label: "Clear", action: "clear_history"},
			{key: "Enter", label: "Open", action: "open_history"},
			{key: "q", label: "Quit", action: "quit"},
		}
	case viewMCP:
		return []footerAction{
			{key: "↑/↓", label: "Client", action: ""},
			{key: "Enter", label: "Connect", action: "mcp_install"},
			{key: "d", label: "Remove", action: "mcp_remove"},
			{key: "y", label: "Copy JSON", action: "mcp_copy"},
			{key: "1-4", label: "Views", action: ""},
			{key: "q", label: "Quit", action: "quit"},
		}
	}
	return nil
}

func (m *model) isDoubleClick(key string) bool {
	now := time.Now()
	isDbl := m.lastClickKey == key && now.Sub(m.lastClickAt) <= 450*time.Millisecond
	m.lastClickKey = key
	m.lastClickAt = now
	if isDbl {
		m.lastClickKey = "" // reset so triple-click doesn't fire twice
	}
	return isDbl
}

func (m model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.width <= 0 || m.height <= 0 {
		return m, nil
	}

	// 1. Handle active overlays first (clicks inside work, clicks outside close overlay).
	if m.showPalette {
		return m.handlePaletteMouse(msg)
	}
	if m.showEnvModal {
		return m.handleEnvModalMouse(msg)
	}

	// 2. Scroll wheel routing (left pane scrolls lists, right pane / Send scrolls viewport).
	if msg.Button == tea.MouseButtonWheelUp || msg.Button == tea.MouseButtonWheelDown {
		return m.handleWheelMouse(msg)
	}

	if msg.Action != tea.MouseActionPress {
		return m, nil
	}

	// Right-click on method chip cycles method backwards.
	if msg.Button == tea.MouseButtonRight {
		if m.view == viewSend && msg.Y >= 2 && msg.Y <= 4 {
			methodW := lipgloss.Width(m.theme.methodChip(httpMethods[m.methodIdx])) + 3
			if msg.X <= methodW {
				m.methodIdx = (m.methodIdx - 1 + len(httpMethods)) % len(httpMethods)
			}
		}
		return m, nil
	}

	if msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	// 3. Row 0: Top navigation bar (Send · Tests · History · MCP · stats · env)
	if msg.Y == 0 {
		return m.handleTopBarClick(msg.X)
	}

	// 4. Bottom Row: Clickable footer hints
	if msg.Y == m.height-1 {
		return m.handleFooterClick(msg.X)
	}

	// 5. View-specific interactive mouse handling
	switch m.view {
	case viewSend:
		return m.handleSendMouse(msg)
	case viewHistory:
		return m.handleHistoryMouse(msg)
	case viewTests:
		return m.handleTestsMouse(msg)
	case viewMCP:
		return m.handleMCPMouse(msg)
	}
	return m, nil
}

func (m model) handleWheelMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	up := msg.Button == tea.MouseButtonWheelUp
	leftW, _ := twoPaneWidths(m.width)
	inLeftPane := m.view != viewSend && msg.X <= leftW+1

	if inLeftPane {
		switch m.view {
		case viewHistory:
			if len(m.history) == 0 {
				return m, nil
			}
			if up && m.historyIdx > 0 {
				m.historyIdx--
				return m, m.inspectRefCmd(m.history[m.historyIdx].ID, "")
			}
			if !up && m.historyIdx < len(m.history)-1 {
				m.historyIdx++
				return m, m.inspectRefCmd(m.history[m.historyIdx].ID, "")
			}
			return m, nil

		case viewTests:
			if len(m.collections) == 0 {
				return m, nil
			}
			col := m.collections[m.colIdx]
			if up && m.stepIdx > 0 {
				m.stepIdx--
				m.selectTestStep()
			} else if !up && m.stepIdx < len(col.Requests)-1 {
				m.stepIdx++
				m.selectTestStep()
			}
			return m, nil

		case viewMCP:
			if up && m.mcpIdx > 0 {
				m.mcpIdx--
			} else if !up && m.mcpIdx < len(m.mcpClients)-1 {
				m.mcpIdx++
			}
			return m, nil
		}
	}

	if m.vpReady {
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m model) handleTopBarClick(x int) (tea.Model, tea.Cmd) {
	envName := m.activeEnv
	if envName == "" {
		envName = "default"
	}
	envPill := m.theme.envChip.Render("env: " + envName)
	envW := lipgloss.Width(envPill)
	if x >= m.width-envW {
		m.showEnvModal = true
		m.showPalette = false
		m.blurInputs()
		m.refreshEnvPreview()
		return m, nil
	}

	// Token savings badge click (just left of envPill)
	var statPill string
	if m.stats.SavedTokens() > 0 {
		statPill = m.theme.saveBadge.Render(fmt.Sprintf("↓ %s tok saved (%.0f%%)", formatTokenCount(m.stats.SavedTokens()), m.stats.SavedPercent()))
	} else {
		statPill = m.theme.chip.Render("↓ 0 tok saved")
	}
	statW := lipgloss.Width(statPill)
	statStart := m.width - envW - 1 - statW
	if statStart > 40 && x >= statStart && x < m.width-envW-1 {
		m.notice = fmt.Sprintf("Total: %d reqs · %s tokens saved (%.1f%%)",
			m.stats.Requests, formatTokenCount(m.stats.SavedTokens()), m.stats.SavedPercent())
		return m, nil
	}

	// Navigation tabs: Send · Tests · History · MCP
	curX := lipgloss.Width(renderBrandMark(m.tick, m.loading)) + 2
	sepW := lipgloss.Width(m.theme.muted.Render(" · "))
	for i, name := range viewTitles {
		var rendered string
		if viewMode(i) == m.view {
			rendered = m.theme.navActive.Render(name)
		} else {
			rendered = m.theme.navIdle.Render(name)
		}
		itemW := lipgloss.Width(rendered)
		if x >= curX && x < curX+itemW {
			return m, m.switchView(viewMode(i))
		}
		curX += itemW + sepW
	}
	return m, nil
}

func (m model) handleFooterClick(clickX int) (tea.Model, tea.Cmd) {
	actions := m.footerActions()
	curX := 0
	for i, a := range actions {
		rendered := m.theme.hint(a.key, a.label)
		hw := lipgloss.Width(rendered)
		if i > 0 {
			curX += 2
		}
		if curX+hw > m.width {
			break
		}
		if clickX >= curX && clickX < curX+hw {
			return m.execFooterAction(a.action)
		}
		curX += hw
	}
	return m, nil
}

func (m model) execFooterAction(action string) (tea.Model, tea.Cmd) {
	switch action {
	case "send":
		return m, m.sendRequestCmd()
	case "palette":
		m.showPalette = true
		m.showEnvModal = false
		m.blurInputs()
		m.paletteInput.SetValue("")
		m.paletteInput.Focus()
		m.paletteIdx = 0
	case "extras":
		m.showExtras = !m.showExtras
		if m.showExtras {
			m.setFocus(1)
		} else {
			m.setFocus(0)
		}
		m.resizeLayout()
	case "editor":
		return m, m.openBodyInEditorCmd()
	case "save":
		name, file, err := m.saveCurrentRequestToCollection()
		if err != nil {
			m.notice = "Save failed: " + err.Error()
		} else {
			m.notice = fmt.Sprintf("Saved %q -> %s", name, file)
		}
	case "env":
		m.showEnvModal = true
		m.showPalette = false
		m.blurInputs()
		m.refreshEnvPreview()
	case "copy":
		if m.hasResp {
			m.notice = "Copied response to clipboard"
			return m, copyOSC52(m.currentResponseCopyText(), m.interactive)
		}
	case "run_step":
		if len(m.collections) > 0 && m.stepIdx < len(m.collections[m.colIdx].Requests) {
			col := m.collections[m.colIdx]
			m.loading = true
			m.notice = "Running " + col.Requests[m.stepIdx].Name
			return m, tea.Batch(m.runSuiteCmd(col, col.Requests[m.stepIdx].Name), ambientTickCmd())
		}
	case "run_all":
		if len(m.collections) > 0 {
			col := m.collections[m.colIdx]
			m.loading = true
			m.notice = "Running " + col.Name
			return m, tea.Batch(m.runSuiteCmd(col, ""), ambientTickCmd())
		}
	case "edit_step":
		m.loadSelectedTestIntoSend()
	case "next_resp_mode":
		m.respMode = (m.respMode + 1) % len(respModes)
		m.syncViewport()
	case "diff_mode":
		m.respMode = 4
		m.syncViewport()
	case "clear_history":
		if m.store != nil {
			_ = m.store.ClearHistory()
			m.refreshHistory()
			m.hasResp = false
			m.notice = "History cleared (token stats kept)"
			m.syncViewport()
		}
	case "open_history":
		if len(m.history) > 0 && m.historyIdx < len(m.history) {
			return m.openHistoryEntryInSend(m.historyIdx)
		}
	case "mcp_install":
		m.installSelectedMCP()
	case "mcp_remove":
		m.removeSelectedMCP()
	case "mcp_copy":
		return m, m.copySelectedMCPSnippet()
	case "quit":
		if m.cancelReq != nil {
			m.cancelReq()
		}
		return m, tea.Quit
	}
	return m, nil
}

func (m model) handleSendMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	// Request bar (rows 2..4): method chip, URL bar, Send button
	if msg.Y >= 2 && msg.Y <= 4 {
		sendLabel := m.theme.sendBtn.Render("⏎ Send")
		if m.loading {
			sendLabel = m.theme.chipActive.Render("Sending…")
		}
		methodW := lipgloss.Width(m.theme.methodChip(httpMethods[m.methodIdx])) + 3
		sendW := lipgloss.Width(sendLabel) + 3
		if msg.X <= methodW {
			m.methodIdx = (m.methodIdx + 1) % len(httpMethods)
			return m, nil
		}
		if msg.X >= m.width-sendW {
			return m, m.sendRequestCmd()
		}
		m.setFocus(0)
		return m, nil
	}

	// Collapsible Extras drawer (rows 5..8): row 6 = Headers, row 7 = Body
	if m.showExtras && msg.Y >= 5 && msg.Y <= 8 {
		if msg.Y <= 6 {
			m.setFocus(1)
		} else {
			m.setFocus(2)
		}
		return m, nil
	}

	// Response card interactions
	if m.hasResp || m.curErr != "" {
		tabY := 6
		if m.hasResp {
			tabY = 10
		}
		if m.showExtras {
			tabY += 4
		}
		if msg.Y == tabY {
			if idx, ok := m.hitRespSubTab(msg.X, 2); ok {
				m.respMode = idx
				m.syncViewport()
				return m, nil
			}
		}
		if m.showFilter && msg.Y == tabY+2 {
			m.setFocus(4)
			return m, nil
		}
		if msg.Y > tabY {
			m.setFocus(3)
			return m, nil
		}
	}

	return m, nil
}

func (m model) handleHistoryMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if len(m.history) == 0 {
		return m, nil
	}
	leftW, _ := twoPaneWidths(m.width)
	// Right panel starts at x = leftW + 3 (leftPanel width = leftW + 2, gap = 1).
	// Inside rightPanel: border(1) + padding(1) => content starts at leftW + 5.
	rightContentX := leftW + 5

	// Right pane: Summary | Schema | Headers | Raw | Diff sub-tabs on row 4!
	if msg.X >= leftW+3 && msg.Y == 4 {
		if idx, ok := m.hitRespSubTab(msg.X, rightContentX); ok {
			m.respMode = idx
			m.syncViewport()
			return m, nil
		}
	}

	// Left pane: clickable history rows starting at row 5
	if msg.X <= leftW+1 && msg.Y >= 5 {
		bodyH := m.bodyHeight()
		maxRows := bodyH - 7
		if maxRows < 3 {
			maxRows = 3
		}
		startIdx := 0
		if m.historyIdx >= maxRows {
			startIdx = m.historyIdx - maxRows + 1
		}
		clicked := startIdx + (msg.Y - 5)
		if clicked >= 0 && clicked < len(m.history) {
			if m.isDoubleClick(fmt.Sprintf("hist:%d", clicked)) {
				return m.openHistoryEntryInSend(clicked)
			}
			m.historyIdx = clicked
			return m, m.inspectRefCmd(m.history[m.historyIdx].ID, "")
		}
	}

	return m, nil
}

func (m model) handleTestsMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	// Empty collections state: clickable starter/rescan hints on row 8 (or 9 on narrow terminals)
	if len(m.collections) == 0 {
		if msg.Y == 8 || msg.Y == 9 {
			hint1 := m.theme.hint("n", "Create starter pulse.yaml")
			w1 := lipgloss.Width(hint1)
			if msg.X >= 2 && msg.X < 2+w1 {
				if err := writeStarterCollection("pulse.yaml"); err == nil {
					m.loadCollections()
					m.loadEnvironments()
					m.notice = "Created starter pulse.yaml"
				}
				return m, nil
			}
			if msg.X >= 2+w1+3 {
				m.loadCollections()
				m.notice = "Re-scanned folder"
				return m, nil
			}
		}
		return m, nil
	}

	col := m.collections[m.colIdx]
	leftW, _ := twoPaneWidths(m.width)
	// Right pane: clickable Summary | Schema | Headers | Raw | Diff sub-tabs when response is shown.
	if m.hasResp && msg.X >= leftW+3 && msg.Y == 4 {
		rightContentX := leftW + 5
		if idx, ok := m.hitRespSubTab(msg.X, rightContentX); ok {
			m.respMode = idx
			m.syncViewport()
			return m, nil
		}
	}
	if msg.X <= leftW+1 {
		// Row 3: Collection header — click to cycle collections if multiple exist
		if msg.Y == 3 && len(m.collections) > 1 {
			m.colIdx = (m.colIdx + 1) % len(m.collections)
			m.stepIdx = 0
			return m, m.selectTestStep()
		}
		// Rows 5+: collection steps (click to select, double-click to run!)
		if msg.Y >= 5 {
			bodyH := m.bodyHeight()
			maxSteps := bodyH - 8
			if maxSteps < 3 {
				maxSteps = 3
			}
			stepStart := 0
			if m.stepIdx >= maxSteps {
				stepStart = m.stepIdx - maxSteps + 1
			}
			clicked := stepStart + (msg.Y - 5)
			if clicked >= 0 && clicked < len(col.Requests) {
				m.stepIdx = clicked
				if m.isDoubleClick(fmt.Sprintf("step:%d:%d", m.colIdx, clicked)) {
					m.loading = true
					m.notice = "Running " + col.Requests[clicked].Name
					return m, tea.Batch(m.runSuiteCmd(col, col.Requests[clicked].Name), ambientTickCmd())
				}
				return m, m.selectTestStep()
			}
		}
	}
	return m, nil
}

func (m model) handleMCPMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if len(m.mcpClients) == 0 {
		return m, nil
	}
	leftW, _ := twoPaneWidths(m.width)
	if msg.X > leftW+1 {
		return m, nil
	}

	// Left pane layout:
	// row 2: border, row 3: title, row 4: hr, row 5: blank,
	// rows 6 .. 6+N-1: clients,
	// row 6+N: blank, row 6+N+1: status badge, row 6+N+2: blank,
	// row 6+N+3: "Enter Install / Update",
	// row 6+N+4: "d Disconnect   y Copy JSON"
	n := len(m.mcpClients)
	if msg.Y >= 6 && msg.Y < 6+n {
		clicked := msg.Y - 6
		m.mcpIdx = clicked
		if m.isDoubleClick(fmt.Sprintf("mcp:%d", clicked)) {
			m.installSelectedMCP()
		}
		return m, nil
	}
	if msg.Y == 6+n+3 {
		m.installSelectedMCP()
		return m, nil
	}
	if msg.Y == 6+n+4 {
		discW := lipgloss.Width(m.theme.hint("d", "Disconnect"))
		if msg.X < 2+discW+2 {
			m.removeSelectedMCP()
		} else {
			return m, m.copySelectedMCPSnippet()
		}
		return m, nil
	}
	return m, nil
}

func (m model) handlePaletteMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	items := filterPalette(m.paletteInput.Value())
	if msg.Button == tea.MouseButtonWheelUp {
		if m.paletteIdx > 0 {
			m.paletteIdx--
		}
		return m, nil
	}
	if msg.Button == tea.MouseButtonWheelDown {
		if m.paletteIdx < len(items)-1 {
			m.paletteIdx++
		}
		return m, nil
	}
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	// Compute centered box bounds matching viewPaletteOverlay.
	bodyH := m.bodyHeight()
	boxW := m.width - 12
	if boxW > 72 {
		boxW = 72
	}
	if boxW < 34 {
		boxW = m.width - 2
	}
	maxShow := bodyH - 8
	if maxShow < 3 {
		maxShow = 3
	}
	visItems := len(items)
	if visItems > maxShow {
		visItems = maxShow
	}
	if visItems == 0 {
		visItems = 1
	}
	cardW := boxW + 2
	cardH := 4 + visItems + 2 // header, hr, input, blank + items + borders
	leftX := (m.width - cardW) / 2
	topY := 2 + (bodyH-cardH)/2

	if msg.X < leftX || msg.X >= leftX+cardW || msg.Y < topY || msg.Y >= topY+cardH {
		m.showPalette = false
		m.paletteInput.Blur()
		m.restoreFocus()
		return m, nil
	}

	// Click on an item row (first item is at topY + 1(border) + 4(header+hr+input+blank) = topY + 5).
	itemRow := msg.Y - (topY + 5)
	if itemRow >= 0 && itemRow < visItems && len(items) > 0 {
		startIdx := 0
		if m.paletteIdx >= maxShow {
			startIdx = m.paletteIdx - maxShow + 1
		}
		idx := startIdx + itemRow
		if idx >= 0 && idx < len(items) {
			m.showPalette = false
			m.paletteInput.Blur()
			return m.execPaletteAction(items[idx].id)
		}
	}
	return m, nil
}

func (m model) handleEnvModalMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if msg.Button == tea.MouseButtonWheelUp {
		if m.envIdx > 0 {
			m.envIdx--
			m.activeEnv = m.envNames[m.envIdx]
			m.refreshEnvPreview()
		}
		return m, nil
	}
	if msg.Button == tea.MouseButtonWheelDown {
		if m.envIdx < len(m.envNames)-1 {
			m.envIdx++
			m.activeEnv = m.envNames[m.envIdx]
			m.refreshEnvPreview()
		}
		return m, nil
	}
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	bodyH := m.bodyHeight()
	boxW := m.width - 10
	if boxW > 78 {
		boxW = 78
	}
	if boxW < 34 {
		boxW = m.width - 2
	}
	maxV := bodyH - 10
	if maxV < 3 {
		maxV = 3
	}
	varRows := len(m.envPreview)
	if varRows == 0 {
		varRows = 1
	} else if varRows > maxV {
		varRows = maxV + 1
	}
	cardW := boxW + 2
	cardH := 4 + varRows + 2 // header, hr, chips, blank + vars + borders
	leftX := (m.width - cardW) / 2
	topY := 2 + (bodyH-cardH)/2

	if msg.X < leftX || msg.X >= leftX+cardW || msg.Y < topY || msg.Y >= topY+cardH {
		m.showEnvModal = false
		m.restoreFocus()
		return m, nil
	}

	// Row of env chips is at topY + 1(border) + 2(header+hr) = topY + 3.
	if msg.Y == topY+3 {
		curX := leftX + 2 // border + padding
		for i, name := range m.envNames {
			var chip string
			if i == m.envIdx {
				chip = m.theme.chipActive.Render("✓ " + name)
			} else {
				chip = m.theme.chip.Render(name)
			}
			cw := lipgloss.Width(chip)
			if msg.X >= curX && msg.X < curX+cw {
				m.envIdx = i
				m.activeEnv = name
				m.notice = "Environment: " + name
				m.refreshEnvPreview()
				return m, nil
			}
			curX += cw + 1
		}
	}
	return m, nil
}

func (m model) hitRespSubTab(clickX, startX int) (int, bool) {
	curX := startX
	for i, name := range respModes {
		var rendered string
		if i == m.respMode {
			rendered = m.theme.chipActive.Render(name)
		} else {
			rendered = m.theme.chip.Render(name)
		}
		tw := lipgloss.Width(rendered)
		if clickX >= curX && clickX < curX+tw {
			return i, true
		}
		curX += tw + 2 // "  " separator
	}
	return -1, false
}

func (m model) bodyHeight() int {
	h := m.height
	if h <= 0 {
		h = 30
	}
	bodyH := h - 3 // topBar(1) + divider(1) + footer(1)
	if bodyH < 6 {
		bodyH = 6
	}
	return bodyH
}

func (m model) openHistoryEntryInSend(idx int) (tea.Model, tea.Cmd) {
	e := m.history[idx]
	m.urlInput.SetValue(e.URL)
	for i, meth := range httpMethods {
		if meth == e.Method {
			m.methodIdx = i
			break
		}
	}
	m.editingStepName = ""
	m.editingColPath = ""
	if len(e.ReqHeaders) > 0 {
		keys := make([]string, 0, len(e.ReqHeaders))
		for k := range e.ReqHeaders {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var hdrs []string
		for _, k := range keys {
			for _, v := range e.ReqHeaders[k] {
				hdrs = append(hdrs, k+": "+v)
			}
		}
		m.hdrInput.SetValue(strings.Join(hdrs, "; "))
		m.showExtras = true
	} else {
		m.hdrInput.SetValue("")
	}
	m.fullBody = e.ReqBody
	if e.ReqBody != "" {
		m.bodyInput.SetValue(compactOneLineBody(e.ReqBody))
		m.showExtras = true
	} else {
		m.bodyInput.SetValue("")
	}
	m.view = viewSend
	m.setFocus(3)
	m.resizeLayout()
	return m, m.inspectRefCmd(e.ID, "")
}

func (m *model) loadSelectedTestIntoSend() {
	if len(m.collections) == 0 || m.stepIdx >= len(m.collections[m.colIdx].Requests) {
		return
	}
	col := m.collections[m.colIdx]
	step := col.Requests[m.stepIdx]
	u := step.URL
	if !strings.Contains(u, "://") && !strings.HasPrefix(strings.TrimSpace(u), "{{") && !strings.HasPrefix(strings.TrimSpace(u), "${") && col.BaseURL != "" {
		u = strings.TrimRight(col.BaseURL, "/") + "/" + strings.TrimLeft(u, "/")
	}
	m.urlInput.SetValue(u)
	for i, meth := range httpMethods {
		if strings.EqualFold(meth, step.Method) {
			m.methodIdx = i
			break
		}
	}
	var hdrs []string
	for k, v := range step.Headers {
		hdrs = append(hdrs, k+": "+v)
	}
	sort.Strings(hdrs)
	m.hdrInput.SetValue(strings.Join(hdrs, "; "))
	m.fullBody = ""
	if step.Body != nil {
		if s, ok := step.Body.(string); ok {
			m.fullBody = s
			m.bodyInput.SetValue(compactOneLineBody(s))
		} else if jb, err := json.MarshalIndent(step.Body, "", "  "); err == nil {
			m.fullBody = string(jb)
			m.bodyInput.SetValue(compactOneLineBody(string(jb)))
		}
		m.showExtras = true
	} else {
		m.bodyInput.SetValue("")
	}
	m.editingStepName = step.Name
	m.editingColPath = col.FilePath
	m.view = viewSend
	m.setFocus(0)
	m.resizeLayout()
	m.notice = "Loaded step " + step.Name + " into Send"
}

func (m *model) installSelectedMCP() {
	if m.mcpIdx < 0 || m.mcpIdx >= len(m.mcpClients) {
		return
	}
	target := m.mcpClients[m.mcpIdx]
	if err := mcp.InstallClient(target, m.mcpBin); err != nil {
		m.notice = "MCP install failed: " + err.Error()
	} else {
		m.refreshMCPClients()
		m.notice = "Connected Pulse MCP -> " + target.Name
	}
}

func (m *model) removeSelectedMCP() {
	if m.mcpIdx < 0 || m.mcpIdx >= len(m.mcpClients) {
		return
	}
	target := m.mcpClients[m.mcpIdx]
	if err := mcp.UninstallClient(target); err != nil {
		m.notice = "MCP remove failed: " + err.Error()
	} else {
		m.refreshMCPClients()
		m.notice = "Removed Pulse MCP from " + target.Name
	}
}

func (m *model) copySelectedMCPSnippet() tea.Cmd {
	snippet := mcp.SnippetJSON(m.mcpBin)
	if m.mcpIdx >= 0 && m.mcpIdx < len(m.mcpClients) {
		snippet = mcp.SnippetForClient(m.mcpClients[m.mcpIdx], m.mcpBin)
	}
	m.notice = "Copied MCP config snippet to clipboard"
	return copyOSC52(snippet, m.interactive)
}
