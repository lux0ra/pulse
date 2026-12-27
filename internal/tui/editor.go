package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"gopkg.in/yaml.v3"

	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/security"
)

type editorDoneMsg struct {
	content string
	err     error
}

// openBodyInEditor launches $VISUAL/$EDITOR (via Bubble Tea ExecProcess) to edit multiline JSON/text body.
func (m *model) openBodyInEditorCmd() tea.Cmd {
	editor := resolveEditor()
	tmpFile, err := os.CreateTemp("", "pulse-body-*.json")
	if err != nil {
		m.notice = "Editor error: " + err.Error()
		return nil
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Chmod(0o600)

	initial := m.effectiveBody()
	if strings.TrimSpace(initial) != "" {
		initial = prettyPreview(initial)
	}
	_, _ = tmpFile.WriteString(initial)
	_ = tmpFile.Close()

	parts := strings.Fields(editor)
	cmd := exec.Command(parts[0], append(parts[1:], tmpPath)...)
	return tea.ExecProcess(cmd, func(execErr error) tea.Msg {
		defer os.Remove(tmpPath)
		if execErr != nil {
			return editorDoneMsg{err: execErr}
		}
		data, rErr := os.ReadFile(tmpPath)
		if rErr != nil {
			return editorDoneMsg{err: rErr}
		}
		return editorDoneMsg{content: strings.TrimSpace(string(data))}
	})
}

func resolveEditor() string {
	if e := strings.TrimSpace(os.Getenv("VISUAL")); e != "" {
		return e
	}
	if e := strings.TrimSpace(os.Getenv("EDITOR")); e != "" {
		return e
	}
	if runtime.GOOS == "windows" {
		return "notepad"
	}
	if _, err := exec.LookPath("nano"); err == nil {
		return "nano"
	}
	return "vi"
}

// saveCurrentRequestToCollection appends the active Send-view request to the active YAML collection
// (or creates pulse.yaml if none exists), auto-redacting sensitive headers into {{VAR}} placeholders.
func (m *model) saveCurrentRequestToCollection() (string, string, error) {
	rawURL := strings.TrimSpace(m.urlInput.Value())
	if rawURL == "" {
		return "", "", fmt.Errorf("enter a URL before saving")
	}
	method := httpMethods[m.methodIdx]

	targetPath := "pulse.yaml"
	var col *collection.Collection
	if len(m.collections) > 0 && m.colIdx < len(m.collections) && m.collections[m.colIdx].FilePath != "" {
		targetPath = m.collections[m.colIdx].FilePath
		if loaded, err := collection.Load(targetPath); err == nil {
			col = loaded
		}
	}
	if col == nil {
		if loaded, err := collection.Load(targetPath); err == nil {
			col = loaded
		} else {
			col = &collection.Collection{
				Name:     "Pulse Collection",
				FilePath: targetPath,
			}
		}
	}

	stepName := deriveStepName(method, rawURL, col.Requests)
	safeHeaders := make(map[string]string)
	for _, kv := range splitHeaderSpecs(m.hdrInput.Value()) {
		k, v := kv[0], kv[1]
		if security.IsSensitiveHeader(k) && v != "" && !strings.Contains(v, "{{") && !strings.Contains(v, "${") {
			v = "{{" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")) + "}}"
		}
		safeHeaders[k] = v
	}
	if len(safeHeaders) == 0 {
		safeHeaders = nil
	}

	var bodyVal any
	if bodyStr := strings.TrimSpace(m.effectiveBody()); bodyStr != "" {
		var parsed any
		if json.Unmarshal([]byte(bodyStr), &parsed) == nil {
			bodyVal = parsed
		} else {
			bodyVal = bodyStr
		}
	}

	safeURL := rawURL
	if !strings.Contains(rawURL, "{{") && !strings.Contains(rawURL, "${") {
		safeURL = security.NewRedactor().RedactURL(rawURL)
	}

	col.Requests = append(col.Requests, collection.RequestSpec{
		Name:    stepName,
		Method:  method,
		URL:     safeURL,
		Headers: safeHeaders,
		Body:    bodyVal,
	})

	data, err := yaml.Marshal(col)
	if err != nil {
		return "", "", err
	}
	dir := filepath.Dir(targetPath)
	tmp, err := os.CreateTemp(dir, ".pulse-col-*.tmp")
	if err != nil {
		return "", "", err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", "", err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", "", err
	}
	if err := tmp.Close(); err != nil {
		return "", "", err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return "", "", err
	}
	cleanup = false
	m.loadCollections()
	m.loadEnvironments()
	return stepName, filepath.Base(targetPath), nil
}

func deriveStepName(method, rawURL string, existing []collection.RequestSpec) string {
	base := strings.ToLower(method)
	if u, err := url.Parse(rawURL); err == nil {
		p := strings.Trim(u.Path, "/")
		if p != "" {
			segs := strings.Split(p, "/")
			last := segs[len(segs)-1]
			if len(segs) >= 2 && (len(last) <= 3 || strings.HasPrefix(last, "{")) {
				last = segs[len(segs)-2] + "-" + last
			}
			cleaned := strings.NewReplacer("{", "", "}", "", " ", "-", ".", "-").Replace(last)
			if cleaned != "" {
				base += "-" + strings.ToLower(cleaned)
			}
		}
	}
	taken := make(map[string]bool, len(existing))
	for _, r := range existing {
		taken[strings.ToLower(r.Name)] = true
	}
	if !taken[base] {
		return base
	}
	for n := 2; n < 1000; n++ {
		cand := fmt.Sprintf("%s-%d", base, n)
		if !taken[cand] {
			return cand
		}
	}
	return base
}

func compactOneLineBody(s string) string {
	trim := strings.TrimSpace(s)
	if trim == "" {
		return ""
	}
	var buf bytes.Buffer
	if json.Compact(&buf, []byte(trim)) == nil {
		return buf.String()
	}
	return strings.Join(strings.Fields(trim), " ")
}
