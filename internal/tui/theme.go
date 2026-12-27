package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// Original Pulse palette: soft obsidian dark, electric pink, orchid, soft lavender, mint.
const (
	colPink       = "#F472B6" // primary electric pink
	colHotPink    = "#EC4899" // active action pink
	colOrchid     = "#E879F9" // glow accent
	colLavender   = "#C084FC" // secondary purple
	colViolet     = "#8B5CF6" // subtle violet
	colDeepViolet = "#4C1D95" // dim chrome / borders
	colHairline   = "#3B2F54" // hairline dividers
	colText       = "#F8FAFC" // crisp primary text
	colSoftText   = "#CBD5E1" // readable secondary text
	colMuted      = "#7C7494" // muted labels & hints
	colMint       = "#34D399" // success / 2xx
	colAmber      = "#FBBF24" // warning / 4xx
	colRoseErr    = "#FB7185" // error / 5xx
	colChipBg     = "#231B35" // subtle dark purple chip bg
)

// theme holds all lazily constructed Lip Gloss styles (zero package-level init cost).
type theme struct {
	// Navigation
	navActive lipgloss.Style
	navIdle   lipgloss.Style
	divider   lipgloss.Style

	// Surfaces
	card        lipgloss.Style
	cardActive  lipgloss.Style
	accentBar   lipgloss.Style
	dimBar      lipgloss.Style
	chip        lipgloss.Style
	chipActive  lipgloss.Style
	sendBtn     lipgloss.Style
	envChip     lipgloss.Style

	// Badges
	okBadge   lipgloss.Style
	warnBadge lipgloss.Style
	errBadge  lipgloss.Style
	infoBadge lipgloss.Style
	saveBadge lipgloss.Style

	// Text
	title     lipgloss.Style
	label     lipgloss.Style
	text      lipgloss.Style
	soft      lipgloss.Style
	muted     lipgloss.Style
	highlight lipgloss.Style
	pass      lipgloss.Style
	fail      lipgloss.Style
	keyHint   lipgloss.Style
	keyDesc   lipgloss.Style
}

func newTheme() theme {
	return theme{
		navActive: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colPink)).
			Background(lipgloss.Color(colChipBg)).
			Bold(true).
			Padding(0, 1),

		navIdle: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colMuted)).
			Padding(0, 1),

		divider: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colHairline)),

		card: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color(colHairline)).
			Padding(0, 1),

		cardActive: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color(colPink)).
			Padding(0, 1),

		accentBar: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colHotPink)).
			Bold(true),

		dimBar: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colHairline)),

		chip: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colMuted)).
			Background(lipgloss.Color(colChipBg)).
			Padding(0, 1),

		chipActive: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(lipgloss.Color(colViolet)).
			Bold(true).
			Padding(0, 1),

		sendBtn: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(lipgloss.Color(colHotPink)).
			Bold(true).
			Padding(0, 2),

		envChip: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colLavender)).
			Background(lipgloss.Color(colChipBg)).
			Padding(0, 1),

		okBadge: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#052E16")).
			Background(lipgloss.Color(colMint)).
			Bold(true).
			Padding(0, 1),

		warnBadge: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#451A03")).
			Background(lipgloss.Color(colAmber)).
			Bold(true).
			Padding(0, 1),

		errBadge: lipgloss.NewStyle().
			Foreground(lipgloss.Color("#FFFFFF")).
			Background(lipgloss.Color(colRoseErr)).
			Bold(true).
			Padding(0, 1),

		infoBadge: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colLavender)).
			Background(lipgloss.Color(colChipBg)).
			Padding(0, 1),

		saveBadge: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colMint)).
			Background(lipgloss.Color(colChipBg)).
			Bold(true).
			Padding(0, 1),

		title: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colText)).
			Bold(true),

		label: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colPink)).
			Bold(true),

		text: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colText)),

		soft: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colSoftText)),

		muted: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colMuted)),

		highlight: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colPink)).
			Bold(true),

		pass: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colMint)).
			Bold(true),

		fail: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colRoseErr)).
			Bold(true),

		keyHint: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colPink)).
			Bold(true),

		keyDesc: lipgloss.NewStyle().
			Foreground(lipgloss.Color(colMuted)),
	}
}

func (t theme) methodChip(method string) string {
	m := strings.ToUpper(method)
	fg := colText
	bg := colViolet
	switch m {
	case "GET":
		fg = "#052E16"
		bg = colMint
	case "POST":
		fg = "#FFFFFF"
		bg = colHotPink
	case "PUT":
		fg = "#FFFFFF"
		bg = colOrchid
	case "PATCH":
		fg = "#FFFFFF"
		bg = colViolet
	case "DELETE":
		fg = "#FFFFFF"
		bg = colRoseErr
	}
	return lipgloss.NewStyle().
		Foreground(lipgloss.Color(fg)).
		Background(lipgloss.Color(bg)).
		Bold(true).
		Padding(0, 1).
		Render(m + " ▾")
}

func (t theme) methodTag(method string) string {
	m := strings.ToUpper(method)
	col := colLavender
	switch m {
	case "GET":
		col = colMint
	case "POST":
		col = colPink
	case "PUT":
		col = colOrchid
	case "DELETE":
		col = colRoseErr
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(col)).Bold(true).Width(6).Render(m)
}

func (t theme) statusBadge(code int, status string) string {
	if status == "" {
		status = fmt.Sprintf("%d", code)
	}
	switch {
	case code >= 200 && code < 300:
		return t.okBadge.Render(status)
	case code >= 300 && code < 400:
		return t.infoBadge.Render(status)
	case code >= 400 && code < 500:
		return t.warnBadge.Render(status)
	default:
		return t.errBadge.Render(status)
	}
}

func (t theme) hr(width int) string {
	if width < 1 {
		width = 1
	}
	return t.divider.Render(strings.Repeat("─", width))
}

func (t theme) hint(key, desc string) string {
	return t.keyHint.Render(key) + " " + t.keyDesc.Render(desc)
}
