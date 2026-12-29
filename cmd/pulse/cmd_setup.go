package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/hook"
	"github.com/lux0ra/pulse/internal/mcp"
	"github.com/lux0ra/pulse/internal/store"
	"github.com/lux0ra/pulse/internal/update"
)

func cmdMCP(args []string) int {
	allowOSEnv := false
	allTools := false
	var rest []string
	for _, a := range args {
		switch a {
		case "--allow-env":
			allowOSEnv = true
		case "--all-tools":
			allTools = true
		default:
			rest = append(rest, a)
		}
	}
	args = rest
	if len(args) > 0 {
		binPath := mcp.PulseBinaryPath()
		targets := mcp.DetectClients("", "")
		switch strings.ToLower(args[0]) {
		case "status":
			fmt.Printf("pulse binary: %s\n", binPath)
			for _, t := range targets {
				state := "not configured"
				if t.Installed {
					state = "installed (" + t.InstalledCmd + ")"
				}
				fmt.Printf("  %-14s %-18s %s  [%s]\n", t.ID, t.Name, state, t.ConfigPath)
			}
			return agent.ExitOK
		case "install":
			if len(args) < 2 {
				return usageErr("usage: pulse mcp install <antigravity|codex|claude|cursor|vscode|windsurf|opencode|all>")
			}
			want := strings.ToLower(args[1])
			matched := false
			for _, t := range targets {
				if want == "all" || t.ID == want {
					matched = true
					if err := mcp.InstallClient(t, binPath); err != nil {
						fmt.Fprintf(os.Stderr, "install %s failed: %v\n", t.ID, err)
						return 1
					}
					fmt.Printf("installed pulse MCP in %s (%s)\n", t.Name, t.ConfigPath)
				}
			}
			if !matched {
				return usageErr("unknown MCP client " + want + " (use: antigravity, codex, claude, cursor, vscode, windsurf, opencode, all)")
			}
			return agent.ExitOK
		case "uninstall", "remove":
			if len(args) < 2 {
				return usageErr("usage: pulse mcp uninstall <antigravity|codex|claude|cursor|vscode|windsurf|opencode|all>")
			}
			want := strings.ToLower(args[1])
			matched := false
			for _, t := range targets {
				if want == "all" || t.ID == want {
					matched = true
					if err := mcp.UninstallClient(t); err != nil {
						fmt.Fprintf(os.Stderr, "uninstall %s failed: %v\n", t.ID, err)
						return 1
					}
					fmt.Printf("removed pulse MCP from %s (%s)\n", t.Name, t.ConfigPath)
				}
			}
			if !matched {
				return usageErr("unknown MCP client " + want + " (use: antigravity, codex, claude, cursor, vscode, windsurf, opencode, all)")
			}
			return agent.ExitOK
		case "config", "snippet":
			fmt.Println(mcp.SnippetJSON(binPath))
			return agent.ExitOK
		default:
			return usageErr("unknown mcp subcommand: " + args[0] + " (use: status, install, uninstall, config)")
		}
	}
	st, _ := store.Open("")
	srv := mcp.NewServer(version, st)
	srv.SetAllowOSEnv(allowOSEnv)
	srv.SetAllTools(allTools)
	if err := srv.ServeStdio(context.Background(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "mcp error:", err)
		return 1
	}
	return agent.ExitOK
}

func cmdHook(args []string) int {
	if len(args) == 0 {
		return usageErr("usage: pulse hook <status|install|uninstall|check> [claude|cursor|all]")
	}
	sub := strings.ToLower(args[0])
	switch sub {
	case "check":
		raw, _ := io.ReadAll(io.LimitReader(os.Stdin, 1024*1024))
		res := hook.CheckPayload(raw)
		if !res.Blocked {
			return agent.ExitOK
		}
		if res.ClientKind == "cursor" {
			fmt.Println(hook.FormatCursorDeny(res))
			// Cursor beforeShellExecution expects exit 0 with JSON `{"permission":"deny",...}` on stdout.
			return agent.ExitOK
		}
		fmt.Fprintln(os.Stderr, res.Message)
		return 2

	case "status":
		targets := hook.DetectTargets("")
		for _, t := range targets {
			state := "not configured"
			if t.Installed {
				state = "installed (" + t.Command + ")"
			}
			fmt.Printf("  %-10s %-14s %s  [%s]\n", t.ID, t.Name, state, t.ConfigPath)
		}
		return agent.ExitOK

	case "install":
		if len(args) < 2 {
			return usageErr("usage: pulse hook install <claude|cursor|all>")
		}
		want := strings.ToLower(args[1])
		binPath := mcp.PulseBinaryPath()
		targets := hook.DetectTargets("")
		matched := false
		for _, t := range targets {
			if want == "all" || t.ID == want {
				matched = true
				if err := hook.Install(t, binPath); err != nil {
					fmt.Fprintf(os.Stderr, "hook install %s failed: %v\n", t.ID, err)
					return 1
				}
				fmt.Printf("installed curl->pulse hook in %s (%s)\n", t.Name, t.ConfigPath)
			}
		}
		if !matched {
			return usageErr("unknown hook target " + want + " (use: claude, cursor, all)")
		}
		return agent.ExitOK

	case "uninstall", "remove":
		if len(args) < 2 {
			return usageErr("usage: pulse hook uninstall <claude|cursor|all>")
		}
		want := strings.ToLower(args[1])
		targets := hook.DetectTargets("")
		matched := false
		for _, t := range targets {
			if want == "all" || t.ID == want {
				matched = true
				if err := hook.Uninstall(t); err != nil {
					fmt.Fprintf(os.Stderr, "hook uninstall %s failed: %v\n", t.ID, err)
					return 1
				}
				fmt.Printf("removed curl->pulse hook from %s (%s)\n", t.Name, t.ConfigPath)
			}
		}
		if !matched {
			return usageErr("unknown hook target " + want + " (use: claude, cursor, all)")
		}
		return agent.ExitOK

	default:
		return usageErr("unknown hook subcommand: " + args[0] + " (use: status, install, uninstall, check)")
	}
}

func cmdCompletion(args []string) int {
	if len(args) != 1 {
		return usageErr("usage: pulse completion <zsh|bash|fish>")
	}
	script, err := completionScript(args[0])
	if err != nil {
		return usageErr(err.Error())
	}
	fmt.Print(script)
	return agent.ExitOK
}

func cmdUpdate(args []string) int {
	var (
		checkOnly bool
		force     bool
		jsonOut   bool
	)
	for _, a := range args {
		switch a {
		case "--check":
			checkOnly = true
		case "--force", "-f":
			force = true
		case "--json":
			jsonOut = true
		default:
			return usageErr("unknown flag for update: " + a + " (use: --check, --force, --json)")
		}
	}
	res, err := update.Run(context.Background(), update.Options{
		CurrentVersion: version,
		CheckOnly:      checkOnly,
		Force:          force,
		CacheDir:       store.DefaultDir(),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "update error:", err)
		return agent.ExitNetwork
	}
	if jsonOut {
		b, _ := json.Marshal(res)
		fmt.Println(string(b))
		return agent.ExitOK
	}
	switch {
	case res.UpToDate && !res.Updated:
		fmt.Printf("pulse v%s is already up to date\n", res.CurrentVersion)
	case checkOnly:
		fmt.Printf("update available: v%s -> v%s (run: pulse update)\n", res.CurrentVersion, res.LatestVersion)
	default:
		fmt.Printf("updated pulse v%s -> v%s (%s)\n", res.CurrentVersion, res.LatestVersion, res.BinaryPath)
	}
	return agent.ExitOK
}
