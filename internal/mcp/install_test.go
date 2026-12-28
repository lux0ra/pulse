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
	if len(targets) != 7 {
		t.Fatalf("expected 7 targets (antigravity, codex, claude, cursor, vscode, windsurf, opencode), got %d", len(targets))
	}

	// Install into all 7 clients.
	for _, c := range targets {
		if c.Installed {
			t.Fatalf("expected %s not installed initially", c.ID)
		}
		if err := InstallClient(c, "/usr/local/bin/pulse"); err != nil {
			t.Fatalf("InstallClient(%s): %v", c.ID, err)
		}
	}

	// Re-detect: all 7 must show Installed == true with exact binary path.
	after := DetectClients(home, "")
	for _, c := range after {
		if !c.Installed || c.InstalledCmd != "/usr/local/bin/pulse" {
			t.Fatalf("expected %s installed with /usr/local/bin/pulse, got %+v", c.ID, c)
		}
		if c.ID == "vscode" {
			raw, _ := os.ReadFile(c.ConfigPath)
			if !strings.Contains(string(raw), `"servers"`) || !strings.Contains(string(raw), `"stdio"`) {
				t.Fatalf("unexpected VS Code config: %s", raw)
			}
		}
		if c.ID == "opencode" {
			raw, _ := os.ReadFile(c.ConfigPath)
			if !strings.Contains(string(raw), `"mcp"`) || !strings.Contains(string(raw), `"local"`) {
				t.Fatalf("unexpected OpenCode config: %s", raw)
			}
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

func TestAuditMCPInstallNullJSONTOMLCommentsAndSymlink(t *testing.T) {
	home := t.TempDir()

	// 1. JSON file containing literal `null` must NOT panic.
	claudePath := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(claudePath, []byte("null\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	targets := DetectClients(home, "")
	for _, c := range targets {
		if c.ID == "claude" {
			if err := InstallClient(c, "/usr/local/bin/pulse"); err != nil {
				t.Fatalf("InstallClient on null JSON failed: %v", err)
			}
		}
	}

	// 2. Codex TOML with inline comments & quoted section must NOT create duplicate table, and symlink must survive.
	realDir := t.TempDir()
	realCodex := filepath.Join(realDir, "config.toml")
	seed := "[ mcp_servers.\"pulse\" ] # existing comment\ncommand_timeout = 30\ncommand = \"/old/pulse\" # old\nargs = [\"mcp\"]\n"
	if err := os.WriteFile(realCodex, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	codexDir := filepath.Join(home, ".codex")
	_ = os.MkdirAll(codexDir, 0o755)
	codexLink := filepath.Join(codexDir, "config.toml")
	if err := os.Symlink(realCodex, codexLink); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}

	targets = DetectClients(home, "")
	for _, c := range targets {
		if c.ID == "codex" {
			if !c.Installed || c.InstalledCmd != "/old/pulse" {
				t.Fatalf("failed to detect commented/quoted TOML section: %+v", c)
			}
			if err := InstallClient(c, "/new/pulse"); err != nil {
				t.Fatalf("InstallClient(codex): %v", err)
			}
		}
	}
	// Verify symlink preserved and only 1 pulse table exists.
	if info, err := os.Lstat(codexLink); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("dotfiles symlink was broken by atomic write")
	}
	raw, _ := os.ReadFile(realCodex)
	if strings.Count(string(raw), "mcp_servers") != 1 || !strings.Contains(string(raw), `"/new/pulse"`) {
		t.Fatalf("duplicate or broken TOML section:\n%s", raw)
	}
}
