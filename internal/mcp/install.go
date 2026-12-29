package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/lux0ra/pulse/internal/fsutil"
)

// ClientTarget describes an AI agent MCP config file that Pulse can configure.
type ClientTarget struct {
	ID           string
	Name         string
	ConfigPath   string
	Format       string // "json" or "toml"
	RootKey      string // "mcpServers", "servers", "mcp", or "mcp_servers"
	EntryStyle   string // "", "vscode", "opencode"
	FileExists   bool
	Installed    bool
	InstalledCmd string
}

// PulseBinaryPath resolves a stable path to the pulse executable.
// Preserves package-manager symlinks (Homebrew /opt/homebrew/bin/pulse, /usr/local/bin/pulse,
// Linuxbrew, Scoop shims) so `brew upgrade` never breaks installed MCP configs or hooks!
func PulseBinaryPath() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return "pulse"
	}
	clean := filepath.Clean(exe)
	slash := filepath.ToSlash(strings.ToLower(clean))
	if strings.HasPrefix(slash, "/opt/homebrew/bin/") ||
		strings.HasPrefix(slash, "/usr/local/bin/") ||
		strings.Contains(slash, "/.linuxbrew/bin/") ||
		strings.Contains(slash, "/scoop/shims/") {
		return clean
	}
	if real, err := filepath.EvalSymlinks(clean); err == nil && real != "" {
		// If the symlink resolves into a versioned Homebrew Cellar, keep the stable bin symlink path.
		realSlash := filepath.ToSlash(strings.ToLower(real))
		if strings.Contains(realSlash, "/cellar/pulse/") || strings.Contains(realSlash, "/scoop/apps/pulse/") {
			return clean
		}
		return real
	}
	return clean
}

// DetectClients returns all supported AI agent MCP targets with live installation status.
func DetectClients(homeDir, configDir string) []ClientTarget {
	if homeDir == "" {
		h, err := os.UserHomeDir()
		if err != nil || h == "" {
			return nil
		}
		homeDir = h
	}
	vscodePath := vscodeMCPConfigPath(homeDir, configDir)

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
		{
			ID:         "cursor",
			Name:       "Cursor",
			ConfigPath: filepath.Join(homeDir, ".cursor", "mcp.json"),
			Format:     "json",
			RootKey:    "mcpServers",
		},
		{
			ID:         "vscode",
			Name:       "VS Code (Copilot)",
			ConfigPath: vscodePath,
			Format:     "json",
			RootKey:    "servers",
			EntryStyle: "vscode",
		},
		{
			ID:         "windsurf",
			Name:       "Windsurf",
			ConfigPath: filepath.Join(homeDir, ".codeium", "windsurf", "mcp_config.json"),
			Format:     "json",
			RootKey:    "mcpServers",
		},
		{
			ID:         "opencode",
			Name:       "OpenCode",
			ConfigPath: filepath.Join(homeDir, ".config", "opencode", "opencode.json"),
			Format:     "json",
			RootKey:    "mcp",
			EntryStyle: "opencode",
		},
	}

	for i := range targets {
		inspectClient(&targets[i])
	}
	return targets
}

func vscodeMCPConfigPath(homeDir, configDir string) string {
	if configDir != "" {
		return filepath.Join(configDir, "Code", "User", "mcp.json")
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(homeDir, "Library", "Application Support", "Code", "User", "mcp.json")
	case "windows":
		if appData := os.Getenv("APPDATA"); appData != "" && homeDir == userHomeQuiet() {
			return filepath.Join(appData, "Code", "User", "mcp.json")
		}
		return filepath.Join(homeDir, "AppData", "Roaming", "Code", "User", "mcp.json")
	default:
		return filepath.Join(homeDir, ".config", "Code", "User", "mcp.json")
	}
}

func userHomeQuiet() string {
	h, _ := os.UserHomeDir()
	return h
}

func inspectClient(t *ClientTarget) {
	raw, err := os.ReadFile(t.ConfigPath)
	if err != nil {
		return
	}
	t.FileExists = true

	if t.Format == "toml" {
		installed, cmd := inspectTOMLSection(string(raw), t.RootKey+".pulse")
		t.Installed = installed
		t.InstalledCmd = cmd
		return
	}

	var root map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &root); err != nil || root == nil {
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
	} else if cmdArr, ok := entry["command"].([]any); ok && len(cmdArr) > 0 {
		if first, ok := cmdArr[0].(string); ok {
			t.InstalledCmd = first
		}
	}
}

func clientEntryObject(t ClientTarget, binPath string) map[string]any {
	switch t.EntryStyle {
	case "vscode":
		return map[string]any{
			"type":    "stdio",
			"command": binPath,
			"args":    []string{"mcp"},
		}
	case "opencode":
		return map[string]any{
			"type":    "local",
			"command": []string{binPath, "mcp"},
			"enabled": true,
		}
	default:
		return map[string]any{
			"command": binPath,
			"args":    []string{"mcp"},
		}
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
	if raw, err := os.ReadFile(t.ConfigPath); err == nil {
		trim := bytes.TrimSpace(raw)
		if len(trim) > 0 {
			if err := json.Unmarshal(trim, &root); err != nil {
				return fmt.Errorf("existing config %s is not valid JSON: %w", t.ConfigPath, err)
			}
			if root == nil {
				root = make(map[string]any)
			}
		}
	}

	servers, ok := root[t.RootKey].(map[string]any)
	if !ok || servers == nil {
		servers = make(map[string]any)
	}
	servers["pulse"] = clientEntryObject(t, binPath)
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
		updated := removeTOMLSection(string(raw), t.RootKey+".pulse")
		return writeFileAtomic(t.ConfigPath, []byte(updated))
	}

	trim := bytes.TrimSpace(raw)
	if len(trim) == 0 {
		return nil
	}
	var root map[string]any
	if err := json.Unmarshal(trim, &root); err != nil {
		return fmt.Errorf("existing config %s is not valid JSON: %w", t.ConfigPath, err)
	}
	if root == nil {
		return nil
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
	rootKey := t.RootKey
	if rootKey == "" {
		rootKey = "mcpServers"
	}
	cfg := map[string]any{
		rootKey: map[string]any{
			"pulse": clientEntryObject(t, binPath),
		},
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return string(b)
}

// --- Comment-preserving TOML helpers for Codex (~/.codex/config.toml) ---

// stripTOMLComment removes trailing `# ...` comments outside quotes.
func stripTOMLComment(line string) string {
	inSingle := false
	inDouble := false
	esc := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if esc {
			esc = false
			continue
		}
		if inDouble {
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			return strings.TrimSpace(line[:i])
		}
	}
	return strings.TrimSpace(line)
}

// parseTOMLTableName extracts a normalized dotted table name from `[a.b]` or `[[a.b]]`,
// handling spaces, quotes (`[mcp_servers."pulse"]`), and trailing comments while rejecting
// TOML array literals such as `["foo"]` or `["a", "b"]`.
func parseTOMLTableName(line string) (string, bool) {
	clean := stripTOMLComment(line)
	if !strings.HasPrefix(clean, "[") || !strings.HasSuffix(clean, "]") {
		return "", false
	}
	inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(clean, "["), "]"))
	isArrayTable := false
	if strings.HasPrefix(inner, "[") && strings.HasSuffix(inner, "]") {
		inner = strings.TrimSpace(inner[1 : len(inner)-1])
		isArrayTable = true
	}
	if inner == "" || strings.Contains(inner, ",") {
		return "", false
	}
	// A single quoted string like `["foo"]` is almost always a TOML array element, not a table header,
	// unless it is dotted (`["a"."b"]` / `mcp_servers."pulse"`) or `[[table]]`.
	if !isArrayTable && !strings.Contains(inner, ".") &&
		((strings.HasPrefix(inner, `"`) && strings.HasSuffix(inner, `"`)) ||
			(strings.HasPrefix(inner, `'`) && strings.HasSuffix(inner, `'`))) {
		return "", false
	}
	parts := strings.Split(inner, ".")
	norm := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if len(p) >= 2 && ((p[0] == '"' && p[len(p)-1] == '"') || (p[0] == '\'' && p[len(p)-1] == '\'')) {
			p = p[1 : len(p)-1]
		}
		if p != "" {
			norm = append(norm, p)
		}
	}
	if len(norm) == 0 {
		return "", false
	}
	return strings.Join(norm, "."), true
}

func inspectTOMLSection(content, wantTable string) (bool, string) {
	lines := strings.Split(content, "\n")
	inSection := false
	for _, line := range lines {
		if tbl, ok := parseTOMLTableName(line); ok {
			if tbl == wantTable {
				inSection = true
				continue
			}
			if inSection {
				break
			}
			continue
		}
		if !inSection {
			continue
		}
		clean := stripTOMLComment(line)
		k, val, ok := strings.Cut(clean, "=")
		if !ok {
			continue
		}
		if strings.Trim(strings.TrimSpace(k), `"'`) == "command" {
			val = strings.TrimSpace(val)
			if unq, err := strconv.Unquote(val); err == nil {
				return true, unq
			}
			return true, strings.Trim(val, `"'`)
		}
	}
	return inSection, ""
}

func removeTOMLSection(content, wantTable string) string {
	lines := strings.Split(content, "\n")
	out := make([]string, 0, len(lines))
	skip := false
	prefix := wantTable + "."
	for _, line := range lines {
		if tbl, ok := parseTOMLTableName(line); ok {
			if tbl == wantTable || strings.HasPrefix(tbl, prefix) {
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
	res := strings.TrimRight(strings.Join(out, "\n"), "\n")
	if res == "" {
		return ""
	}
	return res + "\n"
}

func installTOML(t ClientTarget, binPath string) error {
	var existing string
	if raw, err := os.ReadFile(t.ConfigPath); err == nil {
		existing = removeTOMLSection(string(raw), t.RootKey+".pulse")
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
	// Resolve symlinks when target exists so dotfiles symlinks are preserved, not replaced!
	target := path
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
		if real, rErr := filepath.EvalSymlinks(path); rErr == nil && real != "" {
			target = real
		}
	}
	return fsutil.AtomicWriteFile(target, data, mode)
}
