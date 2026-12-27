package tui

import (
	"fmt"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/lux0ra/pulse/internal/mcp"
)

func (m *model) refreshMCPClients() {
	m.mcpBin = mcp.PulseBinaryPath()
	m.mcpClients = mcp.DetectClients("", "")
	if m.mcpIdx >= len(m.mcpClients) {
		m.mcpIdx = 0
	}
}

func (m model) updateMCP(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if len(m.mcpClients) == 0 {
		m.refreshMCPClients()
	}
	switch msg.String() {
	case "j", "down":
		if m.mcpIdx < len(m.mcpClients)-1 {
			m.mcpIdx++
		}
	case "k", "up":
		if m.mcpIdx > 0 {
			m.mcpIdx--
		}
	case "enter":
		if m.mcpIdx >= 0 && m.mcpIdx < len(m.mcpClients) {
			target := m.mcpClients[m.mcpIdx]
			if err := mcp.InstallClient(target, m.mcpBin); err != nil {
				m.notice = "MCP install failed: " + err.Error()
			} else {
				m.refreshMCPClients()
				m.notice = "Connected Pulse MCP -> " + target.Name
			}
		}
	case "d", "backspace", "delete":
		if m.mcpIdx >= 0 && m.mcpIdx < len(m.mcpClients) {
			target := m.mcpClients[m.mcpIdx]
			if err := mcp.UninstallClient(target); err != nil {
				m.notice = "MCP remove failed: " + err.Error()
			} else {
				m.refreshMCPClients()
				m.notice = "Removed Pulse MCP from " + target.Name
			}
		}
	case "y":
		snippet := mcp.SnippetJSON(m.mcpBin)
		if m.mcpIdx >= 0 && m.mcpIdx < len(m.mcpClients) {
			snippet = mcp.SnippetForClient(m.mcpClients[m.mcpIdx], m.mcpBin)
		}
		m.notice = "Copied MCP config snippet to clipboard"
		return m, copyOSC52(snippet)
	case "r":
		m.refreshMCPClients()
		m.notice = "Refreshed MCP client status"
	}
	return m, nil
}

func (m model) viewMCPScreen(w, availH int) string {
	if len(m.mcpClients) == 0 {
		m.refreshMCPClients()
	}

	leftW := w / 3
	if leftW < 28 {
		leftW = 28
	}
	rightW := w - leftW - 5
	if rightW < 30 {
		rightW = 30
	}

	// Left panel: client list with live connection status.
	var rows []string
	rows = append(rows, m.theme.title.Render("AI Agent MCP Setup"))
	rows = append(rows, m.theme.hr(leftW-4))
	rows = append(rows, "")

	installedCount := 0
	for i, c := range m.mcpClients {
		icon := m.theme.muted.Render("○")
		if c.Installed {
			icon = m.theme.pass.Render("✓")
			installedCount++
		}
		bar := m.theme.dimBar.Render(" ")
		name := m.theme.soft.Render(c.Name)
		if i == m.mcpIdx {
			bar = m.theme.accentBar.Render("┃")
			name = m.theme.highlight.Render(c.Name)
		}
		rows = append(rows, fmt.Sprintf("%s %s %s", bar, icon, name))
	}

	rows = append(rows, "")
	if installedCount > 0 {
		rows = append(rows, m.theme.saveBadge.Render(fmt.Sprintf("✓ %d/%d clients connected", installedCount, len(m.mcpClients))))
	} else {
		rows = append(rows, m.theme.chip.Render("Select client & press Enter"))
	}
	rows = append(rows, "")
	rows = append(rows, m.theme.hint("Enter", "Install / Update"))
	rows = append(rows, m.theme.hint("d", "Disconnect")+"   "+m.theme.hint("y", "Copy JSON"))

	leftPanel := m.theme.cardActive.Width(leftW).Height(availH - 2).Render(strings.Join(rows, "\n"))

	// Right panel: selected client details + JSON snippet + exposed tools.
	var right []string
	if m.mcpIdx >= 0 && m.mcpIdx < len(m.mcpClients) {
		sel := m.mcpClients[m.mcpIdx]
		badge := m.theme.chip.Render("NOT CONFIGURED")
		if sel.Installed {
			badge = m.theme.okBadge.Render("CONNECTED")
		}
		right = append(right, m.theme.title.Render(sel.Name)+"  "+badge)
		right = append(right, m.theme.hr(rightW-4))
		right = append(right, m.theme.muted.Render("Config: ")+m.theme.soft.Render(truncateLeft(sel.ConfigPath, rightW-14)))
		right = append(right, m.theme.muted.Render("Binary: ")+m.theme.soft.Render(truncateLeft(m.mcpBin, rightW-14)))
		if sel.Installed && sel.InstalledCmd != "" && sel.InstalledCmd != m.mcpBin {
			right = append(right, m.theme.warnBadge.Render("Path changed — press Enter to update"))
		}
		right = append(right, "")
		snippetTitle := "Config Snippet (" + strings.ToUpper(sel.Format) + ")"
		right = append(right, m.theme.label.Render(snippetTitle))
		snippet := mcp.SnippetForClient(sel, m.mcpBin)
		if sel.Format == "json" {
			right = append(right, highlightJSON(snippet))
		} else {
			right = append(right, m.theme.soft.Render(snippet))
		}
		right = append(right, "")
		right = append(right, m.theme.label.Render("Exposed Tools (8)"))
		right = append(right, m.theme.muted.Render("pulse_request · pulse_inspect · pulse_diff · pulse_run"))
		right = append(right, m.theme.muted.Render("pulse_spec · pulse_load · pulse_batch · pulse_history"))
	}

	rightPanel := m.theme.card.Width(rightW).Height(availH - 2).Render(strings.Join(right, "\n"))
	return lipgloss.JoinHorizontal(lipgloss.Top, leftPanel, " ", rightPanel)
}

func truncateLeft(s string, max int) string {
	if max < 8 || len(s) <= max {
		return s
	}
	return "…" + s[len(s)-(max-1):]
}
