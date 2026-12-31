package main

import (
	"fmt"
	"strings"
)

// hasHelpFlag reports whether args contains -h or --help before any `--` end-of-flags marker.
func hasHelpFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

// printSubcommandHelp prints focused, token-efficient usage for any Pulse subcommand.
func printSubcommandHelp(cmd string) bool {
	switch strings.ToLower(cmd) {
	case "get", "post", "put", "patch", "delete", "head", "options", "req", "-i", "--head":
		lc := strings.ToLower(cmd)
		usageCmd := lc
		if usageCmd == "-i" || usageCmd == "--head" {
			usageCmd = "head"
		}
		fmt.Println("Usage: pulse " + usageCmd + ` <url> [flags]

DATA & HEADERS:
  -X, --method <VERB>           HTTP method (GET, POST, PUT, PATCH, DELETE, HEAD)
  -H, --header "Key: Value"     Add header (repeatable; "Key:" removes default header)
  -q, --query key=val           URL-encoded query parameter (repeatable)
  -d, --data <str|@file|@->     Request body (repeatable; auto-sets POST)
      --data-raw / --data-binary  Literal body without '@' file expansion / raw bytes
      --data-urlencode k=v      URL-encoded form field (repeatable)
  -j, --json-body <json>        JSON body (sets Content-Type: application/json)
  -F, --form k=v|k=@file        Multipart field / streaming file upload (;type=, ;filename=)
  -G, --get                     Append -d data as URL query parameters with GET
  -T, --upload-file <file>      Stream file as PUT body
  -u, --user user:pass          HTTP Basic Auth (auto-redacted)
  -n, --netrc / --netrc-file    Read credentials from ~/.netrc or custom file
  -A, --user-agent / -e, --referer  Set User-Agent or Referer header

OUTPUT & SHRINKING:
      --pick <expr>             JSON filter, HTML CSS selector, or XML tag/path (e.g. 'loc', 'head link[rel=canonical]')
      --schema                  JSON schema only
      --dom                     Compact HTML DOM skeleton + <head> SEO/OG summary
      --meta                    Compact HTML <head> SEO/OG/canonical/robots/hreflang summary
      --spa / --extract [mode]  Extract SPA hydration JSON (auto|next|nuxt|ld+json|state|json)
      --links [--internal|--external]  Compact deduplicated links table from HTML
      --forms                   Compact form actions, methods, and hidden/CSRF fields
      --browser / --profile chrome  Send realistic browser headers for scraping
      --diff [@last|ref]        Semantic diff against cached response
      --if-modified / --etag [@last]  Conditional If-None-Match / If-Modified-Since request
      --headers <signal|all|none>  Response header detail (default: signal)
  -N, --stream [--max-events N] [--wait 5s]  Bounded live SSE/NDJSON stream capture
  -I, --head / -i, --include    HEAD + all headers / include all headers
      --raw / --raw-body        Raw truncated preview / exact raw stdout without wrappers
      --status-only             Print only numeric HTTP status code (e.g. 200)
  -v, --trace                   Show HTTP proto, remote IP, TLS cert, redirects & timings
  -o, --output <file|->         Stream raw response body to file (or stdout with -)
  -O, --remote-name / -D <file> Save using URL filename / dump response headers to file
  -w, --write-out <fmt>         curl-style format (%{http_code}, %{time_total}, %{json}, ...)
      --max-tokens <N>          Hard token budget (default: 400)
      --json / -f, --fail       Structured JSON output / exit 4 on HTTP 4xx/5xx
      --no-cache / --no-redact  Bypass disk cache / disable redaction

NETWORK, TLS & PAGINATION:
  -L, --follow                  Follow redirects (default: true)
      --no-follow, --no-redirect  Do not follow redirects
      --max-redirs <N>          Maximum redirects
  -b, -c, --cookies <spec|file> Send/save cookies (inline k=v or Netscape cookies.txt)
  -r, --range / -C, --continue-at  Byte range or resumable download (-C -)
      --timeout, -m <dur|sec>   Request timeout (e.g. 10s or 10)
      --connect-timeout <dur>   TCP/TLS dial timeout
      --retry <N> [--retry-delay]  Retry on 408/429/5xx/network errors
  -k, --insecure                Skip TLS verification
      --tlsv1.2 / --tlsv1.3 / --tls-max <1.2|1.3>  TLS version bounds
      --cert / --key / --cacert Client mTLS certs & custom CA
  -x, --proxy / --socks5 / --socks5-hostname / -U / --noproxy  Proxy settings
      --resolve host:port:ip    Override DNS while keeping Host & TLS SNI
      --connect-to h1:p1:h2:p2  Route host:port to another target host:port
      --dns-server <ip[:port]>  Custom DNS resolver (e.g. 1.1.1.1)
  -4, --ipv4 / -6, --ipv6 / --http1.1 / --unix-socket <path>
      --paginate [--max-pages N] [--cursor-param name]  Auto-paginate Link/cursor APIs
      --snapshot [key] / --update-snapshot  Check or save JSON schema snapshot
      --env <name> / --var k=v  Environment & variable overrides

EXAMPLES:
` + requestHelpExamples(usageCmd))
		return true

	case "tui":
		fmt.Println(`Usage: pulse [tui]

Launch Pulse's interactive mouse + keyboard terminal UI (Postman-like TUI).

SHORTCUTS:
  Enter           Send request / run selected test
  Ctrl+K          Command Palette (all actions & update check)
  Ctrl+B          Toggle Headers & Body drawer
  Ctrl+O          Edit multiline body in $EDITOR
  Ctrl+S          Save/update request in active .pulse.yaml
  Ctrl+T          Cycle HTTP method (GET/POST/PUT/PATCH/DELETE/HEAD)
  Ctrl+F          Offline JSON filter (--pick)
  Ctrl+E          Switch environment & inspect masked vars
  Ctrl+Y          Copy current response view to clipboard
  1-4 / F1-F4     Switch views: Send · Tests · History · MCP`)
		return true

	case "inspect":
		fmt.Println(`Usage: pulse inspect [ref] [flags]

Inspect a cached response offline in 0 ms (default ref: @last, or @prev, r_xxxxxx).

FLAGS:
      --pick <expr>             JSON filter, HTML CSS selector, or XML tag/path (e.g. 'url.{loc,lastmod}')
      --grep <pattern>          Streaming regex/substring search (RE2, supports a|b)
  -E, --regex                   Strict RE2 regex mode for --grep (errors on invalid syntax)
  -F, --fixed-strings           Literal substring mode for --grep (no regex metacharacters)
      --schema                  JSON schema only
      --dom                     Compact HTML DOM skeleton + <head> SEO/OG summary
      --meta                    Compact HTML <head> SEO/OG/canonical/robots/hreflang summary
      --spa / --extract [mode]  Extract SPA JSON offline (auto|next|nuxt|ld+json|state|json) + --pick
      --links [--internal|--external] / --forms  Extract links or forms offline
      --lines <start:end> / --head-lines N / --tail-lines N  Slice cached body lines (0 ms)
      --count                   Return only match count for --grep or --pick (~5 tokens)
      --cookies                 Inspect parsed Set-Cookie attributes from cached headers
      --headers <signal|all|none>  Response header detail
  -v, --trace                   Show cached proto/IP/TLS/redirect diagnostics
      --raw / --raw-body        Raw truncated preview / exact raw stdout without wrappers
      --pretty                  Pretty-print JSON (wrapped in <untrusted-body>)
  -o, --output <file>           Export raw or --pick body cleanly to file
      --as-curl                 Export redacted reproducible curl command
      --max-tokens <N>          Hard token budget (default: 500)
      --json                    Structured JSON output

EXAMPLES:
  pulse inspect @last --grep 'canonical|hreflang|og:url'
  pulse inspect @last --meta
  pulse inspect @last --pick '.data[0:10].{id,name}' -o top10.json`)
		return true

	case "diff":
		fmt.Println(`Usage: pulse diff [refA] [refB] [flags]

Semantic JSON, status, and header diff between two cached responses (defaults: @prev @last).

FLAGS:
      --max-tokens <N>          Token budget (default: 400)
      --json                    Structured JSON output`)
		return true

	case "run":
		fmt.Println(`Usage: pulse run [file.pulse.yaml|dir] [flags]

Run a YAML API test collection (1 line on all-pass, exact assertion diffs on fail).

FLAGS:
      --env <name>              Environment from collection/.env.<name>
      --only <step>             Run only named step (auto-runs depends_on prerequisites)
      --var key=val             Override template variable (repeatable)
      --fail-fast               Stop on first failing step
      --junit <report.xml>      Write JUnit XML report for CI
  -v, --verbose                 Show every passing step
  -k, --insecure                Skip TLS verification
      --max-tokens <N>          Token budget (default: 600)
      --json                    Structured JSON output`)
		return true

	case "spec":
		fmt.Println(`Usage:
  pulse spec <file|url> [flags]                 Compact OpenAPI/Swagger endpoint & schema map
  pulse spec gen <file|url> [-o pulse.yaml]     Generate runnable YAML collection from OpenAPI

FLAGS:
      --grep <pattern>          Filter endpoints by substring
      --endpoint <route>        Inspect one route in detail (e.g. "POST /v1/orders")
  -o, --output <file>           Output YAML file for 'spec gen'
      --base-url <url>          Override base_url in generated collection
      --max-tokens <N>          Token budget (default: 500)
      --json                    Structured JSON output`)
		return true

	case "gql", "graphql":
		fmt.Println(`Usage: pulse gql <url> [query|@file] [flags]

FLAGS:
      --introspect              Compact GraphQL schema summary (queries/mutations/types)
      --vars <json>             GraphQL variables JSON object
      --op <name>               Operation name
  -H, --header "Key: Value"     Add header (repeatable)
  -u, --user user:pass          HTTP Basic Auth
      --pick <expr>             JSON path/filter on response
      --timeout, -m <dur>       Request timeout
  -k, --insecure / -x, --proxy / --resolve h:p:ip
      --max-tokens <N> / --json`)
		return true

	case "ws", "websocket":
		fmt.Println(`Usage: pulse ws <ws://|wss://url> [flags]

FLAGS:
  -m, --send <msg|@file>        Send text frame (repeatable)
  -n, --count <N>               Stop after receiving N frames (default: 10)
      --wait <dur>              Receive timeout (default: 5s)
  -H, --header "Key: Value"     Handshake header (repeatable)
  -u, --user user:pass          HTTP Basic Auth
  -x, --proxy <url>             HTTP CONNECT proxy
  -k, --insecure                Skip TLS verification
      --max-tokens <N> / --json`)
		return true

	case "load", "bench":
		fmt.Println(`Usage: pulse load <url> [flags]

Fast concurrent HTTP load test returning 1-line p50/p95/p99/RPS.

FLAGS:
  -n, --requests <N>            Total requests (default: 50)
  -c, --concurrency <N>         Concurrent workers (default: 5)
  -X, --method <VERB>           HTTP method (default: GET)
  -H, --header "Key: Value"     Add header (repeatable)
  -d, --data <body>             Request body
  -u, --user user:pass          HTTP Basic Auth
  -x, --proxy <url> / -k, --insecure / --timeout <dur>
      --json                    Structured JSON output`)
		return true

	case "watch", "poll":
		fmt.Println(`Usage: pulse watch <url> [flags]

Live uncached API polling (Cache-Control: no-cache) with semantic per-tick diffs.

FLAGS:
  -n, --count <N>               Number of polls (default: 5)
  -i, --interval <dur>          Delay between polls (default: 1s)
      --until <expr>            Stop early when condition matches (e.g. '$.state=ready' or 'status=200')
  -X, --method / -H, --header / -d, --data / -u, --user
      --no-cache / --no-follow / --no-redirect / -k, --insecure / -x, --proxy / --timeout <dur>
      --max-tokens <N> / --json`)
		return true

	case "dns", "dig":
		fmt.Println(`Usage: pulse dns <domain> [@server] [flags]

Compact DNS lookup (A, AAAA, CNAME, MX, NS, TXT).

FLAGS:
      --server, --dns-server <ip[:port]>  Custom DNS resolver (or @1.1.1.1)
      --timeout <dur>                     Lookup timeout (default: 5s)
      --json                              Structured JSON output`)
		return true

	case "cert", "tls":
		fmt.Println(`Usage: pulse cert <host[:port]> [flags]

Compact TLS handshake & certificate chain inspection (leaf/intermediate/root, SANs, expiry, ALPN, cipher).

FLAGS:
      --servername, --sni <host>  Override TLS SNI hostname
  -k, --insecure                  Do not fail exit code on expired/self-signed cert
      --timeout, -m <dur>         Handshake timeout (default: 8s)
      --json                      Structured JSON output`)
		return true

	case "replay":
		fmt.Println(`Usage: pulse replay [@last|ref] [override flags...]

Replay a cached request (reusing its method, URL, non-redacted headers and body) with optional overrides.

EXAMPLES:
  pulse replay @last -v
  pulse replay r_abc123 -H "X-Debug: 1" --diff @last`)
		return true

	case "batch":
		fmt.Println(`Usage: pulse batch <METHOD> <URL> [<METHOD> <URL> ...] [flags]

Run multiple HTTP requests in parallel (1 compact line per URL).

FLAGS:
  -H, --header "Key: Value"     Shared header (repeatable)
  -u, --user / -k, --insecure / -x, --proxy / --resolve h:p:ip / --dns-server <ip>
      --cert / --key / --cacert / --retry <N> / -4 / -6 / --http1.1 / --timeout, -m <dur>
      --json`)
		return true

	case "from-curl":
		fmt.Println(`Usage: pulse from-curl "<curl command>" [flags]

Parse a curl command into a pulse command, YAML collection step, or run it directly.

FLAGS:
      --yaml                    Output as pulse.yaml collection snippet
      --run                     Execute the parsed request immediately via pulse`)
		return true

	case "import-postman", "from-postman":
		fmt.Println(`Usage: pulse import-postman <collection.json> [flags]

Convert a Postman v2.0/v2.1 JSON collection into clean secret-free pulse.yaml.

FLAGS:
  -o, --output <file>           Output YAML file (default: stdout)
      --env-file <env.json>     Optional Postman environment JSON`)
		return true

	case "import-har", "from-har":
		fmt.Println(`Usage: pulse import-har <network.har> [flags]

Convert a browser DevTools HAR capture into clean secret-free pulse.yaml.

FLAGS:
  -o, --output <file>           Output YAML file (default: stdout)
      --include-static          Keep static assets (JS/CSS/images)`)
		return true

	case "mcp":
		fmt.Println(`Usage:
  pulse mcp [--allow-env] [--all-tools]               Start stdio MCP server
  pulse mcp status                                    Check configured AI clients
  pulse mcp install <client|all>                      Register Pulse MCP in AI client config
  pulse mcp uninstall <client|all>                    Remove Pulse MCP from AI client config
  pulse mcp config [client]                           Print JSON/TOML config snippet

CLIENTS: antigravity, codex, claude, cursor, vscode, windsurf, opencode, all
FLAGS:
      --allow-env               Allow {{VAR}} interpolation from host os.Environ() (default: project .env only)
      --all-tools               Also expose pulse_history & pulse_load in tools/list (default: 6 core tools)`)
		return true

	case "hook", "hooks":
		fmt.Println(`Usage: pulse hook <status|install|uninstall|check> [claude|cursor|all]

Intercept accidental agent curl calls and redirect them to pulse.`)
		return true

	case "completion", "completions":
		fmt.Println(`Usage: pulse completion <zsh|bash|fish>

Generate shell completion script to stdout.`)
		return true

	case "history":
		fmt.Println(`Usage: pulse history [-n 15] [--json]

List recent cached HTTP requests with ref handles.`)
		return true

	case "cache":
		fmt.Println(`Usage: pulse cache <dir|clear|clear-history|reset-stats>

Manage Pulse's local response cache and token savings counters.`)
		return true

	case "stats":
		fmt.Println(`Usage: pulse stats [--json]

Display cumulative token savings across CLI, MCP, and TUI.`)
		return true

	case "update", "upgrade":
		fmt.Println(`Usage: pulse update [--check] [--force] [--json]

Verify SHA-256 checksum and atomically self-update pulse from GitHub Releases.
Set PULSE_NO_UPDATE_CHECK=1 or DO_NOT_TRACK=1 to disable interactive update reminders.`)
		return true
	}
	return false
}

func requestHelpExamples(cmd string) string {
	switch cmd {
	case "post":
		return `  pulse post https://api.example.com/users -j '{"name":"Ada","role":"admin"}'
  pulse post https://api.example.com/upload -F file=@report.pdf -F note="Q4"
  pulse post https://api.example.com/token --data-urlencode grant_type=client_credentials`
	case "put":
		return `  pulse put https://api.example.com/users/42 -j '{"name":"Ada","active":true}'
  pulse put https://api.example.com/files/archive.tar.gz -T archive.tar.gz`
	case "patch":
		return `  pulse patch https://api.example.com/users/42 -j '{"status":"active"}'
  pulse patch https://api.example.com/orders/7 -H "Authorization: Bearer {{API_TOKEN}}" -j '{"qty":2}'`
	case "delete":
		return `  pulse delete https://api.example.com/users/42 -H "Authorization: Bearer {{API_TOKEN}}"
  pulse delete https://api.example.com/sessions/cur --status-only`
	case "head":
		return `  pulse head https://example.com
  pulse head --no-redirect https://example.com/old-path
  pulse -I https://api.example.com/health`
	case "options":
		return `  pulse options https://api.example.com/v1/items -H "Origin: https://app.example.com" --headers all`
	case "req":
		return `  pulse req -X POST https://api.example.com/users -j '{"name":"Ada"}'
  pulse req -sSL https://api.example.com/items --pick '.items[0:5].{id,name}'`
	default:
		return `  pulse get https://api.example.com/users --pick '.items[0:5].{id,name}'
  pulse get --no-redirect -v https://example.com
  pulse get --meta https://example.com`
	}
}
