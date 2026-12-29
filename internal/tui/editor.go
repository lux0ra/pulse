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
	"github.com/lux0ra/pulse/internal/fsutil"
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

	parts := splitEditorCommand(editor)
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

// splitEditorCommand splits $VISUAL/$EDITOR preserving quoted paths and paths containing spaces
// (e.g. `"/Applications/Visual Studio Code.app/Contents/Resources/app/bin/code" --wait` or `C:\Program Files\...`).
func splitEditorCommand(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return []string{"vi"}
	}
	// If the entire string is an existing executable path containing spaces, don't split it!
	if info, err := os.Stat(s); err == nil && !info.IsDir() {
		return []string{s}
	}
	var out []string
	var cur strings.Builder
	inS, inD, esc := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			cur.WriteByte(c)
			esc = false
			continue
		}
		if c == '\\' && !inS && runtime.GOOS != "windows" {
			esc = true
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
			continue
		}
		if c == '"' && !inS {
			inD = !inD
			continue
		}
		if !inS && !inD && (c == ' ' || c == '\t') {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	if len(out) == 0 {
		return []string{"vi"}
	}
	return out
}

// saveCurrentRequestToCollection updates the loaded step in-place (preserving YAML comments via yaml.Node)
// or appends a new step to the active YAML collection, auto-redacting secrets into {{VAR}} placeholders.
func (m *model) saveCurrentRequestToCollection() (string, string, error) {
	rawURL := strings.TrimSpace(m.urlInput.Value())
	if rawURL == "" {
		return "", "", fmt.Errorf("enter a URL before saving")
	}
	method := httpMethods[m.methodIdx]

	targetPath := "pulse.yaml"
	if m.editingColPath != "" {
		targetPath = m.editingColPath
	} else if len(m.collections) > 0 && m.colIdx < len(m.collections) && m.collections[m.colIdx].FilePath != "" {
		targetPath = m.collections[m.colIdx].FilePath
	}

	var col *collection.Collection
	if loaded, err := collection.Load(targetPath); err == nil {
		col = loaded
	} else {
		col = &collection.Collection{
			Name:     "Pulse Collection",
			FilePath: targetPath,
		}
	}

	updatingExisting := false
	stepName := ""
	if m.editingStepName != "" {
		for _, r := range col.Requests {
			if strings.EqualFold(r.Name, m.editingStepName) {
				stepName = r.Name
				updatingExisting = true
				break
			}
		}
	}
	if stepName == "" {
		stepName = deriveStepName(method, rawURL, col.Requests)
	}

	safeHeaders := make(map[string]string)
	for _, kv := range splitHeaderSpecs(m.hdrInput.Value()) {
		k, v := kv[0], kv[1]
		if security.IsSensitiveHeader(k) && v != "" && !strings.Contains(v, "{{") && !strings.Contains(v, "${") {
			if strings.EqualFold(k, "authorization") {
				if parts := strings.SplitN(v, " ", 2); len(parts) == 2 && parts[0] != "" {
					v = parts[0] + " {{" + strings.ToUpper(parts[0]) + "_TOKEN}}"
				} else {
					v = "{{AUTHORIZATION}}"
				}
			} else {
				v = "{{" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")) + "}}"
			}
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

	// RedactURL now safely preserves {{var}} placeholders while scrubbing real userinfo/query secrets.
	safeURL := security.NewRedactor().RedactURL(rawURL)

	newSpec := collection.RequestSpec{
		Name:    stepName,
		Method:  method,
		URL:     safeURL,
		Headers: safeHeaders,
		Body:    bodyVal,
	}

	data, err := upsertCollectionYAML(targetPath, col, newSpec, updatingExisting)
	if err != nil {
		return "", "", err
	}
	if err := fsutil.AtomicWriteFile(targetPath, data, 0o600); err != nil {
		return "", "", err
	}
	m.editingStepName = stepName
	m.editingColPath = targetPath
	m.loadCollections()
	m.loadEnvironments()
	return stepName, filepath.Base(targetPath), nil
}

// upsertCollectionYAML preserves existing YAML comments & formatting via yaml.Node when updating/appending.
func upsertCollectionYAML(targetPath string, col *collection.Collection, spec collection.RequestSpec, updateExisting bool) ([]byte, error) {
	raw, err := os.ReadFile(targetPath)
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var doc yaml.Node
		if yaml.Unmarshal(raw, &doc) == nil && doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 && doc.Content[0].Kind == yaml.MappingNode {
			root := doc.Content[0]
			var reqSeq *yaml.Node
			for i := 0; i+1 < len(root.Content); i += 2 {
				if root.Content[i].Value == "requests" && root.Content[i+1].Kind == yaml.SequenceNode {
					reqSeq = root.Content[i+1]
					break
				}
			}
			var stepNode yaml.Node
			if stepNode.Encode(spec) == nil {
				if reqSeq == nil {
					kNode := &yaml.Node{Kind: yaml.ScalarNode, Value: "requests"}
					reqSeq = &yaml.Node{Kind: yaml.SequenceNode}
					root.Content = append(root.Content, kNode, reqSeq)
				}
				replaced := false
				if updateExisting {
					for idx, item := range reqSeq.Content {
						if item.Kind == yaml.MappingNode && yamlMappingValue(item, "name") == spec.Name {
							// Preserve existing assertions/extract/depends_on if user didn't touch them in Send view.
							preserveField := func(key string) {
								for j := 0; j+1 < len(item.Content); j += 2 {
									if item.Content[j].Value == key {
										stepNode.Content = append(stepNode.Content, item.Content[j], item.Content[j+1])
										return
									}
								}
							}
							preserveField("extract")
							preserveField("assert")
							preserveField("depends_on")
							reqSeq.Content[idx] = &stepNode
							replaced = true
							break
						}
					}
				}
				if !replaced {
					reqSeq.Content = append(reqSeq.Content, &stepNode)
				}
				var buf bytes.Buffer
				enc := yaml.NewEncoder(&buf)
				enc.SetIndent(2)
				if encErr := enc.Encode(&doc); encErr == nil {
					_ = enc.Close()
					return buf.Bytes(), nil
				}
			}
		}
	}

	if updateExisting {
		for i := range col.Requests {
			if strings.EqualFold(col.Requests[i].Name, spec.Name) {
				spec.Extract = col.Requests[i].Extract
				spec.Assert = col.Requests[i].Assert
				spec.DependsOn = col.Requests[i].DependsOn
				col.Requests[i] = spec
				return yaml.Marshal(col)
			}
		}
	}
	col.Requests = append(col.Requests, spec)
	return yaml.Marshal(col)
}

func yamlMappingValue(m *yaml.Node, key string) string {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1].Value
		}
	}
	return ""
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
