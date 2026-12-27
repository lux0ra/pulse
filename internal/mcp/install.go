package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ClientTarget describes an AI agent MCP config file that Pulse can configure.
type ClientTarget struct {
	ID           string
	Name         string
	ConfigPath   string
	Format       string // "json" or "toml"
	RootKey      string // "mcpServers" for JSON, "mcp_servers" for TOML
	FileExists   bool
	Installed    bool
	InstalledCmd string
}

// PulseBinaryPath resolves the absolute path to the currently running pulse executable.
func PulseBinaryPath() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return "pulse"
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil && real != "" {
		return real
	}
	return exe
}

// DetectClients returns Antigravity, Codex, and Claude Code MCP targets with live installation status.
func DetectClients(homeDir, _ string) []ClientTarget {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	targets := []ClientTarget{
		{
			ID:         "antigravity",
			Name:       "Antigravity",
			ConfigPath: filepath.Join(homeDir, ".gemini", "config", "mcp_config.json"),
			Format:     "json",
			RootKey:    "mcpServers",
		},
		{
			ID:         "codex",
			Name:       "Codex",
			ConfigPath: filepath.Join(homeDir, ".codex", "config.toml"),
			Format:     "toml",
			RootKey:    "mcp_servers",
		},
		{
			ID:         "claude",
			Name:       "Claude Code",
			ConfigPath: filepath.Join(homeDir, ".claude.json"),
			Format:     "json",
			RootKey:    "mcpServers",
		},
	}

	for i := range targets {
		inspectClient(&targets[i])
	}
	return targets
}

func inspectClient(t *ClientTarget) {
	raw, err := os.ReadFile(t.ConfigPath)
	if err != nil {
		return
	}
	t.FileExists = true

	if t.Format == "toml" {
		installed, cmd := inspectTOMLSection(string(raw), "["+t.RootKey+".pulse]")
		t.Installed = installed
		t.InstalledCmd = cmd
		return
	}

	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return
	}
	servers, ok := root[t.RootKey].(map[string]any)
	if !ok {
		return
	}
	entry, ok := servers["pulse"].(map[string]any)
	if !ok {
		return
	}
	t.Installed = true
	if cmd, ok := entry["command"].(string); ok {
		t.InstalledCmd = cmd
	}
}

// InstallClient safely inserts or updates the "pulse" MCP server entry in target's config
// while preserving all other fields, servers, and TOML comments.
func InstallClient(t ClientTarget, binPath string) error {
	if binPath == "" {
		binPath = PulseBinaryPath()
	}
	if t.Format == "toml" {
		return installTOML(t, binPath)
	}

	root := make(map[string]any)
	if raw, err := os.ReadFile(t.ConfigPath); err == nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, &root); err != nil {
			return fmt.Errorf("existing config %s is not valid JSON: %w", t.ConfigPath, err)
		}
	}

	servers, ok := root[t.RootKey].(map[string]any)
	if !ok || servers == nil {
		servers = make(map[string]any)
	}
	servers["pulse"] = map[string]any{
		"command": binPath,
		"args":    []string{"mcp"},
	}
	root[t.RootKey] = servers

	return writeJSONAtomic(t.ConfigPath, root)
}

// UninstallClient removes only the "pulse" entry from target's MCP config, leaving other servers untouched.
func UninstallClient(t ClientTarget) error {
	raw, err := os.ReadFile(t.ConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if t.Format == "toml" {
		updated := removeTOMLSection(string(raw), "["+t.RootKey+".pulse]")
		return writeFileAtomic(t.ConfigPath, []byte(updated))
	}

	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("existing config %s is not valid JSON: %w", t.ConfigPath, err)
	}
	servers, ok := root[t.RootKey].(map[string]any)
	if !ok {
		return nil
	}
	delete(servers, "pulse")
	root[t.RootKey] = servers
	return writeJSONAtomic(t.ConfigPath, root)
}

// SnippetJSON returns a ready-to-paste generic JSON MCP config snippet.
func SnippetJSON(binPath string) string {
	if binPath == "" {
		binPath = PulseBinaryPath()
	}
	cfg := map[string]any{
		"mcpServers": map[string]any{
			"pulse": map[string]any{
				"command": binPath,
				"args":    []string{"mcp"},
			},
		},
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return string(b)
}

// SnippetForClient returns the exact config snippet (JSON or TOML) for the selected client.
func SnippetForClient(t ClientTarget, binPath string) string {
	if binPath == "" {
		binPath = PulseBinaryPath()
	}
	if t.Format == "toml" {
		return fmt.Sprintf("[%s.pulse]\ncommand = %s\nargs = [\"mcp\"]", t.RootKey, strconv.Quote(binPath))
	}
	return SnippetJSON(binPath)
}

// --- Comment-preserving TOML helpers for Codex (~/.codex/config.toml) ---

func inspectTOMLSection(content, header string) (bool, string) {
	lines := strings.Split(content, "\n")
	inSection := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "[") && strings.HasSuffix(trim, "]") {
			if trim == header {
				inSection = true
				continue
			}
			if inSection {
				break
			}
		}
		if inSection && strings.HasPrefix(trim, "command") {
			if _, val, ok := strings.Cut(trim, "="); ok {
				val = strings.TrimSpace(val)
				if unq, err := strconv.Unquote(val); err == nil {
					return true, unq
				}
				return true, strings.Trim(val, `"'`)
			}
		}
	}
	return inSection, ""
}

func removeTOMLSection(content, header string) string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	skip := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "[") && strings.HasSuffix(trim, "]") {
			if trim == header || strings.HasPrefix(trim, strings.TrimSuffix(header, "]")+".") {
				skip = true
				continue
			}
			skip = false
		}
		if skip {
			continue
		}
		out = append(out, line)
	}
	// Clean trailing excess blank lines.
	res := strings.TrimRight(strings.Join(out, "\n"), "\n")
	if res == "" {
		return ""
	}
	return res + "\n"
}

func installTOML(t ClientTarget, binPath string) error {
	var existing string
	if raw, err := os.ReadFile(t.ConfigPath); err == nil {
		existing = removeTOMLSection(string(raw), "["+t.RootKey+".pulse]")
	}
	block := SnippetForClient(t, binPath) + "\n"
	var out string
	if strings.TrimSpace(existing) == "" {
		out = block
	} else {
		out = strings.TrimRight(existing, "\n") + "\n\n" + block
	}
	return writeFileAtomic(t.ConfigPath, []byte(out))
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'))
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".pulse.tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
