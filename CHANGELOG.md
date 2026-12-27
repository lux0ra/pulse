# Changelog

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
