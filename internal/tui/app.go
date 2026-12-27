package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/curl"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/mcp"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
)

type viewMode int

const (
	viewSend viewMode = iota
	viewTests
	viewHistory
	viewMCP
)

var viewTitles = []string{"Send", "Tests", "History", "MCP"}
var httpMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"}
var respModes = []string{"Summary", "Schema", "Headers", "Raw", "Diff"}

// Async Tea messages.
type ambientTickMsg time.Time

type requestDoneMsg struct {
	seq      int
	meta     store.EntryMeta
	analysis *shrink.Analysis
	raw      string
	diffText string
	err      error
}

type suiteDoneMsg struct {
	seq    int
	report *collection.RunReport
	err    error
}

type inspectDoneMsg struct {
	seq      int
	meta     store.EntryMeta
	analysis *shrink.Analysis
	raw      string
	diffText string
	pickOut  string
	err      error
}

type model struct {
	version string
	theme   theme
	width   int
	height  int
	tick    int

	// Core services
	client *httpclient.Client
	store  *store.Store

	// Top-level navigation (3 clear views)
	view     viewMode
	respMode int // 0..4 (Summary, Schema, Headers, Raw, Diff)

	// Send view state
	methodIdx  int
	urlInput   textinput.Model
	hdrInput   textinput.Model
	bodyInput  textinput.Model
	fullBody   string // multiline body from $EDITOR (when non-empty, used verbatim on send)
	pickInput  textinput.Model
	showExtras bool // Collapsible Headers/Body drawer (hidden by default for clean UI)
	showFilter bool // Inline offline JSON --pick bar
	focusZone  int  // 0=url, 1=headers, 2=body, 3=response, 4=filter

	// Activity state
	loading     bool
	notice      string
	reqSeq      int
	cancelReq   context.CancelFunc
	interactive bool

	// Active response
	hasResp     bool
	curMeta     store.EntryMeta
	curAnalysis *shrink.Analysis
	curRaw      string
	curDiff     string
	curPickOut  string
	curErr      string
	curSavedTok int64
	curSavedPct int64
	viewport    viewport.Model
	vpReady     bool

	// Tests (Collections)
	collections []*collection.Collection
	colIdx      int
	stepIdx     int
	lastReport  *collection.RunReport
	stepStatus  map[string]collection.StepResult

	// History
	history    []store.EntryMeta
	historyIdx int

	// Environments (cycled via Ctrl+E or click)
	envNames   []string
	envIdx     int
	activeEnv  string
	envPreview []envKV

	// Cumulative token savings (shared across CLI & TUI via store)
	stats store.TokenStats

	// Overlays (Command Palette Ctrl+K & Environments modal Ctrl+E)
	showPalette  bool
	paletteInput textinput.Model
	paletteIdx   int
	showEnvModal bool

	// MCP Setup view
	mcpBin     string
	mcpClients []mcp.ClientTarget
	mcpIdx     int
}

// Run launches Pulse's redesigned interactive TUI with mouse support.
func Run(version string) error {
	m := newModel(version)
	m.interactive = true
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	finalModel, err := p.Run()
	if fm, ok := finalModel.(model); ok && fm.cancelReq != nil {
		fm.cancelReq()
	}
	return err
}

func newModel(version string) model {
	th := newTheme()
	st, _ := store.Open("")

	urlIn := textinput.New()
	urlIn.Placeholder = "https://httpbin.org/json"
	urlIn.Prompt = ""
	urlIn.CharLimit = 2048
	urlIn.Focus()

	hdrIn := textinput.New()
	hdrIn.Placeholder = "Authorization: Bearer {{API_TOKEN}}, Accept: application/json"
	hdrIn.Prompt = "Headers  "
	hdrIn.CharLimit = 2048

	bodyIn := textinput.New()
	bodyIn.Placeholder = `{"hello": "pulse"}`
	bodyIn.Prompt = "Body     "
	bodyIn.CharLimit = 8192

	pickIn := textinput.New()
	pickIn.Placeholder = ".items[0:3].{id,name}  (Enter to filter offline)"
	pickIn.Prompt = "Filter › "
	pickIn.CharLimit = 256

	palIn := textinput.New()
	palIn.Placeholder = "Type a command…"
	palIn.Prompt = "› "
	palIn.CharLimit = 128

	m := model{
		version:      version,
		theme:        th,
		client:       httpclient.NewClient(),
		store:        st,
		urlInput:     urlIn,
		hdrInput:     hdrIn,
		bodyInput:    bodyIn,
		pickInput:    pickIn,
		paletteInput: palIn,
		stepStatus:   make(map[string]collection.StepResult),
	}

	m.loadCollections()
	m.refreshHistory()
	m.loadEnvironments()
	m.refreshMCPClients()
	if m.store != nil {
		m.stats = m.store.ReadStats()
	}
	return m
}

func ambientTickCmd() tea.Cmd {
	return tea.Tick(260*time.Millisecond, func(t time.Time) tea.Msg {
		return ambientTickMsg(t)
	})
}

func (m *model) loadCollections() {
	files := collection.Discover(".")
	m.collections = nil
	for _, f := range files {
		if col, err := collection.Load(f); err == nil {
			m.collections = append(m.collections, col)
		}
	}
	if m.colIdx >= len(m.collections) {
		m.colIdx = 0
	}
}

func (m *model) refreshHistory() {
	if m.store == nil {
		return
	}
	if list, err := m.store.List(50); err == nil {
		m.history = list
		if m.historyIdx >= len(m.history) && len(m.history) > 0 {
			m.historyIdx = len(m.history) - 1
		}
	}
}

func (m *model) loadEnvironments() {
	envSet := map[string]bool{"default": true}
	for _, c := range m.collections {
		if c.Env != "" {
			envSet[c.Env] = true
		}
		for name := range c.Environments {
			envSet[name] = true
		}
	}
	m.envNames = make([]string, 0, len(envSet))
	for name := range envSet {
		m.envNames = append(m.envNames, name)
	}
	sort.Strings(m.envNames)
	if m.activeEnv == "" && len(m.envNames) > 0 {
		m.activeEnv = m.envNames[0]
	}
}

func (m model) Init() tea.Cmd {
	return tea.Batch(textinput.Blink, ambientTickCmd())
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case ambientTickMsg:
		// Gently tick for subtle welcome particles or in-flight ECG pulse wave.
		m.tick++
		return m, ambientTickCmd()

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.resizeLayout()
		m.syncViewport()
		return m, nil

	case requestDoneMsg:
		if msg.seq != 0 && msg.seq != m.reqSeq {
			return m, nil // ignore stale out-of-order response
		}
		m.loading = false
		if msg.err != nil {
			m.curErr = msg.err.Error()
			m.notice = "Request failed"
			m.hasResp = false
			m.curSavedTok, m.curSavedPct = 0, 0
		} else {
			m.curErr = ""
			m.curMeta = msg.meta
			m.curAnalysis = msg.analysis
			m.curRaw = msg.raw
			m.curDiff = msg.diffText
			m.curPickOut = ""
			m.hasResp = true
			m.computeCurSavings()
			m.notice = fmt.Sprintf("%s · %dms", msg.meta.Status, msg.meta.Timings.TotalMs)
			m.refreshHistory()
			if m.store != nil {
				m.stats = m.store.ReadStats()
			}
			if m.vpReady {
				m.viewport.GotoTop()
			}
		}
		m.resizeLayout()
		m.syncViewport()
		return m, nil

	case suiteDoneMsg:
		if msg.seq != 0 && msg.seq != m.reqSeq {
			return m, nil
		}
		m.loading = false
		if msg.err != nil {
			m.curErr = msg.err.Error()
			m.notice = "Suite failed"
		} else {
			m.curErr = ""
			m.lastReport = msg.report
			for _, st := range msg.report.Steps {
				m.stepStatus[st.Name] = st
				if st.Analysis != nil {
					m.curMeta = st.Meta
					m.curAnalysis = st.Analysis
					m.hasResp = true
					m.computeCurSavings()
				}
			}
			if msg.report.Failed == 0 {
				m.notice = fmt.Sprintf("All %d tests passed (%dms)", msg.report.Passed, msg.report.DurationMs)
			} else {
				m.notice = fmt.Sprintf("%d/%d passed, %d failed", msg.report.Passed, msg.report.Total, msg.report.Failed)
			}
			m.refreshHistory()
			if m.store != nil {
				m.stats = m.store.ReadStats()
			}
		}
		m.syncViewport()
		return m, nil

	case inspectDoneMsg:
		if msg.seq != 0 && msg.seq != m.reqSeq {
			return m, nil
		}
		m.loading = false
		if msg.err != nil {
			m.curErr = msg.err.Error()
		} else {
			m.curErr = ""
			m.curMeta = msg.meta
			m.curAnalysis = msg.analysis
			m.curRaw = msg.raw
			if msg.diffText != "" {
				m.curDiff = msg.diffText
			}
			m.curPickOut = msg.pickOut
			m.hasResp = true
			m.computeCurSavings()
			if m.vpReady {
				m.viewport.GotoTop()
			}
		}
		m.syncViewport()
		return m, nil

	case editorDoneMsg:
		if msg.err != nil {
			m.notice = "Editor failed: " + msg.err.Error()
		} else {
			m.fullBody = msg.content
			m.bodyInput.SetValue(compactOneLineBody(msg.content))
			m.showExtras = true
			m.resizeLayout()
			m.notice = fmt.Sprintf("Body updated (%dB)", len(msg.content))
		}
		return m, nil

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	if m.vpReady {
		var cmd tea.Cmd
		m.viewport, cmd = m.viewport.Update(msg)
		return m, cmd
	}
	return m, nil
}

func twoPaneWidths(w int) (int, int) {
	leftW := w / 3
	if w >= 72 && leftW < 28 {
		leftW = 28
	}
	if leftW < 14 {
		leftW = 14
	}
	rightW := w - leftW - 5
	if rightW < 14 {
		rightW = 14
		leftW = w - rightW - 5
		if leftW < 10 {
			leftW = 10
		}
	}
	return leftW, rightW
}

func (m *model) computeCurSavings() {
	m.curSavedTok, m.curSavedPct = 0, 0
	if !m.hasResp || m.curAnalysis == nil {
		return
	}
	rawTok := estimateRawTokens(m.curMeta)
	sumTok := int64(shrink.EstimateTokens(agent.FormatResponse(m.curMeta, m.curAnalysis, agent.FormatOptions{MaxTokens: 500})))
	if rawTok > sumTok && rawTok > 0 {
		m.curSavedTok = rawTok - sumTok
		m.curSavedPct = (m.curSavedTok * 100) / rawTok
	}
}

func (m *model) refreshEnvPreview() {
	m.envPreview = collectEnvPreview(m.collections, m.activeEnv)
}

func (m *model) restoreFocus() {
	if m.view == viewSend {
		m.setFocus(m.focusZone)
	}
}

func (m *model) nextReqCtx() (context.Context, int) {
	if m.cancelReq != nil {
		m.cancelReq()
	}
	m.reqSeq++
	ctx, cancel := context.WithCancel(context.Background())
	m.cancelReq = cancel
	return ctx, m.reqSeq
}

func (m *model) resizeLayout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	inW := m.width - 30
	if inW < 10 {
		inW = 10
	}
	hdrW := m.width - 18
	if hdrW < 8 {
		hdrW = 8
	}
	pickW := m.width - 20
	if pickW < 8 {
		pickW = 8
	}
	m.urlInput.Width = inW
	m.hdrInput.Width = hdrW
	m.bodyInput.Width = hdrW
	m.pickInput.Width = pickW

	vpW := m.width - 8
	if m.view != viewSend {
		_, rightW := twoPaneWidths(m.width)
		vpW = rightW - 4
	}
	if vpW < 12 {
		vpW = 12
	}

	overhead := 15 // top bar + divider + request bar(3) + card borders(2) + hdr+wf+gap+tabs+hr(6) + footer
	if m.view == viewSend && m.showExtras {
		overhead += 4
	}
	if m.view == viewSend && m.showFilter {
		overhead += 2
	}
	if m.view != viewSend {
		overhead = 10
	}
	vpH := m.height - overhead
	if vpH < 1 {
		vpH = 1
	}
	if !m.vpReady {
		m.viewport = viewport.New(vpW, vpH)
		m.vpReady = true
	} else {
		m.viewport.Width = vpW
		m.viewport.Height = vpH
	}
}

func (m model) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	if m.width <= 0 || m.height <= 0 {
		return m, nil
	}
	// Block background mouse clicks while a modal overlay is open.
	if m.showPalette || m.showEnvModal {
		return m, nil
	}
	// Scroll wheel always scrolls the response viewport smoothly.
	if msg.Button == tea.MouseButtonWheelUp || msg.Button == tea.MouseButtonWheelDown {
		if m.vpReady {
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd
		}
		return m, nil
	}
	if msg.Action != tea.MouseActionPress || msg.Button != tea.MouseButtonLeft {
		return m, nil
	}

	// Row 0: Top navigation bar clicks (computed from exact rendered widths)
	if msg.Y == 0 {
		envName := m.activeEnv
		if envName == "" {
			envName = "default"
		}
		envW := lipgloss.Width(m.theme.envChip.Render("env: " + envName))
		if msg.X >= m.width-envW {
			m.showEnvModal = true
			m.showPalette = false
			m.blurInputs()
			m.refreshEnvPreview()
			return m, nil
		}
		x := lipgloss.Width(renderBrandMark(m.tick, m.loading)) + 2
		sepW := lipgloss.Width(m.theme.muted.Render(" · "))
		for i, name := range viewTitles {
			var rendered string
			if viewMode(i) == m.view {
				rendered = m.theme.navActive.Render(name)
			} else {
				rendered = m.theme.navIdle.Render(name)
			}
			itemW := lipgloss.Width(rendered)
			if msg.X >= x && msg.X < x+itemW {
				return m, m.switchView(viewMode(i))
			}
			x += itemW + sepW
		}
	}

	// Send view request bar clicks (rows 2-4): method chip, URL bar, Send button
	if m.view == viewSend && msg.Y >= 2 && msg.Y <= 4 {
		methodW := lipgloss.Width(m.theme.methodChip(httpMethods[m.methodIdx])) + 3
		sendW := lipgloss.Width(m.theme.sendBtn.Render("⏎ Send")) + 3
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

	// Clickable response sub-tabs row when a response is shown in Send view
	if m.view == viewSend && m.hasResp {
		tabY := 10
		if m.showExtras {
			tabY += 4
		}
		if msg.Y == tabY {
			x := 2 // card border (1) + padding (1)
			for i, name := range respModes {
				var rendered string
				if i == m.respMode {
					rendered = m.theme.chipActive.Render(name)
				} else {
					rendered = m.theme.chip.Render(name)
				}
				tw := lipgloss.Width(rendered)
				if msg.X >= x && msg.X < x+tw {
					m.respMode = i
					m.syncViewport()
					return m, nil
				}
				x += tw + 2 // "  " separator
			}
		}
	}

	return m, nil
}

func (m model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// Always-available global shortcuts (work even while typing!)
	switch key {
	case "ctrl+c":
		if m.cancelReq != nil {
			m.cancelReq()
		}
		return m, tea.Quit
	case "ctrl+k":
		m.showPalette = !m.showPalette
		m.showEnvModal = false
		if m.showPalette {
			m.blurInputs()
			m.paletteInput.SetValue("")
			m.paletteInput.Focus()
			m.paletteIdx = 0
		} else {
			m.paletteInput.Blur()
			m.restoreFocus()
		}
		return m, nil
	case "ctrl+e":
		m.showEnvModal = !m.showEnvModal
		m.showPalette = false
		if m.showEnvModal {
			m.blurInputs()
			m.refreshEnvPreview()
		} else {
			m.restoreFocus()
		}
		return m, nil
	case "f1", "ctrl+1":
		m.showPalette, m.showEnvModal = false, false
		return m, m.switchView(viewSend)
	case "f2", "ctrl+2":
		m.showPalette, m.showEnvModal = false, false
		return m, m.switchView(viewTests)
	case "f3", "ctrl+3":
		m.showPalette, m.showEnvModal = false, false
		return m, m.switchView(viewHistory)
	case "f4", "ctrl+4", "ctrl+g":
		m.showPalette, m.showEnvModal = false, false
		return m, m.switchView(viewMCP)
	case "ctrl+m":
		m.methodIdx = (m.methodIdx + 1) % len(httpMethods)
		return m, nil
	case "ctrl+b":
		if m.view == viewSend {
			m.showExtras = !m.showExtras
			if m.showExtras {
				m.setFocus(1)
			} else {
				m.setFocus(0)
			}
			m.resizeLayout()
			return m, nil
		}
	case "ctrl+f":
		if m.view == viewSend && m.hasResp {
			m.showFilter = !m.showFilter
			if m.showFilter {
				m.setFocus(4)
			} else {
				m.curPickOut = ""
				m.setFocus(3)
				m.syncViewport()
			}
			m.resizeLayout()
			return m, nil
		}
	case "ctrl+o":
		if m.view == viewSend {
			return m, m.openBodyInEditorCmd()
		}
	case "ctrl+s":
		if m.view == viewSend {
			name, file, err := m.saveCurrentRequestToCollection()
			if err != nil {
				m.notice = "Save failed: " + err.Error()
			} else {
				m.notice = fmt.Sprintf("Saved %q -> %s", name, file)
			}
			return m, nil
		}
	}

	// Handle active Command Palette overlay
	if m.showPalette {
		return m.updatePalette(msg)
	}
	// Handle active Environment modal overlay
	if m.showEnvModal {
		return m.updateEnvModal(msg)
	}

	isTyping := m.view == viewSend && (m.focusZone == 0 || m.focusZone == 1 || m.focusZone == 2 || m.focusZone == 4)

	if key == "esc" && isTyping {
		m.setFocus(3)
		return m, nil
	}

	// Single-key shortcuts ONLY when not typing into a text input.
	if !isTyping {
		switch key {
		case "q":
			if m.cancelReq != nil {
				m.cancelReq()
			}
			return m, tea.Quit
		case "1":
			return m, m.switchView(viewSend)
		case "2":
			return m, m.switchView(viewTests)
		case "3":
			return m, m.switchView(viewHistory)
		case "4":
			return m, m.switchView(viewMCP)
		case "left":
			if m.view != viewMCP && m.hasResp && m.respMode > 0 {
				m.respMode--
				m.syncViewport()
				return m, nil
			}
		case "right":
			if m.view != viewMCP && m.hasResp && m.respMode < len(respModes)-1 {
				m.respMode++
				m.syncViewport()
				return m, nil
			}
		case "y":
			if m.view != viewMCP && m.hasResp {
				txt := m.currentResponseCopyText()
				m.notice = "Copied response to clipboard"
				return m, copyOSC52(txt, m.interactive)
			}
		case "C":
			if m.view != viewMCP && m.hasResp {
				cmdStr := curl.ExportCurl(m.curMeta)
				m.notice = "Copied curl command to clipboard"
				return m, copyOSC52(cmdStr, m.interactive)
			}
		}
	}

	switch m.view {
	case viewSend:
		return m.updateSend(msg, isTyping)
	case viewTests:
		return m.updateTests(msg)
	case viewHistory:
		return m.updateHistory(msg)
	case viewMCP:
		return m.updateMCP(msg)
	}
	return m, nil
}

func (m model) updateSend(msg tea.KeyMsg, isTyping bool) (tea.Model, tea.Cmd) {
	key := msg.String()

	if key == "tab" {
		m.cycleSendFocus(1)
		return m, nil
	}
	if key == "shift+tab" {
		m.cycleSendFocus(-1)
		return m, nil
	}

	if !isTyping {
		switch key {
		case "u", "i":
			m.setFocus(0)
			return m, nil
		case "m":
			m.methodIdx = (m.methodIdx + 1) % len(httpMethods)
			return m, nil
		case "b":
			m.showExtras = !m.showExtras
			if m.showExtras {
				m.setFocus(1)
			}
			m.resizeLayout()
			return m, nil
		case "/":
			if m.hasResp {
				m.showFilter = true
				m.setFocus(4)
				m.resizeLayout()
			}
			return m, nil
		case "enter":
			return m, m.sendRequestCmd()
		}
		if m.vpReady {
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd
		}
		return m, nil
	}

	// Typing inside URL / Headers / Body / Filter
	if key == "enter" {
		if m.focusZone == 4 {
			m.setFocus(3)
			if m.hasResp && m.curMeta.ID != "" {
				return m, m.inspectRefCmd(m.curMeta.ID, m.pickInput.Value())
			}
			return m, nil
		}
		m.setFocus(3)
		return m, m.sendRequestCmd()
	}

	var cmd tea.Cmd
	switch m.focusZone {
	case 0:
		m.urlInput, cmd = m.urlInput.Update(msg)
	case 1:
		m.hdrInput, cmd = m.hdrInput.Update(msg)
	case 2:
		prev := m.bodyInput.Value()
		m.bodyInput, cmd = m.bodyInput.Update(msg)
		if m.bodyInput.Value() != prev {
			m.fullBody = "" // inline edit overrides prior $EDITOR buffer
		}
	case 4:
		m.pickInput, cmd = m.pickInput.Update(msg)
	}
	return m, cmd
}

func (m model) updateTests(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if len(m.collections) == 0 {
		switch msg.String() {
		case "n":
			if err := writeStarterCollection("pulse.yaml"); err == nil {
				m.loadCollections()
				m.loadEnvironments()
				m.notice = "Created starter pulse.yaml"
			}
		case "r":
			m.loadCollections()
		}
		return m, nil
	}
	col := m.collections[m.colIdx]
	switch msg.String() {
	case "j", "down":
		if m.stepIdx < len(col.Requests)-1 {
			m.stepIdx++
			m.selectTestStep()
		}
	case "k", "up":
		if m.stepIdx > 0 {
			m.stepIdx--
			m.selectTestStep()
		}
	case "enter":
		if m.stepIdx < len(col.Requests) {
			m.loading = true
			m.notice = "Running " + col.Requests[m.stepIdx].Name
			return m, m.runSuiteCmd(col, col.Requests[m.stepIdx].Name)
		}
	case "r":
		m.loading = true
		m.notice = "Running " + col.Name
		return m, m.runSuiteCmd(col, "")
	case "e":
		if m.stepIdx < len(col.Requests) {
			step := col.Requests[m.stepIdx]
			u := step.URL
			if !strings.Contains(u, "://") && col.BaseURL != "" {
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
			m.view = viewSend
			m.setFocus(0)
			m.resizeLayout()
			m.notice = "Loaded step " + step.Name + " into Send"
		}
	case "[":
		if m.colIdx > 0 {
			m.colIdx--
			m.stepIdx = 0
		}
	case "]":
		if m.colIdx < len(m.collections)-1 {
			m.colIdx++
			m.stepIdx = 0
		}
	default:
		if m.vpReady {
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m *model) selectTestStep() {
	if len(m.collections) == 0 {
		return
	}
	col := m.collections[m.colIdx]
	if m.stepIdx >= len(col.Requests) {
		return
	}
	step := col.Requests[m.stepIdx]
	if res, ok := m.stepStatus[step.Name]; ok && res.Analysis != nil {
		m.curMeta = res.Meta
		m.curAnalysis = res.Analysis
		m.hasResp = true
		m.syncViewport()
	}
}

func (m model) updateHistory(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if len(m.history) == 0 {
		return m, nil
	}
	switch msg.String() {
	case "j", "down":
		if m.historyIdx < len(m.history)-1 {
			m.historyIdx++
			return m, m.inspectRefCmd(m.history[m.historyIdx].ID, "")
		}
	case "k", "up":
		if m.historyIdx > 0 {
			m.historyIdx--
			return m, m.inspectRefCmd(m.history[m.historyIdx].ID, "")
		}
	case "enter":
		// Open this historical request back in Send view.
		e := m.history[m.historyIdx]
		m.urlInput.SetValue(e.URL)
		for i, meth := range httpMethods {
			if meth == e.Method {
				m.methodIdx = i
				break
			}
		}
		m.view = viewSend
		m.setFocus(3)
		m.resizeLayout()
		return m, m.inspectRefCmd(e.ID, "")
	case "d":
		m.respMode = 4 // Switch straight to Diff panel!
		m.syncViewport()
		return m, nil
	case "c":
		if m.store != nil {
			_ = m.store.ClearHistory()
			m.refreshHistory()
			m.hasResp = false
			m.notice = "History cleared (token stats kept)"
			m.syncViewport()
		}
	default:
		if m.vpReady {
			var cmd tea.Cmd
			m.viewport, cmd = m.viewport.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m *model) switchView(v viewMode) tea.Cmd {
	m.view = v
	m.blurInputs()
	if v == viewSend {
		m.setFocus(0)
	}
	m.resizeLayout()
	if v == viewHistory {
		m.refreshHistory()
		if len(m.history) > 0 {
			return m.inspectRefCmd(m.history[m.historyIdx].ID, "")
		}
	}
	if v == viewMCP {
		m.refreshMCPClients()
	}
	m.syncViewport()
	return nil
}

func (m *model) cycleEnv() {
	if len(m.envNames) == 0 {
		return
	}
	m.envIdx = (m.envIdx + 1) % len(m.envNames)
	m.activeEnv = m.envNames[m.envIdx]
	m.notice = "Environment: " + m.activeEnv
}

func (m *model) cycleSendFocus(dir int) {
	zones := []int{0}
	if m.showExtras {
		zones = append(zones, 1, 2)
	}
	if m.showFilter {
		zones = append(zones, 4)
	}
	zones = append(zones, 3)

	cur := 0
	for i, z := range zones {
		if z == m.focusZone {
			cur = i
			break
		}
	}
	next := (cur + dir + len(zones)) % len(zones)
	m.setFocus(zones[next])
}

func (m *model) setFocus(zone int) {
	m.focusZone = zone
	m.blurInputs()
	switch zone {
	case 0:
		m.urlInput.Focus()
	case 1:
		m.hdrInput.Focus()
	case 2:
		m.bodyInput.Focus()
	case 4:
		m.pickInput.Focus()
	}
}

func (m *model) blurInputs() {
	m.urlInput.Blur()
	m.hdrInput.Blur()
	m.bodyInput.Blur()
	m.pickInput.Blur()
}

// --- Async commands ---

// splitHeaderSpecs splits headers separated by ';', '\n', or ',' when the next segment
// starts with a valid header token followed by ':' (preserving commas inside header values).
func splitHeaderSpecs(raw string) [][2]string {
	var out [][2]string
	for _, block := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == ';' }) {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		// Split on ", " only when the following token is a plausible Header-Name:.
		parts := strings.Split(block, ",")
		var merged []string
		for _, p := range parts {
			trim := strings.TrimSpace(p)
			if len(merged) == 0 || looksLikeHeaderEntry(trim) {
				merged = append(merged, trim)
			} else {
				merged[len(merged)-1] += ", " + trim
			}
		}
		for _, entry := range merged {
			if k, v, ok := strings.Cut(entry, ":"); ok {
				k = strings.TrimSpace(k)
				v = strings.TrimSpace(v)
				if k != "" {
					out = append(out, [2]string{k, v})
				}
			}
		}
	}
	return out
}

func looksLikeHeaderEntry(s string) bool {
	k, _, ok := strings.Cut(s, ":")
	if !ok {
		return false
	}
	k = strings.TrimSpace(k)
	if k == "" || len(k) > 64 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		okCh := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !okCh {
			return false
		}
	}
	return true
}

func (m model) effectiveBody() string {
	if m.fullBody != "" {
		return m.fullBody
	}
	return m.bodyInput.Value()
}

func (m *model) sendRequestCmd() tea.Cmd {
	rawURL := strings.TrimSpace(m.urlInput.Value())
	if rawURL == "" {
		rawURL = "https://httpbin.org/json"
		m.urlInput.SetValue(rawURL)
	}
	method := httpMethods[m.methodIdx]
	hdrRaw := m.hdrInput.Value()
	bodyRaw := m.effectiveBody()
	envName := m.activeEnv
	if envName == "default" {
		envName = ""
	}
	m.loading = true
	m.notice = "Sending " + method + " " + rawURL
	ctx, seq := m.nextReqCtx()

	return func() tea.Msg {
		redactor := security.NewRedactor()
		vars := security.LoadEnv(".", envName, redactor)
		urlExpanded := collection.Interpolate(rawURL, vars)

		hdrs := make(http.Header)
		for _, kv := range splitHeaderSpecs(hdrRaw) {
			k := kv[0]
			v := collection.Interpolate(kv[1], vars)
			hdrs.Add(k, v)
			if security.IsSensitiveHeader(k) {
				redactor.RegisterHeaderSecrets(k, v)
			}
		}

		var bodyReader io.Reader
		if strings.TrimSpace(bodyRaw) != "" {
			bExp := collection.Interpolate(bodyRaw, vars)
			bodyReader = strings.NewReader(bExp)
			if hdrs.Get("Content-Type") == "" && (strings.HasPrefix(strings.TrimSpace(bExp), "{") || strings.HasPrefix(strings.TrimSpace(bExp), "[")) {
				hdrs.Set("Content-Type", "application/json")
			}
		}

		var prevID string
		if m.store != nil {
			if pm, err := m.store.Resolve("@last"); err == nil {
				prevID = pm.ID
			}
		}

		var (
			analysis *shrink.Analysis
			rawBuf   bytes.Buffer
		)
		res, err := m.client.Do(ctx, httpclient.Request{
			Method:          method,
			URL:             urlExpanded,
			Headers:         hdrs,
			Body:            bodyReader,
			FollowRedirects: true,
		}, m.store, redactor, func(meta store.EntryMeta, body io.Reader) error {
			tee := io.TeeReader(body, &capWriter{w: &rawBuf, max: 64 * 1024})
			a, aErr := shrink.Analyze(meta, tee, shrink.Options{
				MaxTokens:  600,
				HeaderMode: shrink.HeadersAll,
			})
			analysis = a
			return aErr
		})
		if err != nil {
			return requestDoneMsg{seq: seq, err: err}
		}

		var diffText string
		if prevID != "" && m.store != nil && res.Cached {
			diffText = computeDiffText(m.store, prevID, res.Meta.ID)
		}

		if m.store != nil && analysis != nil {
			summary := agent.FormatResponse(res.Meta, analysis, agent.FormatOptions{MaxTokens: 500})
			rawTok := estimateRawTokens(res.Meta)
			outTok := int64(shrink.EstimateTokens(summary))
			m.store.RecordSavings(rawTok, outTok)
		}

		return requestDoneMsg{
			seq:      seq,
			meta:     res.Meta,
			analysis: analysis,
			raw:      prettyPreview(security.StripANSI(redactor.RedactString(rawBuf.String()))),
			diffText: diffText,
		}
	}
}

func (m *model) runSuiteCmd(col *collection.Collection, only string) tea.Cmd {
	envName := m.activeEnv
	if envName == "default" {
		envName = ""
	}
	ctx, seq := m.nextReqCtx()
	return func() tea.Msg {
		rep, err := collection.Run(ctx, col, m.client, m.store, collection.RunOptions{
			Env:  envName,
			Only: only,
		})
		if err == nil && rep != nil && m.store != nil {
			repOut := agent.FormatRunReport(rep, false, agent.FormatOptions{MaxTokens: 600})
			var rawSum int64
			for _, st := range rep.Steps {
				rawSum += estimateRawTokens(st.Meta)
			}
			m.store.RecordSavings(rawSum, int64(shrink.EstimateTokens(repOut)))
		}
		return suiteDoneMsg{seq: seq, report: rep, err: err}
	}
}

func (m *model) inspectRefCmd(ref, pickExpr string) tea.Cmd {
	_, seq := m.nextReqCtx()
	return func() tea.Msg {
		if m.store == nil {
			return inspectDoneMsg{seq: seq, err: fmt.Errorf("cache unavailable")}
		}
		f, meta, err := m.store.OpenBody(ref)
		if err != nil {
			return inspectDoneMsg{seq: seq, err: err}
		}
		defer f.Close()

		var rawBuf bytes.Buffer
		tee := io.TeeReader(f, &capWriter{w: &rawBuf, max: 64 * 1024})
		a, err := shrink.Analyze(meta, tee, shrink.Options{
			MaxTokens:  600,
			HeaderMode: shrink.HeadersAll,
		})
		if err != nil {
			return inspectDoneMsg{seq: seq, err: err}
		}
		var pickOut string
		if strings.TrimSpace(pickExpr) != "" {
			val, pErr := shrink.Pick(bytes.NewReader(rawBuf.Bytes()), pickExpr)
			if pErr != nil {
				pickOut = "Filter error: " + pErr.Error()
			} else {
				b, _ := json.MarshalIndent(val, "", "  ")
				pickOut = string(b)
			}
		}
		diffText := computeDiffText(m.store, "@prev", meta.ID)
		return inspectDoneMsg{
			seq:      seq,
			meta:     meta,
			analysis: a,
			raw:      prettyPreview(security.StripANSI(rawBuf.String())),
			diffText: diffText,
			pickOut:  pickOut,
		}
	}
}

func computeDiffText(st *store.Store, refA, refB string) string {
	if st == nil || refA == refB {
		return ""
	}
	fA, mA, errA := st.OpenBody(refA)
	if errA != nil {
		return ""
	}
	defer fA.Close()
	fB, mB, errB := st.OpenBody(refB)
	if errB != nil {
		return ""
	}
	defer fB.Close()
	if mA.ID == mB.ID {
		return ""
	}
	d, err := shrink.Diff(mA, fA, mB, fB)
	if err != nil {
		return ""
	}
	return shrink.FormatDiff(d)
}

func (m *model) syncViewport() {
	if !m.vpReady {
		return
	}
	if m.curErr != "" {
		m.viewport.SetContent(m.theme.fail.Render("✗ Request failed\n\n") + m.theme.soft.Render(m.curErr))
		return
	}
	if !m.hasResp || m.curAnalysis == nil {
		m.viewport.SetContent("")
		return
	}

	var b strings.Builder
	if m.curPickOut != "" {
		b.WriteString(m.theme.label.Render("Filtered ("+m.pickInput.Value()+")") + "\n")
		b.WriteString(m.curPickOut + "\n\n")
	}

	switch m.respMode {
	case 0: // Summary (true agent view with signal-only headers)
		sumAnalysis := *m.curAnalysis
		sumAnalysis.Headers, sumAnalysis.OmittedHdr = shrink.FilterHeaders(m.curMeta.Headers, shrink.HeadersSignal)
		summary := agent.FormatResponse(m.curMeta, &sumAnalysis, agent.FormatOptions{MaxTokens: 500})
		b.WriteString(summary)
	case 1: // Schema
		if m.curAnalysis.Schema != "" {
			b.WriteString(m.theme.label.Render("JSON Schema") + "\n\n")
			b.WriteString(m.curAnalysis.Schema)
		} else {
			b.WriteString(m.theme.muted.Render("No JSON schema for " + m.curAnalysis.Kind + " response."))
		}
	case 2: // Headers
		b.WriteString(m.theme.label.Render("Response Headers") + " " + m.theme.muted.Render("(secrets redacted)") + "\n\n")
		for _, kv := range m.curAnalysis.Headers {
			b.WriteString(m.theme.highlight.Render(kv.Key) + m.theme.muted.Render(": ") + m.theme.soft.Render(kv.Value) + "\n")
		}
	case 3: // Raw (with pink/purple JSON syntax highlighting)
		if m.curRaw != "" {
			b.WriteString(highlightJSON(m.curRaw))
		} else {
			b.WriteString(m.theme.muted.Render("<empty response body>"))
		}
	case 4: // Diff
		if m.curDiff != "" {
			b.WriteString(m.styleDiff(m.curDiff))
		} else {
			b.WriteString(m.theme.muted.Render("Send at least 2 requests to compare changes."))
		}
	}
	// Hard-wrap content to viewport width so no line ever soft-wraps inside the terminal.
	vpContent := b.String()
	if m.viewport.Width > 4 {
		vpContent = lipgloss.NewStyle().Width(m.viewport.Width).Render(vpContent)
	}
	m.viewport.SetContent(vpContent)
}

func (m model) styleDiff(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "+ "):
			lines[i] = m.theme.pass.Render(l)
		case strings.HasPrefix(l, "- "):
			lines[i] = m.theme.fail.Render(l)
		case strings.HasPrefix(l, "~ "):
			lines[i] = m.theme.highlight.Render(l)
		}
	}
	return strings.Join(lines, "\n")
}

// --- Views ---

func (m model) View() string {
	w := m.width
	if w <= 0 {
		w = 100
	}
	h := m.height
	if h <= 0 {
		h = 30
	}

	topBar := m.viewTopBar(w)
	divider := m.theme.hr(w)
	footer := m.viewFooter(w)

	// Exact line budget for mainBody so the entire rendered frame NEVER exceeds terminal height h.
	headerLines := lipgloss.Height(topBar) + lipgloss.Height(divider)
	footerLines := lipgloss.Height(footer)
	bodyH := h - headerLines - footerLines
	if bodyH < 6 {
		bodyH = 6
	}

	var mainBody string
	if m.showPalette {
		mainBody = m.viewPaletteOverlay(w, bodyH)
	} else if m.showEnvModal {
		mainBody = m.viewEnvOverlay(w, bodyH)
	} else {
		switch m.view {
		case viewSend:
			mainBody = m.viewSendScreen(w, bodyH)
		case viewTests:
			mainBody = m.viewTestsScreen(w, bodyH)
		case viewHistory:
			mainBody = m.viewHistoryScreen(w, bodyH)
		case viewMCP:
			mainBody = m.viewMCPScreen(w, bodyH)
		}
	}

	// Clamp mainBody strictly to bodyH lines and width w to prevent any AltScreen scroll glitch.
	mainBody = clampLines(mainBody, bodyH, w)
	if curH := lipgloss.Height(mainBody); curH < bodyH {
		mainBody += strings.Repeat("\n", bodyH-curH)
	}

	return topBar + "\n" + divider + "\n" + mainBody + "\n" + footer
}

func clampLines(s string, maxH, maxW int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > maxH && maxH > 0 {
		lines = lines[:maxH]
	}
	for i, l := range lines {
		if lipgloss.Width(l) > maxW && maxW > 0 {
			lines[i] = lipgloss.NewStyle().MaxWidth(maxW).Render(l)
		}
	}
	return strings.Join(lines, "\n")
}

func (m model) viewTopBar(w int) string {
	brand := renderBrandMark(m.tick, m.loading)

	sep := m.theme.muted.Render(" · ")
	navParts := make([]string, len(viewTitles))
	for i, name := range viewTitles {
		if viewMode(i) == m.view {
			navParts[i] = m.theme.navActive.Render(name)
		} else {
			navParts[i] = m.theme.navIdle.Render(name)
		}
	}
	nav := strings.Join(navParts, sep)

	envName := m.activeEnv
	if envName == "" {
		envName = "default"
	}
	envPill := m.theme.envChip.Render("env: " + envName)

	// Token savings badge on the right side of the top bar.
	var statPill string
	if m.stats.SavedTokens() > 0 {
		statPill = m.theme.saveBadge.Render(fmt.Sprintf("↓ %s tok saved (%.0f%%)", formatTokenCount(m.stats.SavedTokens()), m.stats.SavedPercent()))
	} else {
		statPill = m.theme.chip.Render("↓ 0 tok saved")
	}

	left := brand + "  " + nav
	right := statPill + " " + envPill
	if lipgloss.Width(left)+lipgloss.Width(right)+2 > w {
		if m.stats.SavedTokens() > 0 {
			statPill = m.theme.saveBadge.Render(fmt.Sprintf("↓%s", formatTokenCount(m.stats.SavedTokens())))
			right = statPill + " " + envPill
		} else {
			right = envPill
		}
	}
	if lipgloss.Width(left)+lipgloss.Width(right)+2 > w {
		right = envPill
	}
	if lipgloss.Width(left)+lipgloss.Width(right)+2 > w {
		return lipgloss.NewStyle().MaxWidth(w).Render(left)
	}

	gap := w - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	return left + strings.Repeat(" ", gap) + right
}

func (m model) viewSendScreen(w, availH int) string {
	// 1. Clean single-line Request Bar: [GET ▾] [ URL input ] [ ⏎ Send ]
	method := m.theme.methodChip(httpMethods[m.methodIdx])
	sendBtn := m.theme.sendBtn.Render("⏎ Send")
	if m.loading {
		sendBtn = m.theme.chipActive.Render("Sending…")
	}

	barInnerW := w - 4
	if barInnerW < 24 {
		barInnerW = 24
	}
	urlW := barInnerW - lipgloss.Width(method) - lipgloss.Width(sendBtn) - 4
	if urlW < 10 {
		urlW = 10
	}
	urlCell := lipgloss.NewStyle().Width(urlW).Render(m.urlInput.View())
	reqRow := lipgloss.JoinHorizontal(lipgloss.Center, method, "  ", urlCell, " ", sendBtn)

	barStyle := m.theme.card
	if m.focusZone == 0 {
		barStyle = m.theme.cardActive
	}
	reqBar := barStyle.Width(w - 2).Render(reqRow)

	// 2. Optional collapsible Headers / Body drawer (hidden by default!)
	var parts []string
	parts = append(parts, reqBar)
	if m.showExtras {
		extrasContent := m.hdrInput.View() + "\n" + m.bodyInput.View()
		exStyle := m.theme.card
		if m.focusZone == 1 || m.focusZone == 2 {
			exStyle = m.theme.cardActive
		}
		parts = append(parts, exStyle.Width(w-2).Render(extrasContent))
	}

	// 3. Response area OR calm ASCII + particle welcome canvas
	if !m.hasResp && m.curErr == "" {
		canvasH := availH - lipgloss.Height(strings.Join(parts, "\n")) - 2
		if canvasH < 4 {
			canvasH = 4
		}
		var statsLine string
		if m.stats.Requests > 0 {
			statsLine = m.theme.saveBadge.Render(fmt.Sprintf(
				"✦ %d requests · %s tokens saved (%.1f%%)",
				m.stats.Requests,
				formatTokenCount(m.stats.SavedTokens()),
				m.stats.SavedPercent(),
			))
		}
		welcome := renderWelcomeCanvas(w-4, canvasH, m.tick, statsLine)
		parts = append(parts, m.theme.card.Width(w-2).Render(welcome))
		return lipgloss.JoinVertical(lipgloss.Left, parts...)
	}

	// Response header row: Status · Latency · Token Savings · View pills (uses cached savings — zero work per tick!)
	var metaChips []string
	if m.hasResp {
		metaChips = append(metaChips,
			m.theme.statusBadge(m.curMeta.StatusCode, m.curMeta.Status),
			m.theme.infoBadge.Render(fmt.Sprintf("%dms", m.curMeta.Timings.TotalMs)),
			m.theme.infoBadge.Render("ref:"+m.curMeta.ID),
		)
		if m.curSavedTok > 0 {
			metaChips = append(metaChips, m.theme.saveBadge.Render(fmt.Sprintf("↓%s tok (%d%%)", formatTokenCount(m.curSavedTok), m.curSavedPct)))
		}
	}

	subPills := make([]string, len(respModes))
	for i, name := range respModes {
		if i == m.respMode {
			subPills[i] = m.theme.chipActive.Render(name)
		} else {
			subPills[i] = m.theme.chip.Render(name)
		}
	}

	respHeader := lipgloss.JoinHorizontal(lipgloss.Center, strings.Join(metaChips, "  "))
	pillRow := lipgloss.JoinHorizontal(lipgloss.Center, strings.Join(subPills, "  "))

	var inner []string
	if respHeader != "" {
		inner = append(inner, "", respHeader, renderWaterfall(m.curMeta.Timings, w-6), "")
	}
	inner = append(inner, pillRow)
	if m.showFilter {
		inner = append(inner, "", m.pickInput.View())
	}
	inner = append(inner, m.theme.hr(w-6), m.viewport.View())

	respStyle := m.theme.card
	if m.focusZone == 3 || m.focusZone == 4 {
		respStyle = m.theme.cardActive
	}
	parts = append(parts, respStyle.Width(w-2).Render(strings.Join(inner, "\n")))
	return lipgloss.JoinVertical(lipgloss.Left, parts...)
}

func (m model) viewTestsScreen(w, availH int) string {
	if len(m.collections) == 0 {
		msg := lipgloss.JoinVertical(lipgloss.Left,
			renderGradientText("✦ API Test Collections", true),
			"",
			m.theme.soft.Render("No pulse.yaml files found in this folder yet."),
			m.theme.muted.Render("Collections let you chain requests (login → extract token → test) and assert responses."),
			"",
			m.theme.hint("n", "Create starter pulse.yaml")+"   "+m.theme.hint("r", "Re-scan folder"),
		)
		return m.theme.card.Width(w - 2).Height(availH - 2).Render(msg)
	}

	col := m.collections[m.colIdx]
	leftW, rightW := twoPaneWidths(w)

	var rows []string
	rows = append(rows, m.theme.title.Render(col.Name)+" "+m.theme.muted.Render(fmt.Sprintf("(%d/%d)", m.colIdx+1, len(m.collections))))
	rows = append(rows, m.theme.hr(leftW-4))

	maxSteps := availH - 8
	if maxSteps < 3 {
		maxSteps = 3
	}
	stepStart := 0
	if m.stepIdx >= maxSteps {
		stepStart = m.stepIdx - maxSteps + 1
	}
	stepEnd := stepStart + maxSteps
	if stepEnd > len(col.Requests) {
		stepEnd = len(col.Requests)
	}
	for i := stepStart; i < stepEnd; i++ {
		step := col.Requests[i]
		icon := m.theme.muted.Render("○")
		if res, ok := m.stepStatus[step.Name]; ok {
			if res.Passed {
				icon = m.theme.pass.Render("✓")
			} else {
				icon = m.theme.fail.Render("✗")
			}
		}
		bar := m.theme.dimBar.Render(" ")
		name := m.theme.soft.Render(step.Name)
		if i == m.stepIdx {
			bar = m.theme.accentBar.Render("┃")
			name = m.theme.highlight.Render(step.Name)
		}
		rows = append(rows, fmt.Sprintf("%s %s %s %s", bar, icon, m.theme.methodTag(step.Method), name))
	}
	if m.lastReport != nil {
		rows = append(rows, "")
		if m.lastReport.Failed == 0 {
			rows = append(rows, m.theme.okBadge.Render(fmt.Sprintf("PASS %d/%d · %dms", m.lastReport.Passed, m.lastReport.Total, m.lastReport.DurationMs)))
		} else {
			rows = append(rows, m.theme.errBadge.Render(fmt.Sprintf("FAIL %d/%d · %dms", m.lastReport.Passed, m.lastReport.Total, m.lastReport.DurationMs)))
		}
	}

	leftPanel := m.theme.cardActive.Width(leftW).Height(availH - 2).Render(strings.Join(rows, "\n"))

	rightBody := m.theme.muted.Render("Press Enter to run the selected step, or 'r' to run the full collection.")
	if m.hasResp {
		rightBody = m.viewport.View()
	}
	if len(col.Requests) > m.stepIdx {
		if sr, ok := m.stepStatus[col.Requests[m.stepIdx].Name]; ok && len(sr.Failures) > 0 {
			var fb strings.Builder
			fb.WriteString(m.theme.errBadge.Render("ASSERTION FAILED") + "\n\n")
			for _, f := range sr.Failures {
				fb.WriteString(m.theme.fail.Render("✗ ") + f.String() + "\n")
			}
			fb.WriteString("\n" + rightBody)
			rightBody = fb.String()
		}
	}
	rightPanel := m.theme.card.Width(rightW).Height(availH - 2).Render(rightBody)
	return lipgloss.JoinHorizontal(lipgloss.Top, leftPanel, " ", rightPanel)
}

func (m model) viewHistoryScreen(w, availH int) string {
	if len(m.history) == 0 {
		msg := lipgloss.JoinVertical(lipgloss.Left,
			renderGradientText("✦ Offline Response Cache", true),
			"",
			m.theme.soft.Render("Your history is empty."),
			m.theme.muted.Render("Every request sent via CLI or TUI is automatically cached (0600, secrets redacted) for instant offline inspection."),
		)
		return m.theme.card.Width(w - 2).Height(availH - 2).Render(msg)
	}

	leftW, rightW := twoPaneWidths(w)

	var rows []string
	rows = append(rows, m.theme.title.Render("Recent Requests")+" "+m.theme.muted.Render(fmt.Sprintf("(%d)", len(m.history))))
	rows = append(rows, m.theme.hr(leftW-4))
	maxRows := availH - 7
	if maxRows < 3 {
		maxRows = 3
	}
	startIdx := 0
	if m.historyIdx >= maxRows {
		startIdx = m.historyIdx - maxRows + 1
	}
	endIdx := startIdx + maxRows
	if endIdx > len(m.history) {
		endIdx = len(m.history)
	}
	for i := startIdx; i < endIdx; i++ {
		e := m.history[i]
		bar := m.theme.dimBar.Render(" ")
		if i == m.historyIdx {
			bar = m.theme.accentBar.Render("┃")
		}
		u := e.URL
		maxU := leftW - 18
		if maxU < 8 {
			maxU = 8
		}
		if len(u) > maxU {
			u = shrink.SafeUTF8Slice(u, maxU-1) + "…"
		}
		codeStyle := m.theme.pass
		if e.StatusCode >= 400 {
			codeStyle = m.theme.fail
		}
		rows = append(rows, fmt.Sprintf("%s %s %s %s", bar, codeStyle.Render(fmt.Sprintf("%d", e.StatusCode)), m.theme.methodTag(e.Method), m.theme.soft.Render(u)))
	}

	leftPanel := m.theme.cardActive.Width(leftW).Height(availH - 2).Render(strings.Join(rows, "\n"))

	subPills := make([]string, len(respModes))
	for i, name := range respModes {
		if i == m.respMode {
			subPills[i] = m.theme.chipActive.Render(name)
		} else {
			subPills[i] = m.theme.chip.Render(name)
		}
	}
	rightContent := "\n" + strings.Join(subPills, "  ") + "\n" + m.theme.hr(rightW-4) + "\n" + m.viewport.View()
	rightPanel := m.theme.card.Width(rightW).Height(availH - 2).Render(rightContent)
	return lipgloss.JoinHorizontal(lipgloss.Top, leftPanel, " ", rightPanel)
}

func (m model) viewFooter(w int) string {
	var hints []string
	switch m.view {
	case viewSend:
		hints = []string{
			m.theme.hint("Enter", "Send"),
			m.theme.hint("Ctrl+K", "Commands"),
			m.theme.hint("Ctrl+B", "Body"),
			m.theme.hint("Ctrl+O", "Editor"),
			m.theme.hint("Ctrl+S", "Save"),
			m.theme.hint("Ctrl+E", "Env"),
			m.theme.hint("y", "Copy"),
			m.theme.hint("Ctrl+C", "Quit"),
		}
	case viewTests:
		hints = []string{
			m.theme.hint("↑/↓", "Select"),
			m.theme.hint("Enter", "Run step"),
			m.theme.hint("r", "Run all"),
			m.theme.hint("e", "Edit"),
			m.theme.hint("1-4", "Views"),
			m.theme.hint("q", "Quit"),
		}
	case viewHistory:
		hints = []string{
			m.theme.hint("↑/↓", "Browse"),
			m.theme.hint("←/→", "View"),
			m.theme.hint("d", "Diff"),
			m.theme.hint("c", "Clear"),
			m.theme.hint("Enter", "Open"),
			m.theme.hint("q", "Quit"),
		}
	case viewMCP:
		hints = []string{
			m.theme.hint("↑/↓", "Client"),
			m.theme.hint("Enter", "Connect"),
			m.theme.hint("d", "Remove"),
			m.theme.hint("y", "Copy JSON"),
			m.theme.hint("1-4", "Views"),
			m.theme.hint("q", "Quit"),
		}
	}

	// Include as many hints as comfortably fit in width w without ever wrapping.
	var fit []string
	usedW := 0
	for _, h := range hints {
		hw := lipgloss.Width(h)
		sep := 0
		if len(fit) > 0 {
			sep = 2
		}
		if usedW+sep+hw > w {
			break
		}
		fit = append(fit, h)
		usedW += sep + hw
	}
	left := strings.Join(fit, "  ")
	right := ""
	if m.notice != "" {
		right = m.theme.muted.Render(m.notice)
	}
	gap := w - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 2 || right == "" {
		return lipgloss.NewStyle().MaxWidth(w).Render(left)
	}
	return left + strings.Repeat(" ", gap) + right
}

func writeStarterCollection(path string) error {
	content := `name: Starter API Tests
base_url: https://httpbin.org
env: dev
environments:
  dev:
    base_url: https://httpbin.org
requests:
  - name: health-json
    method: GET
    url: "{{base_url}}/json"
    assert:
      status: 200
  - name: echo-post
    method: POST
    url: "{{base_url}}/post"
    body:
      hello: pulse
    assert:
      status: 200
      json:
        - path: $.json.hello
          equals: pulse
`
	return os.WriteFile(path, []byte(content), 0o600)
}

type capWriter struct {
	w   *bytes.Buffer
	max int
}

func (c *capWriter) Write(p []byte) (int, error) {
	rem := c.max - c.w.Len()
	if rem > 0 {
		if len(p) > rem {
			c.w.Write(p[:rem])
		} else {
			c.w.Write(p)
		}
	}
	return len(p), nil
}

func prettyPreview(s string) string {
	trim := strings.TrimSpace(s)
	if strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[") {
		var out bytes.Buffer
		if err := json.Indent(&out, []byte(trim), "", "  "); err == nil {
			return out.String()
		}
	}
	return s
}

func estimateRawTokens(meta store.EntryMeta) int64 {
	hdrBytes := int64(len(meta.Status) + 12)
	for k, vals := range meta.Headers {
		hdrBytes += int64(len(k) + 4)
		for _, v := range vals {
			hdrBytes += int64(len(v) + 2)
		}
	}
	return (meta.BodySize + hdrBytes) * 10 / 34
}

func formatTokenCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}
