# Changelog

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
