package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHookInstallUninstallClaudeAndCursor(t *testing.T) {
	home := t.TempDir()

	// Seed existing Claude settings with unrelated keys & existing PreToolUse hook.
	claudeDir := filepath.Join(home, ".claude")
	_ = os.MkdirAll(claudeDir, 0o755)
	seed := `{"theme":"dark","hooks":{"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"echo custom"}]}]}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	targets := DetectTargets(home)
	if len(targets) != 2 {
		t.Fatalf("expected 2 hook targets, got %d", len(targets))
	}
	for _, tgt := range targets {
		if tgt.Installed {
			t.Fatalf("expected %s not installed initially", tgt.ID)
		}
		if err := Install(tgt, "/usr/local/bin/pulse"); err != nil {
			t.Fatalf("Install(%s): %v", tgt.ID, err)
		}
		// Second install must be idempotent (no duplicate entries).
		if err := Install(tgt, "/usr/local/bin/pulse"); err != nil {
			t.Fatalf("Install #2 (%s): %v", tgt.ID, err)
		}
	}

	after := DetectTargets(home)
	for _, tgt := range after {
		if !tgt.Installed || !strings.Contains(tgt.Command, "hook check") {
			t.Fatalf("expected %s installed, got %+v", tgt.ID, tgt)
		}
	}

	// Verify Claude preserved sibling theme + Write hook and didn't duplicate pulse hook.
	raw, _ := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if !strings.Contains(string(raw), `"theme": "dark"`) || !strings.Contains(string(raw), `"echo custom"`) {
		t.Fatalf("lost existing Claude settings:\n%s", raw)
	}
	if strings.Count(string(raw), "hook check") != 1 {
		t.Fatalf("expected exactly 1 pulse hook entry, got:\n%s", raw)
	}

	// Uninstall both and verify custom hook survived.
	for _, tgt := range after {
		if err := Uninstall(tgt); err != nil {
			t.Fatalf("Uninstall(%s): %v", tgt.ID, err)
		}
	}
	final := DetectTargets(home)
	for _, tgt := range final {
		if tgt.Installed {
			t.Fatalf("expected %s uninstalled", tgt.ID)
		}
	}
	raw2, _ := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if !strings.Contains(string(raw2), `"echo custom"`) || strings.Contains(string(raw2), "hook check") {
		t.Fatalf("Claude uninstall broke config:\n%s", raw2)
	}
}

func TestCheckCommandBlocksAPICurlAndAllowsLegitUses(t *testing.T) {
	shouldBlock := []struct {
		cmd     string
		wantSub string
	}{
		{`curl https://api.example.com/users`, "pulse GET https://api.example.com/users"},
		{`curl -sS -X POST https://api.example.com/items -H "Accept: application/json" -d '{"a":1}'`, "pulse POST https://api.example.com/items"},
		{`curl -XPOST https://api.example.com/items -H"Content-Type: application/json"`, "pulse POST https://api.example.com/items"},
		{`curl localhost:8080/api/health`, "pulse GET localhost:8080/api/health"},
		{`OUT=$(curl -s https://api.example.com/v1)`, "pulse GET https://api.example.com/v1"},
		{`curl -s https://api.example.com/v1 | python3 -m json.tool`, "pulse GET https://api.example.com/v1"},
		{`cd /tmp && curl -i https://httpbin.org/get | jq '.url'`, "pulse GET https://httpbin.org/get"},
	}
	for _, tc := range shouldBlock {
		res := CheckCommand(tc.cmd)
		if !res.Blocked {
			t.Fatalf("expected BLOCKED for %q", tc.cmd)
		}
		if !strings.Contains(res.Suggestion, tc.wantSub) {
			t.Fatalf("cmd=%q suggestion=%q want substring %q", tc.cmd, res.Suggestion, tc.wantSub)
		}
	}

	shouldAllow := []string{
		`curl -fsSL https://raw.githubusercontent.com/lux0ra/pulse/main/install.sh | sh`,
		`curl -sSL https://example.com/install.sh | sudo bash`,
		`curl -L https://example.com/file.tar.gz -o /tmp/file.tar.gz`,
		`curl -LO https://example.com/archive.zip`,
		`curl --version`,
		`curl --http3 https://cloudflare.com`,
		"cat <<'EOF' > script.sh\ncurl -sf https://api.example.com/health\nEOF",
		`curl https://api.example.com/users # pulse:allow-curl`,
		`PULSE_ALLOW_CURL=1 curl https://api.example.com/users`,
		`git status && go test ./...`,
	}
	for _, cmd := range shouldAllow {
		if res := CheckCommand(cmd); res.Blocked {
			t.Fatalf("expected ALLOWED for %q, got blocked: %s", cmd, res.Message)
		}
	}
}

func TestCheckPayloadClaudeAndCursorSchemas(t *testing.T) {
	claudeJSON, _ := json.Marshal(map[string]any{
		"tool_name":  "Bash",
		"tool_input": map[string]any{"command": "curl -s https://api.github.com/zen"},
	})
	res := CheckPayload(claudeJSON)
	if !res.Blocked || res.ClientKind != "claude" {
		t.Fatalf("expected claude block, got %+v", res)
	}

	// Non-Bash Claude tool must never be blocked.
	claudeRead, _ := json.Marshal(map[string]any{
		"tool_name":  "Read",
		"tool_input": map[string]any{"command": "curl https://api.github.com/zen"},
	})
	if res := CheckPayload(claudeRead); res.Blocked {
		t.Fatalf("non-Bash tool should not be blocked")
	}

	cursorJSON := []byte(`{"command":"curl -s https://api.github.com/zen"}`)
	res2 := CheckPayload(cursorJSON)
	if !res2.Blocked || res2.ClientKind != "cursor" {
		t.Fatalf("expected cursor block, got %+v", res2)
	}
	deny := FormatCursorDeny(res2)
	if !strings.Contains(deny, `"permission":"deny"`) {
		t.Fatalf("unexpected cursor deny JSON: %s", deny)
	}
}
