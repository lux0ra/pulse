package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPInstallUninstallAntigravityCodexClaudeCode(t *testing.T) {
	home := t.TempDir()

	// Seed Claude Code JSON with sibling server + unrelated settings.
	claudePath := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(claudePath, []byte(`{"theme":"dark","mcpServers":{"github":{"command":"gh-mcp","args":[]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed Codex TOML with user comments + sibling MCP server.
	codexDir := filepath.Join(home, ".codex")
	_ = os.MkdirAll(codexDir, 0o755)
	codexPath := filepath.Join(codexDir, "config.toml")
	codexSeed := "# User Codex config\nmodel = \"gpt-5\"\n\n[mcp_servers.existing]\ncommand = \"foo\"\nargs = [\"bar\"]\n"
	if err := os.WriteFile(codexPath, []byte(codexSeed), 0o600); err != nil {
		t.Fatal(err)
	}

	targets := DetectClients(home, "")
	if len(targets) != 3 {
		t.Fatalf("expected 3 targets (antigravity, codex, claude), got %d", len(targets))
	}

	// Install into all 3 clients.
	for _, c := range targets {
		if c.Installed {
			t.Fatalf("expected %s not installed initially", c.ID)
		}
		if err := InstallClient(c, "/usr/local/bin/pulse"); err != nil {
			t.Fatalf("InstallClient(%s): %v", c.ID, err)
		}
	}

	// Re-detect: all 3 must show Installed == true with exact binary path.
	after := DetectClients(home, "")
	for _, c := range after {
		if !c.Installed || c.InstalledCmd != "/usr/local/bin/pulse" {
			t.Fatalf("expected %s installed with /usr/local/bin/pulse, got %+v", c.ID, c)
		}
	}

	// Verify Codex TOML kept comment, model, and sibling server intact.
	codexRaw, _ := os.ReadFile(codexPath)
	codexStr := string(codexRaw)
	if !strings.Contains(codexStr, "# User Codex config") ||
		!strings.Contains(codexStr, "[mcp_servers.existing]") ||
		!strings.Contains(codexStr, "[mcp_servers.pulse]") {
		t.Fatalf("unexpected Codex TOML after install:\n%s", codexStr)
	}

	// Verify Claude JSON kept theme + github server.
	claudeRaw, _ := os.ReadFile(claudePath)
	var parsed map[string]any
	_ = json.Unmarshal(claudeRaw, &parsed)
	if parsed["theme"] != "dark" {
		t.Fatalf("lost unrelated key 'theme': %+v", parsed)
	}
	if _, ok := parsed["mcpServers"].(map[string]any)["github"]; !ok {
		t.Fatalf("lost sibling server 'github'")
	}

	// Verify Antigravity config created at ~/.gemini/config/mcp_config.json.
	agyRaw, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "mcp_config.json"))
	if err != nil || !strings.Contains(string(agyRaw), `"pulse"`) {
		t.Fatalf("unexpected Antigravity config: %s (err=%v)", agyRaw, err)
	}

	// Uninstall from all 3 and verify sibling entries remain intact.
	for _, c := range after {
		if err := UninstallClient(c); err != nil {
			t.Fatalf("UninstallClient(%s): %v", c.ID, err)
		}
	}
	afterDel := DetectClients(home, "")
	for _, c := range afterDel {
		if c.Installed {
			t.Fatalf("expected %s uninstalled", c.ID)
		}
	}
	codexRaw2, _ := os.ReadFile(codexPath)
	if !strings.Contains(string(codexRaw2), "[mcp_servers.existing]") || strings.Contains(string(codexRaw2), "[mcp_servers.pulse]") {
		t.Fatalf("Codex uninstall broke config:\n%s", codexRaw2)
	}
}
