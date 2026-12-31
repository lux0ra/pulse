package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-isatty"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
	"github.com/lux0ra/pulse/internal/update"
)

var (
	version = "1.5.1"
	commit  = "local"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	finishUpdateNotice := startCLIUpdateCheck(args)
	code := dispatchCLI(args)
	finishUpdateNotice(code)
	return code
}

func startCLIUpdateCheck(args []string) func(exitCode int) {
	noop := func(int) {}
	if len(args) == 0 || !isTerminal(os.Stderr) || update.NotifyDisabled() || shouldSkipUpdateNotice(args) {
		return noop
	}
	cacheDir := store.DefaultDir()
	cachedNotice, needsRefresh := update.ReadCachedNotice(version, cacheDir, time.Now())
	if !needsRefresh {
		if cachedNotice == nil {
			return noop
		}
		return func(int) {
			fmt.Fprintln(os.Stderr, "\n"+cachedNotice.String())
		}
	}

	// Refresh in-process (never spawns detached child processes) concurrently with the command.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	doneCh := make(chan *update.Notice, 1)
	go func() {
		notice, _ := update.RefreshCache(ctx, update.Options{CurrentVersion: version}, cacheDir, time.Now())
		doneCh <- notice
	}()

	return func(int) {
		defer cancel()
		notice := cachedNotice
		select {
		case fresh := <-doneCh:
			if fresh != nil {
				notice = fresh
			}
		case <-time.After(250 * time.Millisecond):
			// Never stall interactive CLI on slow/offline networks.
		}
		if notice != nil {
			fmt.Fprintln(os.Stderr, "\n"+notice.String())
		}
	}
}

func shouldSkipUpdateNotice(args []string) bool {
	if len(args) == 0 || hasHelpFlag(args) {
		return true
	}
	cmd := strings.ToLower(args[0])
	switch cmd {
	case "tui", "mcp", "hook", "hooks", "completion", "completions",
		"update", "upgrade", "-v", "-V", "--version", "version",
		"--help-agent", "--help-agent=full", "-h", "--help", "help":
		return true
	}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--raw-body", "--status-only", "--json", "--quiet", "-q":
			// Note: -q is --query on requests, so only skip machine-output long flags below.
			if args[i] != "-q" {
				return true
			}
		case "-o", "--output":
			if i+1 < len(args) && args[i+1] == "-" {
				return true
			}
		}
	}
	return false
}

func dispatchCLI(args []string) int {
	if len(args) == 0 {
		if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
			if err := runTUI(version); err != nil {
				fmt.Fprintln(os.Stderr, "tui error:", err)
				return 1
			}
			return agent.ExitOK
		}
		fmt.Fprintln(os.Stderr, agent.HelpAgent())
		return agent.ExitUsage
	}

	if args[0] == "-I" || args[0] == "--head" {
		if hasHelpFlag(args[1:]) {
			printSubcommandHelp("head")
			return agent.ExitOK
		}
		return cmdRequest(http.MethodHead, append([]string{"--headers", "all"}, args[1:]...))
	}

	// `pulse -v` alone prints version; `pulse -v https://...` runs a verbose trace request (curl parity).
	if (args[0] == "-v" || args[0] == "-V") && len(args) > 1 && args[0] == "-v" {
		if hasHelpFlag(args[1:]) {
			printSubcommandHelp("get")
			return agent.ExitOK
		}
		return cmdRequest("", args)
	}

	cmd := strings.ToLower(args[0])
	if len(args) > 1 && hasHelpFlag(args[1:]) {
		if printSubcommandHelp(cmd) {
			return agent.ExitOK
		}
	}
	switch cmd {
	case "-v", "-V", "--version", "version":
		fmt.Printf("pulse %s (%s)\n", version, commit)
		return agent.ExitOK
	case "--help-agent":
		fmt.Println(agent.HelpAgent())
		return agent.ExitOK
	case "--help-agent=full":
		fmt.Println(agent.HelpAgentFull())
		return agent.ExitOK
	case "-h", "--help", "help":
		if cmd == "help" && len(args) > 1 {
			if printSubcommandHelp(args[1]) {
				return agent.ExitOK
			}
		}
		printHelp()
		return agent.ExitOK
	case "tui":
		if err := runTUI(version); err != nil {
			fmt.Fprintln(os.Stderr, "tui error:", err)
			return 1
		}
		return agent.ExitOK
	case "mcp":
		return cmdMCP(args[1:])
	case "hook", "hooks":
		return cmdHook(args[1:])
	case "get", "post", "put", "patch", "delete", "head", "options", "req":
		method := strings.ToUpper(cmd)
		if cmd == "req" {
			method = ""
		}
		return cmdRequest(method, args[1:])
	case "inspect":
		return cmdInspect(args[1:])
	case "diff":
		return cmdDiff(args[1:])
	case "run":
		return cmdRun(args[1:])
	case "spec":
		return cmdSpec(args[1:])
	case "gql", "graphql":
		return cmdGraphQL(args[1:])
	case "load", "bench":
		return cmdLoad(args[1:])
	case "watch", "poll":
		return cmdWatch(args[1:])
	case "dns", "dig":
		return cmdDNS(args[1:])
	case "cert", "tls":
		return cmdCert(args[1:])
	case "replay":
		return cmdReplay(args[1:])
	case "from-curl":
		return cmdFromCurl(args[1:])
	case "import-postman", "from-postman":
		return cmdImportPostman(args[1:])
	case "import-har", "from-har":
		return cmdImportHAR(args[1:])
	case "completion", "completions":
		return cmdCompletion(args[1:])
	case "ws", "websocket":
		return cmdWS(args[1:])
	case "batch":
		return cmdBatch(args[1:])
	case "stats":
		return cmdStats(args[1:])
	case "history":
		return cmdHistory(args[1:])
	case "cache":
		return cmdCache(args[1:])
	case "update", "upgrade":
		return cmdUpdate(args[1:])
	default:
		if strings.HasPrefix(args[0], "http://") || strings.HasPrefix(args[0], "https://") {
			return cmdRequest(http.MethodGet, args)
		}
		if strings.HasPrefix(args[0], "ws://") || strings.HasPrefix(args[0], "wss://") {
			return cmdWS(args)
		}
		// Route top-level curl-style flags (e.g. `pulse -X POST https://...`, `pulse -sSL https://...`, `pulse -H ... URL`)
		// straight into cmdRequest for seamless curl drop-in parity!
		if strings.HasPrefix(args[0], "-") && len(args) > 1 {
			return cmdRequest("", args)
		}
		fmt.Fprintf(os.Stderr, "unknown command %q (try: pulse --help-agent)\n", args[0])
		return agent.ExitUsage
	}
}

// expandShortFlags splits combined short curl-style flags (e.g. `-sSLf`, `-fk`, `-XPOST`)
// while respecting `--` end-of-flags markers and value-taking short flags.
func expandShortFlags(args []string, valueShorts string) []string {
	out := make([]string, 0, len(args))
	stop := false
	for _, a := range args {
		if stop || !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "--") || len(a) <= 2 {
			if a == "--" {
				stop = true
			}
			out = append(out, a)
			continue
		}
		flags := a[1:]
		for j := 0; j < len(flags); j++ {
			ch := flags[j]
			out = append(out, "-"+string(ch))
			if strings.IndexByte(valueShorts, ch) >= 0 {
				if j+1 < len(flags) {
					out = append(out, flags[j+1:])
				}
				break
			}
		}
	}
	return out
}

// parseDurationFlex accepts both Go durations (`5s`, `500ms`) and curl-style bare seconds (`5`, `1.5`).
func parseDurationFlex(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if secs, err := strconv.ParseFloat(v, 64); err == nil && secs >= 0 {
		return time.Duration(secs * float64(time.Second)), nil
	}
	return time.ParseDuration(v)
}

func expandEqFlags(args []string) []string {
	out := make([]string, 0, len(args))
	stop := false
	for _, a := range args {
		if stop {
			out = append(out, a)
			continue
		}
		if a == "--" {
			stop = true
			out = append(out, a)
			continue
		}
		if strings.HasPrefix(a, "--") {
			if fl, val, ok := strings.Cut(a, "="); ok {
				out = append(out, fl, val)
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func parseHeaderMode(v string) (shrink.HeaderMode, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "signal":
		return shrink.HeadersSignal, true
	case "all":
		return shrink.HeadersAll, true
	case "none":
		return shrink.HeadersNone, true
	default:
		return "", false
	}
}

func estimateRawResponseTokens(meta store.EntryMeta) int64 {
	return shrink.EstimateRawTokens(meta.BodySize, meta.Headers)
}

func usageErr(msg string) int {
	fmt.Fprintln(os.Stderr, "error:", msg)
	return agent.ExitUsage
}

func isTerminal(f *os.File) bool {
	if isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd()) {
		return true
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func printHelp() {
	fmt.Printf(`Pulse %s — Fast, token-efficient API CLI, MCP server & TUI for AI agents and humans.

USAGE:
  pulse                         Open interactive TUI (in a terminal)
  pulse <method> <url> [flags]  Send HTTP request (get|post|put|patch|delete|head|options)
  pulse inspect [ref] [flags]   Inspect cached response offline (@last, @prev, r_xxxxxx)
  pulse diff [refA] [refB]      Semantic diff between two cached responses
  pulse run [file|dir] [flags]  Run YAML API test collection (--junit xml)
  pulse spec <file|url> [flags] Compact OpenAPI map | pulse spec gen <spec>
  pulse gql <url> [query]       Send GraphQL query or compact --introspect
  pulse ws <ws://url> [-m msg]  Send/receive WebSocket frames (RFC 6455)
  pulse load <url> [-n 50 -c 5] Fast concurrent latency & RPS check
  pulse watch <url> [-n 5 -i 1s] Live uncached API polling with per-tick diffs
  pulse dns <domain> [@1.1.1.1]  Compact DNS lookup (A/AAAA/CNAME/MX/NS/TXT)
  pulse cert <host[:port]>       Compact TLS certificate chain & expiry check
  pulse replay [@last] [flags]   Replay cached request with optional overrides
  pulse from-curl "curl ..."    Convert/run curl command (--yaml, --run)
  pulse import-postman <file>   Convert Postman v2.x JSON collection to YAML
  pulse import-har <file.har>   Convert browser DevTools HAR to clean YAML
  pulse mcp [status|install]    Stdio MCP server & setup (7 AI clients)
  pulse hook [install|status]   Redirect agent curl calls to pulse (claude|cursor)
  pulse completion <zsh|bash|fish> Generate shell completion script
  pulse history [-n 15]         Show recent cached requests
  pulse cache [dir|clear]       Manage local response cache
  pulse update [--check]        Self-update pulse to the latest GitHub release
  pulse --help-agent            Ultra-compact cheatsheet for AI agents

REQUEST FLAGS:
  -H, --header "Key: Value"     Add header (repeatable)
  -q, --query key=val           Add URL-encoded query param (repeatable)
  -d, --data <str|@file|@->     Request body (or pipe via stdin)
  -j, --json-body <json>        JSON body (sets Content-Type: application/json)
  -F, --form key=val|k=@file    Multipart form field / file upload
      --data-urlencode k=v      URL-encoded form body
  -u, --user user:pass          HTTP Basic Auth (auto-redacted)
  -o, --output <file>           Stream raw response body to file
  -b, -c, --cookies <file>      Load & persist cookies
      --retry <N>               Retry on 429/5xx/network with backoff
      --cert/--key/--cacert     Client mTLS certs & custom CA
      --proxy <url>             Explicit HTTP/HTTPS proxy
      --resolve host:port:ip    Override DNS resolution (keeps TLS SNI & Host)
      --dns-server <ip[:port]>  Custom DNS resolver (e.g. 1.1.1.1)
  -4, -6 / --http1.1            Force IPv4/IPv6 or HTTP/1.1
  -I, --head / --status-only    HEAD headers or numeric status code only
      --raw-body                Pipe raw response body to stdout without wrappers
      --unix-socket <path>      Connect via Unix domain socket (e.g. Docker API)
      --paginate [--max-pages]  Follow Link rel="next" or next_cursor
      --snapshot / --update-snapshot  Check or update JSON schema contract snapshot
      --pick <expr>             Select JSON path (e.g. .items[0:3].{id,name})
      --schema / --diff <ref>   Schema-only or semantic diff output
      --max-tokens <N>          Hard token budget (default: 400)
  -f, --fail                    Exit 4 on HTTP 4xx/5xx

EXIT CODES:
  0  Success   2  Usage/Validation   3  Network/TLS   4  HTTP 4xx/5xx   5  Assert/Drift failed

ENV:
  PULSE_NO_UPDATE_CHECK=1       Disable interactive GitHub update checks (also respects DO_NOT_TRACK=1 and CI)
`, version)
}
