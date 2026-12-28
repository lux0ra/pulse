package main

import (
	"strings"
	"testing"
)

func TestCompletionScripts(t *testing.T) {
	for _, sh := range []string{"bash", "zsh", "fish"} {
		out, err := completionScript(sh)
		if err != nil {
			t.Fatalf("completionScript(%s): %v", sh, err)
		}
		if !strings.Contains(out, "import-har") || !strings.Contains(out, "hook") || !strings.Contains(out, "opencode") {
			t.Fatalf("%s completion missing expected subcommands/clients", sh)
		}
	}
	if _, err := completionScript("powershell"); err == nil {
		t.Fatalf("expected error for unsupported shell")
	}
}
