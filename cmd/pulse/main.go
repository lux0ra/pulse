package main

import (
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
)

var (
	version = "1.4.0"
	commit  = "local"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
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
		return cmdRequest(http.MethodHead, append([]string{"--headers", "all"}, args[1:]...))
	}

	cmd := strings.ToLower(args[0])
	switch cmd {
	case "-v", "--version", "version":
		fmt.Printf("pulse %s (%s)\n", version, commit)
		return agent.ExitOK
	case "--help-agent":
		fmt.Println(agent.HelpAgent())
		return agent.ExitOK
	case "-h", "--help", "help":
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
		fmt.Fprintf(os.Stderr, "unknown command %q (try: pulse --help-agent)\n", args[0])
		return agent.ExitUsage
	}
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
	hdrBytes := int64(len(meta.Status) + 12)
	for k, vals := range meta.Headers {
		hdrBytes += int64(len(k) + 4)
		for _, v := range vals {
			hdrBytes += int64(len(v) + 2)
		}
	}
	return (meta.BodySize + hdrBytes) * 10 / 34
}

func usageErr(msg string) int {
	fmt.Fprintln(os.Stderr, "error:", msg)
	return agent.ExitUsage
}

func isTerminal(f *os.File) bool {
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
`, version)
}
