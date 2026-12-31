# Changelog

## v1.6.0 — 2026-12-31

Full SPA extraction, native Brotli/Zstd decompression, deep `curl` debugging parity, and security hardening (11.08 MB static binary, 4.12 ms startup, −98.0% tokens vs `curl -sS`).

### SPA & Modern Web Scraping
- **Embedded SPA hydration extraction (`--spa` / `--extract [auto|next|nuxt|ld+json|schema|state|json]`, CLI & MCP):** extracts JSON payloads from Next.js Pages (`__NEXT_DATA__`), Next.js App Router RSC (`self.__next_f.push`), Nuxt 2/3 (`__NUXT_DATA__`, `window.__NUXT__`), Remix (`window.__remixContext` incl. `JSON.parse(...)`), SvelteKit (`data-sveltekit-fetched`), Redux/Apollo (`window.__INITIAL_STATE__`/`__PRELOADED_STATE__`/`__APOLLO_STATE__`), `application/ld+json`, and generic `application/json`, with pure-CSR framework/bundle/API diagnostics when no inline JSON exists. Composes directly with JSON `--pick`.
- **Links, forms & browser profile (`--links [--internal|--external]`, `--forms`, `--browser` / `--profile chrome`):** deduplicated `text | href` link tables, form actions/methods with hidden/CSRF field previews, and realistic Chrome headers for scraping.

### Native Compression & `curl` Debugging Parity
- **Pure-Go Brotli (`br`), Zstd (`zstd`) & `x-gzip` (`internal/http`):** default `Accept-Encoding: gzip, deflate, br, zstd` with `CGO_ENABLED=0` static builds and bounded Zstd decoder memory/window caps against decompression OOM attacks.
- **Expanded compact `-v` trace & `pulse cert` (`internal/http`, `internal/agent`, `cmd/pulse`):** `-v` now includes redacted request `Host`/headers, TLS version/ALPN/cipher/SANs/expiry countdown, and per-hop redirect details (`set-cookie`, `cache-control`); `pulse cert <host[:port]>` inspects TLS certificate chains in 5–8 compact lines.
- **Request replay, auth, streams & config (`cmd/pulse`, `internal/http`, `internal/shrink`):**
  - `pulse replay [@ref]` replays cached requests with header/body/URL override deduplication (and captures normal streaming POST/PUT/PATCH `ReqBody` in O(1) RAM).
  - RFC 7616 `--digest` auth (multi-challenge `WWW-Authenticate` + HTTPS→HTTP downgrade guard), `--oauth2-bearer`, `--location-trusted`, `--post301`/`--post302`/`--post303`, `--http2-prior-knowledge` (h2c), `--max-filesize`, `--limit-rate`, `-K`/`--config` (including attached `-Kfile`), `-H @file` (with Windows drive-letter paths), and `--if-modified`/`--etag @ref`.
  - Bounded live SSE/NDJSON streaming (`-N`/`--stream`, `--max-events`, `--wait`) with immediate `Peek(1)` fast-path so `<512B` live streams never stall.
  - Offline inspection helpers: `inspect --lines`, `--head`, `--tail` (O(1) bounded memory), `--cookies` (secret-safe `Set-Cookie` attribute table wrapped in `<untrusted-body>`), exact `--count` across JSON/HTML/XML/links/forms, kind-aware `--pick` for `-o`/`--raw-body`/`--pretty`, and `pulse help <cmd>` / per-method `--help` examples.

### Security & Hardening
- **MCP `pulse_spec` sandbox & bounded reads:** confined local spec paths to cwd via `validateMCPOutputPath` (blocking `.envrc`, `.npmrc`, `.pypirc`, `.netrc`, `.git-credentials`, `.docker`, `.kube`, `.pgpass`, etc.) and capped local spec reads at 16 MiB.
- **Hardened formatting & networking:** ANSI stripping across `FormatSetCookies`, `FormatCertReport`, and `DNSResult.FormatCompact`; IPv6 fixes for `--connect-to` and `InspectCert`; bounded multipart replay buffer + pipe cleanup; benign env value preservation in MCP `loadEnvCached`.

## v1.5.1 — 2026-12-31

Agent UX upgrades from real-world sessions (0 new dependencies, 10.49 MB binary, 3.88 ms startup).

### New Features & Fixes
- **Inline redirect chain in status line (`internal/agent`):** followed redirects are now surfaced directly in the default status header (e.g. `307 -> 200 OK (→ /license/)`), and included as `"redirects"` in `--json` without needing `-v` or a second request.
- **HTML CSS selector `--pick` (`internal/shrink/html_pick.go`, CLI & MCP):** supports comma-separated CSS selectors, combinators (` `, `>`, `+`, `~`), `#id`, `.class`, attribute matchers (`[k]`, `[k=v]`, `[k^=v]`, `[k$=v]`, `[k*=v]`, `[k~=v]`), and `@attr` / `::attr(name)` / `::text` extractors (e.g. `head link[rel=canonical], head meta[name=robots]`, `meta[property^=og:]`).
- **Streaming XML `--pick` (`internal/shrink/xml_pick.go`, CLI & MCP):** O(depth)-RAM XML/sitemap/RSS/Atom projection supporting `loc`, `//loc`, `url.loc`, `.url[0:10].loc`, multi-field tables (`url.{loc,lastmod}`), and attributes (`entry.link@href`).
- **HTML `<head>` SEO summary in `--dom` & new `--meta` mode (`internal/shrink/html.go`, CLI & MCP):** `--dom` now includes `canonical`, `robots`, `alternates` (`hreflang`), `og:`, and `twitter:` tags; `--meta` / `meta: true` streams only `<html lang>` + `<head>` (stopping at `<body>`) including JSON-LD `@type` extraction.
- **RE2 regex & alternation in `--grep` (`internal/shrink/shrink.go`, CLI & MCP):** `GrepStream` now supports case-insensitive Go RE2 regex out of the box (e.g. `canonical|hreflang|og:url`) with safe literal fallback on bare URLs / invalid syntax, plus `-E`/`--regex` and `-F`/`--fixed-strings`.
- **Subcommand `--help` / `-h` & CLI↔MCP flag parity (`cmd/pulse/help.go`):** every CLI subcommand (`pulse get --help`, `pulse inspect --help`, etc.) now prints focused usage with exit 0; added `--no-redirect`, `--no-redirects`, `--follow-redirects=true|false`, and `--headers-mode` aliases.
- **Cleaner `HEAD` output (`internal/agent`):** omits redundant `body: <empty>` line on `HEAD` requests.

## v1.5.0 — 2026-12-29

Major security, `curl` & Postman parity, token diet, TUI polish, and honest benchmark release (0 new dependencies, 10.26 MB static binary, 3.94 ms startup).

### Security & Storage Hardening
- **Closed MCP sandbox bypasses (`internal/mcp`):** validated `form` `@file`/`<file` uploads and `pulse_run` YAML paths strictly inside the workspace (`validateMCPOutputPath`), isolated `pulse_run` from host `os.Environ()` by default (`ProjectEnvOnly`), and wrapped `pulse_batch` output in `<untrusted-body:nonce>`.
- **Cross-process file locking (`internal/fsutil`):** unified atomic writes and OS advisory locking (`flock` / `LockFileEx`) across `store`, `snapshot`, `hook`, `mcp install`, and TUI YAML saving.
- **Redactor & cache upgrades (`internal/security`, `internal/store`):** fixed PEM private key chunk-boundary lookahead (up to 4 KB), preserved `{{var}}` placeholders in `RedactURL`, tightened sensitive-key exceptions (`SESSION_ID`/`AWS_ACCESS_KEY_ID`), wrapped `pulse inspect --pretty` in `<untrusted-body:nonce>`, and switched CLI schema dedup to 32-bit hashes with 15-min TTL (plus session-scoped dedup in MCP).
- **Safe read-only update notifications (`internal/update`, CLI & TUI):** checks GitHub Releases once per 24h in interactive TTYs / TUI only (strict semver validation against ANSI/terminal injection, symlink refusal, `0600` atomic cache, hard-coded local upgrade command, zero telemetry; skipped for MCP/scripts/CI and disabled via `PULSE_NO_UPDATE_CHECK=1` or `DO_NOT_TRACK=1`).

### Full `curl` & Protocol Parity
- **Drop-in `curl` flags (`cmd/pulse`, `internal/http`):** top-level curl flag routing (`pulse -v URL`, `pulse -X POST ...`, combined `-sSLf`), `--` separator, multi-`-d` concatenation, `--data-raw`, `--data-binary`, streaming `-d @file` and `-F` multipart (`;type=`, `;filename=`, `<file`), `-G`, `-T`, `-r`/`-C` resume, `-O`, `-w` (`%{http_code}`, `%{json}`, etc.), `-D`, `-i`, `-A`, `-e`, `-H "Header:"` suppression, `--connect-timeout`, `-m`, `--retry-delay`, `-x`/`--socks5`/`--socks5-hostname`/`-U`/`--noproxy`, `--connect-to`, wildcard `--resolve`, `--tlsv1.2`/`--tlsv1.3`/`--tls-max`, `-n`/`--netrc`/`--netrc-file`, unlimited `-o` streaming & `-o /dev/null` / `-o -`, Netscape `cookies.txt` (`-b`/`-c`) via `publicsuffix`, raw RFC 1951 `deflate`, and `from-curl` ANSI-C `$'...'` quoting.
- **Hardened `curl` hook (`internal/hook`):** fixed `-XPOST`/`-H"..."` bypasses, heredoc stripping, pipe/subshell detection, and Cursor `beforeShellExecution` `exit 0` JSON deny protocol.
- **WebSocket, GraphQL, Load, Pagination:** fixed WS write-deadline/fragmentation cap/proxy CONNECT/Basic Auth, GraphQL subscriptions/interfaces/unions/custom scalars, load-test proxy support, and unredacted `Link: rel="next"` pagination (`--cursor-param`).

### Token Efficiency, Collections & TUI
- **Token diet (`internal/shrink`, `internal/agent`, `internal/mcp`):** collapsed homogeneous dynamic-key JSON maps (`map[N]{...}`) in both schema and sample, inlined short scalar arrays, eliminated 4xx/5xx error triple-redundancy, fixed ID-keyed array diff & timing-only diff equality, upgraded OpenAI/Anthropic/Gemini SSE extraction and `--dom` (`<title>`, `__NEXT_DATA__`, semantic classes), compressed `--help-agent` (`448 → 306 tok`), and slimmed default MCP `tools/list` to 6 core tools (`1,640 → 1,008 tok`, `--all-tools` for all 8).
- **Postman-grade YAML collections (`internal/collection`, `internal/assert`):** added `depends_on` (cycle-checked with `--only`), shared `cookies: true` jar, `query`/`form`/`urlencoded`/`basic_auth`, dynamic vars (`{{$uuid}}`, `{{$timestamp}}`, `{{$isoTimestamp}}`, `{{$randomInt}}`), typed variable chaining + regex/`strict` extraction, and new assert operators (`status: [200, 201]`, `not_equals`, `not_contains`, `matches`, `max_length`, `gt`/`gte`/`lt`/`lte`).
- **TUI fixes (`internal/tui`):** eliminated idle 3.85 FPS CPU tick, fixed `--pick` on >64 KB responses, comment-preserving `yaml.Node` collection saving, system clipboard (`atotto/clipboard`) + OSC 52 fallback (`Ctrl+Y`), clickable sub-tabs in Tests, history replay with `ReqHeaders`/`ReqBody`, and non-blocking update notices.
- **Honest benchmarks (`bench/main.go`, `docs/BENCHMARKS.md`):** baseline switched to body-only `curl -sS`, added worst-case `{"ok":true}` health endpoint, dynamic JSON map, both cached & uncached RSS gates, localhost GET latency, and strictly JSON-only `curl | jq -c` totals.

## v1.4.0 — 2026-12-29

Full `curl` networking parity, offline `jq`-style array filtering, XML/CSV shrinking, and startup/streaming optimizations (0 new dependencies, 9.87 MB binary, 4.20 ms startup — faster than `curl`).

### New Features
- **`jq`-style array filtering in `--pick` (`internal/shrink/json.go`):** filter arrays by field values including nested paths and numeric/substring operators (`=`, `==`, `!=`, `>`, `>=`, `<`, `<=`, `~=`), e.g. `.data[type=sell,user.status=ingame,platinum<=50].{platinum,user.ingameName}`.
- **DNS control & `curl` networking flags (`internal/http/dns.go`):**
  - `--resolve host:port:ip` (repeatable, supports IPv6, preserves TLS SNI and `Host` header)
  - `--dns-server <ip[:port]>` (custom resolver via pure-Go `net.Resolver`)
  - `-4`/`--ipv4`, `-6`/`--ipv6`, `--http1.1`, `--max-redirs <N>`
  - `pulse dns <domain> [@1.1.1.1]` — compact 4–6 line DNS lookup (`A`, `AAAA`, `CNAME`, `MX`, `NS`, `TXT`)
  - Automatic `Accept-Encoding` sanitization (strips unsupported `br`/`zstd` tokens from DevTools-copied headers so servers send decodable `gzip`/`deflate`).
- **Script & pipe-friendly flags (`cmd/pulse/main.go`):**
  - `pulse -I <url>` / `--head` shorthand for `HEAD --headers all`
  - `--raw-body` / `--body-only` (in `get` and `inspect`) for clean raw stdout piping without headers or `<untrusted-body>` wrappers
  - `--status-only` to print only the numeric HTTP status code (`200`).
- **Streaming `XML` / `RSS` / `Sitemap` & `CSV` shrinkers (`internal/shrink/xml_csv.go`):** collapses large CSV/TSV files to row/col counts + aligned 4-row sample table and folds repeated XML sibling elements (`item[x50]`) via Go stdlib `encoding/csv` and `encoding/xml`.

### Performance Optimizations
- **Zero regex compilation at startup:** converted all 18 package-level `regexp.MustCompile` calls (`internal/security/patterns.go`, `collection`, `update`, `postman`) to lazy `sync.Once` + pre-encoded byte prefixes (0 regexes compiled until actually needed).
- **Zero per-chunk slice allocations in `RedactingWriter`:** reused internal scratch/output buffers across streaming writes.
- **MCP `.env` caching:** cached project `.env`/`.env.local` and host secret registration by mtime in `internal/mcp/server.go`.

## v1.3.1 — 2026-12-29

- **Offline file export & pretty-print in `pulse inspect`:** added `-o` / `--output <file>` and `--pretty` so `pulse inspect @last -o orders.json` and `pulse inspect @last --pick data -o data.json --pretty` export clean raw or picked JSON directly from the local cache without re-fetching, token truncation, or `<untrusted-body>` wrappers.
- **Live uncached API monitoring (`pulse watch <url> -n 5 -i 1s [--until '$.state=ready'] [--no-cache]`):** sends `Cache-Control: no-cache` on every poll, prints a compact summary on tick #1 and semantic JSON deltas on ticks #2..N; added Scenario #15 to `make bench` (10,638 → 402 tokens, −96.2% vs `curl`, −61.0% vs `curl | jq -c`).
- **MCP security hardening (`internal/mcp`):**
  - Sandboxed `output_file` in MCP `pulse_request` strictly inside the current working directory (blocking `..` traversal, symlink escapes, and sensitive dotfiles like `.env`, `.git`, `.ssh`, `.zshrc`).
  - Isolated MCP `{{VAR}}` interpolation by default to project `.env` files (`security.LoadProjectEnv`), preventing prompt-injected URLs from exfiltrating unrelated host `os.Environ()` secrets (opt-in via `pulse mcp --allow-env`), while still redacting all host env secrets in outputs.
- **Pattern-based secret auto-redaction (`internal/security/patterns.go`):** automatically masks high-confidence token formats (`ghp_`/`github_pat_`, `AKIA`/`ASIA`, `sk-proj-`/`sk-ant-`/`sk_live_`, `AIza`, `xox[baprs]-`, PEM private keys) across stdout and streaming cache writes even inside unknown response JSON keys.

## v1.3.0 — 2026-12-28

Zero new dependencies (+0.16 MB binary delta: 9.64 MB total, 4.3 ms startup, 11.4 MB RAM).

### AI Agent Ecosystem & Benchmarks
- **4 new MCP clients (`pulse mcp install` & TUI MCP tab):** added **Cursor** (`~/.cursor/mcp.json`), **VS Code Copilot** (`Code/User/mcp.json` with `"servers"` / `stdio`), **Windsurf** (`~/.codeium/windsurf/mcp_config.json`), and **OpenCode** (`~/.config/opencode/opencode.json` with `"mcp"` / `local`) — now 7 clients total.
- **Curl-to-Pulse agent hook (`pulse hook install claude|cursor|all`):** intercepts accidental API `curl` calls in Claude Code (`PreToolUse`) and Cursor (`beforeShellExecution`) and replies with an exact drop-in `pulse` equivalent, while automatically allowing `curl ... | sh` installers, `-o`/`-O` file downloads, `--version`, and `# pulse:allow-curl`.
- **Honest `curl | jq` benchmark (`bench/main.go`):** head-to-head comparison against best-case compact `curl | jq -c` across 5 real workflows (27,550 → 909 tokens, **96.7% saved**).
- **Animated README demo (`docs/assets/demo.gif`):** split-screen `curl` vs `pulse` + offline `--pick` + interactive pink/purple TUI preview embedded in `README.md` and `README.ru.md`.

### Collection & CI Tooling
- **OpenAPI → `pulse.yaml` generator (`pulse spec gen <spec> [-o pulse.yaml]`):** synthesizes example JSON request bodies from schema (`example`/`default`/`enum`/types, skipping `readOnly`), converts `{param}` to `{{param}}`, adds bearer `{{API_TOKEN}}` header when auth is declared, and sets 2xx `assert.status`.
- **Browser DevTools HAR importer (`pulse import-har <file.har> [-o pulse.yaml]`):** filters out static assets, `OPTIONS` preflights, analytics trackers, and noisy browser headers (`sec-*`, `user-agent`, etc.) and auto-masks cookies, Authorization headers, query keys, and sensitive JSON fields into `{{VAR}}` placeholders.
- **JUnit XML test reports (`pulse run --junit report.xml`):** standard `<testsuites>` XML output using Go stdlib `encoding/xml` for GitHub Actions / GitLab CI / Jenkins.
- **Shell completions (`pulse completion zsh|bash|fish`):** built-in completion scripts covering all subcommands, flags, and MCP/hook targets.

## v1.2.3 — 2026-12-28

- **Full mouse interactivity across the entire TUI (`internal/tui/mouse.go`):**
  - **History view:** clickable `Summary | Schema | Headers | Raw | Diff` sub-tabs, clickable history rows (single-click to inspect, double-click to open in `Send`), and pane-aware scroll wheel (left pane scrolls history list, right pane scrolls response).
  - **Send view:** left-click and right-click on HTTP method chip (cycle forward/backward), clickable URL/Send button, clickable Headers/Body drawer inputs and `--pick` filter input, clickable `Summary..Diff` sub-tabs.
  - **Tests view:** clickable collection header (cycle collections), clickable test steps (single-click to select, double-click to run), clickable empty-state buttons (`Create starter pulse.yaml` / `Re-scan folder`), and pane-aware scroll wheel.
  - **MCP view:** clickable client rows (single-click to select, double-click to connect), clickable `Install / Update`, `Disconnect`, and `Copy JSON` actions.
  - **Top bar, Footer & Overlays:** clickable token-savings badge, clickable footer shortcut hints (single source of truth), clickable items inside Command Palette (`Ctrl+K`) and environment chips inside Environments modal (`Ctrl+E`), scroll wheel inside overlays, and click-outside-to-close for modals.
- **Cross-platform `bench` fix:** split `extractPeakRSSMB` into `bench/rss_unix.go` and `bench/rss_windows.go` so `go vet ./...` passes cleanly on Windows.

## v1.2.2 — 2026-12-28

- **MCP `pulse_request` header resilience:** normalize header keys with accidental extra quotes or trailing colons (e.g. `"\"User-Agent\""` → `User-Agent`) and accept stringified JSON `headers`/`form` objects from LLM tool callers.
- **Improved `grep` on minified single-line HTML/JSON (`GrepStream`):** find **all** matches on a single minified line (not just the first) and render a ±80-char context window centered directly around each match, with Unicode case-folding offset safety.

## v1.2.1 — 2026-12-27

- **Fix Windows cache re-redaction (`store.ReRedactBody`):** close the source `.body` handle before `os.Rename(tmpPath, bodyPath)` so Windows does not reject the atomic replacement with `Access is denied`; guard POSIX `0600` mode check in `store_test.go` on Windows.

## v1.2.0 — 2026-12-27

Zero-dependency Postman migration, WebSocket client, and TUI authoring upgrades (+0.16 MB binary delta, 0 new external deps).

### New Features
- **Postman Collection & Environment importer (`pulse import-postman`):** converts Postman v2.0/v2.1 `*.postman_collection.json` (plus optional `--env-file <env.json>`) into clean `.pulse.yaml` collections, flattening folders, extracting `pm.response.to.have.status(...)` assertions, and auto-replacing raw secrets/tokens/keys with `{{VAR}}` placeholders.
- **RFC 6455 WebSocket client (`pulse ws <ws://|wss://url>`):** zero-dependency `ws://` / `wss://` client supporting custom headers, multiple `-m/--send` frames, `-n/--count` receive limit, `--wait` duration, automatic Ping→Pong handling, secret redaction, JSON frame collapsing, and `<untrusted-body:nonce>` isolation.
- **TUI authoring upgrades (`internal/tui`):**
  - `Ctrl+O` opens multiline JSON/text request bodies in `$VISUAL`/`$EDITOR` (`nano`/`vi`/`notepad`) via Bubble Tea `ExecProcess` and preserves the full multiline body when sending.
  - `Ctrl+S` saves the current Send-view request directly into the active `.pulse.yaml` collection (or creates `pulse.yaml`), auto-masking sensitive headers and URL credentials.
  - Press `e` on any step in the `Tests` view to load it directly into `Send` for interactive tweaking.

## v1.1.0 — 2026-12-27

Full security, correctness, reliability, CLI, MCP, and TUI hardening release following a complete 14.1k-LOC codebase audit (all 8 Critical, 23 High, 19 Medium, and 11 Low findings resolved).

### Security & Privacy
- **Fail-closed `install.sh`:** mandatory exact SHA-256 verification, `--proto '=https' --tlsv1.2`, version validation, symlink check, and `EXIT INT TERM HUP` cleanup.
- **Cross-origin credential protection:** strip all sensitive headers (`Authorization`, `Cookie`, `X-Api-Key`, etc.) on cross-origin HTTP redirects and HTTPS→HTTP downgrades; block cross-origin pagination links in `--paginate`.
- **Single-pass streaming redactor:** eliminated chunk-boundary suffix leaks on prefix-overlapping secrets and recursive marker re-redaction; added JSON-escaped/URL-encoded secret registration, `Bearer`/`Basic`/`Cookie` sub-token registration, empty-password URL userinfo (`https://sk_live_xxx:@host`) and `#fragment` redaction, `Location`/`Link` header redaction, and `.env` parser fixes (1 MB buffer, BOM, escapes, inline `#` comments, no false positives on `AUTH_URL`/`COOKIE_DOMAIN`/`SSH_AUTH_SOCK`).
- **Prompt-injection & terminal hardening:** 64-bit untrusted-body nonces with in-body `</untrusted-body:` neutralization; `StripANSI` now strips 8-bit C1 controls (`U+0080..009F`), 7-bit DCS/APC/PM/SOS, and Unicode format/Tag characters (`U+E0000..E007F`, `U+061C`); applied across status, headers, trace, diff, pagination, spec, and batch outputs.
- **Thread-safe atomic cache (`internal/store`):** added mutex + atomic `CreateTemp`/`Sync`/`Rename` writes, 48-bit ref IDs with strict allowlist and `meta.ID == resolvedID` validation, `O_EXCL` temp files, `0700` dir enforcement, stale `.tmp` cleanup, and `ReRedactBody` for secret-extracting collection steps.
- **Hardened `pulse update`:** bounded reads (no silent 64 MB truncation), semver comparison (no dev downgrades), HTTPS-only redirects, regular/non-symlink archive validation, `Sync()`, and Windows rename rollback.

### HTTP, Shrink Engine, Collections & Specs
- **Fixed `TruncateToTokens` hang:** replaced grow/shrink loop with O(log N) binary search and bounded `SafeUTF8Slice` (≤ 3 bytes) so non-UTF-8 continuation bytes can never spin.
- **HTTP engine:** final `--retry` attempt now returns the actual 429/502/503/504 response; errors on >4 MB retry body and mid-stream/disk errors (`-o`); mutex-guarded `httptrace`; custom `-H "Host: ..."` support; `deflate` + safe `gzip`; `CloseIdleConnections()` on cloned transports; Unix socket `HTTP_PROXY` bypass; redirect-aware atomic cookie jar.
- **Shrink / Diff / HTML / SSE / `--pick`:** `GrepStream` and SSE/NDJSON moved to `bufio.Reader` (handles >1 MB minified JSON lines); HTML5 omitted `</head>` fixed in `--dom` and unclosed `<title>`/`<a>` bounded; `Diff` detects array changes past index 25 and primitive type changes (`42` vs `"42"`); `--json` output stays strictly valid JSON when token-budgeted; `schemaNode` key cap prevents high-cardinality OOM; live binary size reported accurately.
- **Collections, Assert, Spec, GraphQL, Load, Curl:** fixed sensitive `extract.header` (`OnRawHeaders`) + post-extract cache scrubbing; exact `int64` and strict-type assertions (`exists` on `null`, `type: boolean`); host-scoped `snapshot.KeyFromRequest`; OpenAPI YAML unquoted `200:` responses, Swagger 2.0 `in: body`, path-level params, RFC 6901 `$ref`, `allOf`/`oneOf`/`anyOf`; deeper GraphQL `ofType` + `INPUT_OBJECT`/`ENUM` + `errors`; `curl.ParseTokens` & URL redaction.

### CLI, MCP & TUI
- **CLI (`cmd/pulse`):** added `--flag=value` support; removed implicit stdin auto-read on POST/PUT/PATCH (explicit `-d @-`); fixed `--diff` flag order, `--paginate --fail`, `--diff` FD leak, `from-curl` multi-arg quoting & literal `--run` bodies, `cmdBatch` worker semaphore (16) & `--json` exit/redaction, `cmdRun --json` array output, and strict flag validation.
- **MCP (`internal/mcp`):** JSON-RPC 2.0 compliance (`id: null`, optional `arguments`, `-32600` validation), 32 MiB `bufio.Reader`, `nil`-store guards in `pulse_diff`/`pulse_history`, `pulse_load` caps, `.env` + semaphore in `pulse_batch`; `InstallClient` handles `null` JSON, commented/quoted Codex TOML sections, and preserves dotfiles symlinks.
- **TUI (`internal/tui`):** fixed nil-pointer crash on request error in `sendRequestCmd`; responsive layouts down to `40x15`; exact mouse hitboxes & modal click blocking; focus restore after `Ctrl+K`/`Ctrl+E`; MCP `"y"` shortcut fix; async request sequence/cancellation; race-free OSC 52 clipboard copy; scrollable History/Tests/Palette lists; comma-safe header parsing; cached per-tick stats/env preview.

## v1.0.6 — 2026-12-27

- **Token efficiency on small responses:**
  - Omit redundant `schema:` line (and `sample:` label) on small complete JSON responses (≤ 700 B with no folded arrays or omitted keys) where `sample` already contains 100% of fields and values.
  - Tighten default signal header whitelist: drop noisy `access-control-expose-headers`, `etag`, and redundant `x-ratelimit-*` headers while keeping `x-ratelimit-remaining`, `access-control-allow-origin`, `location`, `retry-after`, `www-authenticate`, `allow`, `link`, `set-cookie`, and cap any single signal header value to 80 chars (`--headers=all` still shows everything).

## v1.0.5 — 2026-12-27

- **Fix TUI scroll corruption on HTML pages with invisible Unicode (e.g. `apple.com`):** `security.StripANSI` now strips soft hyphens (`U+00AD`), zero-width spaces (`U+200B..200F`), bidi overrides, and `\r`, and normalizes NBSP/non-breaking hyphens; TUI viewport also keeps a 2-column safety margin and resets scroll position on new responses.

## v1.0.4 — 2026-12-27

- **Fix TUI AltScreen scroll/duplication bug:** hard-wrap viewport content to viewport width, strictly clamp rendered frame height and line widths to terminal dimensions, and filter `Summary` tab headers to signal-only (while keeping all headers on the `Headers` tab).

## v1.0.3 — 2026-12-27

- **Built-in self-updater (`pulse update` / `pulse upgrade`):** checks GitHub Releases, verifies SHA-256 against `checksums.txt`, and atomically replaces the binary on macOS, Linux, and Windows (supports `--check` and `--force`).

## v1.0.2 — 2026-12-27

- **Nested `--pick` projections:** `{...}` field projections now support nested dot/index paths such as `.[0:3].{id,name,company.name}` and `.{id,address.geo.lat,tags[0]}` in both CLI and MCP.

## v1.0.1 — 2026-12-27

- **MCP parity upgrades (`pulse_request` & `pulse_inspect`):** exposed `trace` (proto, IP, TLS cert, redirect chain, timings), `headers_mode` (`signal|all|none`), `output_file` (streaming download to file), `form` (multipart fields & `@file` uploads), `follow_redirects`, `retries`, and `insecure` directly in the MCP tool schemas while keeping `tools/list` compact.

## v1.0.0 — 2026-12-27

Initial stable release of **Pulse** — a token-efficient API testing CLI, built-in stdio MCP server, and Bubble Tea TUI in a single static Go binary.

### Highlights
- **Token-saving streaming engine (`internal/shrink`):** streaming JSON schema inference + enum detection + array folding, base64/data-URI/JWT collapsing, smart stack-trace folding, tabular `--pick`, schema deduplication (`schema: unchanged`), HTML→Markdown & parser-ready `--dom` skeleton (`[xN]` sibling folding), SSE/NDJSON coalescing, semantic JSON `--diff`, signal-only headers (including `access-control-*` and `etag`), and priority-ordered `--max-tokens`.
- **Full HTTP `curl` parity (`internal/http`, `internal/curl`):** HTTP/1.1 & HTTP/2, `stdin` pipes (`-d @-`), `-o` streaming downloads, `-F` multipart file uploads, `--data-urlencode`, `-u` Basic Auth, `-q` query params, `-b`/`-c` cookie jar, `--retry` exponential backoff + `Retry-After`, mTLS (`--cert`/`--key`/`--cacert`), `--proxy`, `--unix-socket`, `-v`/`--trace` wire/TLS/redirect diagnostics, `--paginate`, `pulse from-curl`, and `pulse inspect --as-curl`.
- **API Testing & Workflows:** YAML collections (`pulse run`), environments, `.env` loading, secret-safe chaining (`extract`), declarative assertions, `--snapshot` schema drift checks, `pulse batch`, `pulse spec` (OpenAPI 3.x / Swagger 2.0), `pulse gql` (GraphQL + compact introspection), and `pulse load`.
- **Built-in MCP Server (`pulse mcp`):** zero-dependency stdio JSON-RPC 2.0 server exposing 8 tools + native installer for **Antigravity**, **Codex** (comment-preserving TOML), and **Claude Code**.
- **Interactive TUI (`pulse`):** lazy-loaded Bubble Tea + Lip Gloss pink/purple studio with 4 views (`Send`, `Tests`, `History`, `MCP`), mouse support, timing waterfall, JSON syntax highlighting, OSC 52 clipboard copy, `Ctrl+K` command palette, `Ctrl+E` environments overlay, and cumulative token-savings stats (`pulse stats [reset]`, `pulse history clear`).
- **Security:** streaming secret redaction across chunk boundaries, `0600` disk cache (no SQLite/CGO), ANSI stripping, and per-call random nonce untrusted-body delimiters.
- **Cross-platform builds & CI:** macOS, Linux, and Windows (`amd64` & `arm64`), GoReleaser, `install.sh`, and automated size/startup/RSS/token benchmark gates.
