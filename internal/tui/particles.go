package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// gradientColors transitions smoothly across Pulse's signature pink -> orchid -> lavender -> violet.
var gradientColors = []string{
	"#EC4899", "#F472B6", "#E879F9", "#C084FC", "#A78BFA", "#8B5CF6",
}

// particleGlyphs are intentionally delicate so ambient particles add atmosphere without visual clutter.
var particleGlyphs = []rune{'·', '∘', '✦', '✧', '⋆', '·'}

type particle struct {
	x     int
	y     int
	phase int
	glyph rune
}

// renderGradientText applies a smooth horizontal pink-to-violet gradient to a line of text.
func renderGradientText(s string, bold bool) string {
	runes := []rune(s)
	if len(runes) == 0 {
		return ""
	}
	var b strings.Builder
	n := len(runes)
	for i, r := range runes {
		if r == ' ' {
			b.WriteRune(' ')
			continue
		}
		idx := (i * len(gradientColors)) / n
		if idx >= len(gradientColors) {
			idx = len(gradientColors) - 1
		}
		st := lipgloss.NewStyle().Foreground(lipgloss.Color(gradientColors[idx]))
		if bold {
			st = st.Bold(true)
		}
		b.WriteString(st.Render(string(r)))
	}
	return b.String()
}

// renderBrandMark renders crisp gradient "PULSE" (no star) paired with a subtle
// dotted-plus waveform pulse right next to it (e.g. ":..+.:+..:").
func renderBrandMark(tick int, loading bool) string {
	return renderGradientText("PULSE", true) + " " + renderMiniDotPulse(tick, loading)
}

// renderMiniDotPulse renders a single-line dotted pulse wave (inspired by ":...:+.+..:.").
func renderMiniDotPulse(tick int, active bool) string {
	const width = 11
	p1 := (tick / 2) % width
	p2 := (p1 + 4) % width
	if active {
		p1 = tick % width
		p2 = (p1 + 3) % width
	}
	dimDot := lipgloss.NewStyle().Foreground(lipgloss.Color("#4B3F6B"))
	midDot := lipgloss.NewStyle().Foreground(lipgloss.Color("#6E5C99"))
	peak := lipgloss.NewStyle().Foreground(lipgloss.Color(colLavender)).Bold(true)
	if active {
		peak = lipgloss.NewStyle().Foreground(lipgloss.Color(colPink)).Bold(true)
	}

	var b strings.Builder
	for i := 0; i < width; i++ {
		switch {
		case i == p1 || i == p2:
			b.WriteString(peak.Render("+"))
		case i == (p1-1+width)%width || i == (p2-1+width)%width || i == (p1+1)%width:
			b.WriteString(midDot.Render(":"))
		default:
			b.WriteString(dimDot.Render("."))
		}
	}
	return b.String()
}

// renderTwoLineDotPulse renders a 2-row dotted waveform with raised "+" peaks
// right underneath the big ASCII PULSE logo on the welcome screen.
func renderTwoLineDotPulse(width, tick int) (string, string) {
	p1 := (tick / 2) % width
	p2 := (p1 + 7) % width
	p3 := (p1 + 15) % width

	dimDot := lipgloss.NewStyle().Foreground(lipgloss.Color("#443863"))
	midDot := lipgloss.NewStyle().Foreground(lipgloss.Color("#6E5C99"))
	peakPink := lipgloss.NewStyle().Foreground(lipgloss.Color(colPink)).Bold(true)
	peakLav := lipgloss.NewStyle().Foreground(lipgloss.Color(colLavender)).Bold(true)

	var top, bot strings.Builder
	for i := 0; i < width; i++ {
		switch i {
		case p1:
			top.WriteString(peakPink.Render("+"))
			bot.WriteString(" ")
		case p2:
			top.WriteString(peakLav.Render("+"))
			bot.WriteString(" ")
		case p3:
			top.WriteString(peakLav.Render("+"))
			bot.WriteString(" ")
		default:
			top.WriteString(" ")
			// Raised ':' shoulder immediately beside peaks, subtle '.' baseline elsewhere.
			nearPeak := i == (p1-1+width)%width || i == (p2-1+width)%width || i == (p3-1+width)%width ||
				i == (p1+2)%width || i == (p2+2)%width
			if nearPeak {
				bot.WriteString(midDot.Render(":"))
			} else {
				bot.WriteString(dimDot.Render("."))
			}
		}
	}
	return top.String(), bot.String()
}

// renderWelcomeCanvas renders a calm, uncluttered welcome card with ASCII art and softly drifting
// pink/purple particles in the empty space (shown ONLY before the first response arrives).
func renderWelcomeCanvas(width, height, tick int, statsLine, updateLine string) string {
	if width < 20 {
		width = 20
	}
	if height < 4 {
		height = 4
	}

	art := []string{
		`    ____  __  __ __   _____ ______`,
		`   / __ \/ / / // /  / ___// ____/`,
		`  / /_/ / / / // /   \__ \/ __/   `,
		` / ____/ /_/ // /______/ / /___   `,
		`/_/    \____//_____/____/_____/   `,
	}

	pulseW := 34
	if width-4 < pulseW {
		pulseW = width - 4
		if pulseW < 10 {
			pulseW = 10
		}
	}
	pulseTop, pulseBot := renderTwoLineDotPulse(pulseW, tick)

	// Deterministic sparse ambient particles positioned only in outer margins (never over text).
	artW := 38
	leftMargin := (width - artW) / 2
	if leftMargin < 2 {
		leftMargin = 2
	}

	particles := []particle{
		{x: 3, y: 1, phase: 0, glyph: '✦'},
		{x: 8, y: 4, phase: 2, glyph: '·'},
		{x: 5, y: 7, phase: 4, glyph: '✧'},
		{x: width - 5, y: 1, phase: 1, glyph: '✧'},
		{x: width - 9, y: 3, phase: 3, glyph: '·'},
		{x: width - 4, y: 6, phase: 5, glyph: '✦'},
		{x: 12, y: 2, phase: 3, glyph: '∘'},
		{x: width - 13, y: 5, phase: 2, glyph: '⋆'},
	}

	// Map sparse margin particles to rows.
	rowParticle := make(map[int][]particle)
	for _, p := range particles {
		py := (p.y + (tick+p.phase)/5) % height
		if p.x >= leftMargin-2 && p.x <= leftMargin+artW+2 {
			continue
		}
		rowParticle[py] = append(rowParticle[py], p)
	}

	sparkleShades := []string{"#3B2F54", "#6D28D9", "#C084FC", "#F472B6", "#C084FC", "#6D28D9"}

	// Compose centered content lines (gracefully compact on tiny terminals).
	contentLines := make([]string, 0, len(art)+7)
	if width >= 38 && height >= 10 {
		for _, line := range art {
			contentLines = append(contentLines, renderGradientText(line, true))
		}
		contentLines = append(contentLines, "")
		contentLines = append(contentLines, pulseTop)
		contentLines = append(contentLines, pulseBot)
		contentLines = append(contentLines, "")
	} else {
		contentLines = append(contentLines, renderGradientText("PULSE", true))
	}
	if width >= 44 {
		contentLines = append(contentLines,
			lipgloss.NewStyle().Foreground(lipgloss.Color(colSoftText)).Render("Enter a URL above and press ")+
				lipgloss.NewStyle().Foreground(lipgloss.Color(colPink)).Bold(true).Render("Enter")+
				lipgloss.NewStyle().Foreground(lipgloss.Color(colSoftText)).Render(" to send"),
		)
	} else {
		contentLines = append(contentLines,
			lipgloss.NewStyle().Foreground(lipgloss.Color(colSoftText)).Render("Enter URL & press ")+
				lipgloss.NewStyle().Foreground(lipgloss.Color(colPink)).Bold(true).Render("Enter"),
		)
	}
	if width >= 62 && height >= 12 {
		contentLines = append(contentLines,
			lipgloss.NewStyle().Foreground(lipgloss.Color(colMuted)).Render("Responses are auto-folded, secret-redacted, and cached offline"),
		)
	}
	if statsLine != "" && lipgloss.Width(statsLine) <= width {
		contentLines = append(contentLines, "", statsLine)
	}
	if updateLine != "" && lipgloss.Width(updateLine) <= width && len(contentLines)+2 <= height {
		contentLines = append(contentLines, "", updateLine)
	}

	topPad := (height - len(contentLines)) / 2
	if topPad < 0 {
		topPad = 0
	}

	var rows []string
	for r := 0; r < height; r++ {
		ci := r - topPad
		var center string
		if ci >= 0 && ci < len(contentLines) {
			center = contentLines[ci]
		}
		if lipgloss.Width(center) > width {
			center = lipgloss.NewStyle().MaxWidth(width).Render(center)
		}
		centerW := lipgloss.Width(center)
		padL := (width - centerW) / 2
		if padL < 0 {
			padL = 0
		}
		padR := width - padL - centerW
		if padR < 0 {
			padR = 0
		}

		leftStr := renderMarginWithParticles(0, padL, rowParticle[r], tick, sparkleShades)
		rightStr := renderMarginWithParticles(padL+centerW, padR, rowParticle[r], tick, sparkleShades)
		rows = append(rows, leftStr+center+rightStr)
	}

	return strings.Join(rows, "\n")
}

func renderMarginWithParticles(startX, span int, ps []particle, tick int, shades []string) string {
	if span <= 0 {
		return ""
	}
	if len(ps) == 0 {
		return strings.Repeat(" ", span)
	}
	var b strings.Builder
	for i := 0; i < span; i++ {
		x := startX + i
		placed := false
		for _, p := range ps {
			if p.x == x {
				shade := shades[(tick+p.phase)%len(shades)]
				g := p.glyph
				if (tick+p.phase)%7 == 0 {
					g = particleGlyphs[(tick+p.phase)%len(particleGlyphs)]
				}
				b.WriteString(lipgloss.NewStyle().Foreground(lipgloss.Color(shade)).Render(string(g)))
				placed = true
				break
			}
		}
		if !placed {
			b.WriteByte(' ')
		}
	}
	return b.String()
}
