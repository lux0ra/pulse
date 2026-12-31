# Benchmarks & Methodology

Pulse ships with a reproducible benchmark harness in [bench/main.go](../bench/main.go) that runs automatically in GitHub Actions CI on both `ubuntu-latest` and `macos-latest` with enforced gates (`-enforce`).

```bash
make bench
```

---

## 1. What `make bench` Measures

1. **Binary size** — builds both `./pulse` (full CLI + MCP + TUI) and `./pulse-lite` (`-tags no_tui`) with `CGO_ENABLED=0 -trimpath -ldflags="-s -w"`, verifying size `≤ 15 MB` and printing exact TUI cost.
2. **Warm startup & localhost HTTP latency** — median of 25 runs of `pulse --version` vs `curl --version` (gate: `≤ 20 ms`), plus end-to-end localhost `GET /health` latency (`pulse get --no-cache` vs `curl -sS`).
3. **Peak RSS memory (cached & uncached)** — measured via OS `rusage.Maxrss` (`syscall.Rusage`):
   - Regular JSON request (`--no-cache` AND default disk cache, gate: `≤ 20 MB`)
   - **64 MB streaming JSON response** (`--no-cache` AND default disk cache, gate: `≤ 35 MB`, proving O(1) memory streaming via `encoding/json.Decoder` + `io.TeeReader`).
4. **Token efficiency (`curl -sS` body-only vs `pulse` CLI vs `pulse mcp`)** — runs 17 real-world scenarios (including an honest worst-case 11-byte `{"ok":true}` health endpoint) against a deterministic local `httptest.Server`, spawning both `./pulse` and a live `./pulse mcp` stdio JSON-RPC server subprocess.
5. **JSON-only `curl | jq -c` comparison** — apples-to-apples JSON scenarios using compact `jq -c` (HTML is never mixed into the `jq` total).

---

## 2. Reference Results (`darwin/arm64`, Go 1.27, v1.6.0)

### Footprint & Speed

| Metric | Pulse | `curl` (macOS system) | Target |
|---|---:|---:|---:|
| Binary Size | **11.08 MB** (`no_tui`: 9.63 MB) | 650 KB *(+ OS shared libs)* | ≤ 15 MB |
| Startup (`--version`, median 25 runs) | **4.12 ms** | 4.40 ms | ≤ 20 ms |
| End-to-End Localhost GET (median 25 runs) | **4.22 ms** | 4.85 ms | info |
| Peak RSS (regular JSON, `--no-cache`) | **11.83 MB** | ~8–12 MB on HTTPS | ≤ 20 MB |
| Peak RSS (regular JSON, default disk cache) | **12.31 MB** | — | ≤ 20 MB |
| Peak RSS (64 MB streaming JSON, `--no-cache`) | **18.92 MB** | — | ≤ 35 MB |
| Peak RSS (64 MB streaming JSON, default cache) | **18.67 MB** | — | ≤ 35 MB |

### Token Comparison Across 17 Scenarios (`curl -sS` body-only vs `pulse`)

| Scenario | `curl -sS` tok | `pulse` CLI | `pulse` MCP | CLI Saved | MCP Saved |
|---|---:|---:|---:|---:|---:|
| 0. Tiny health JSON (`{"ok":true}`, worst-case) | 4 | **49** | **49** | **−1125.0%** | **−1125.0%** |
| 1. REST list (100 objects, ~35 KB JSON) | 8,725 | **303** | **303** | **96.5%** | **96.5%** |
| 2. Repeat `GET /list` (schema dedup) | 8,725 | **259** | **259** | **97.0%** | **97.0%** |
| 3. Dynamic-key JSON map (50 IDs, ~18 KB) | 2,486 | **188** | **188** | **92.4%** | **92.4%** |
| 4. Offline `--pick` 10 rows (table format) | 8,725 | **138** | **138** | **98.4%** | **98.4%** |
| 5. JSON with 40 KB base64 blob + JWT | 13,989 | **123** | **123** | **99.1%** | **99.1%** |
| 6. 500 JSON error + 40-frame stack trace | 916 | **195** | **194** | **78.7%** | **78.8%** |
| 7. HTML 500 error page (~20 KB) | 6,137 | **70** | **70** | **98.9%** | **98.9%** |
| 8. HTML docs page (~35 KB) | 6,571 | **89** | **89** | **98.6%** | **98.6%** |
| 9. HTML catalog scraping (`--dom`, 48 cards) | 12,830 | **239** | **238** | **98.1%** | **98.1%** |
| 10. SSE LLM stream (22 chunks) | 635 | **98** | **98** | **84.6%** | **84.6%** |
| 11. Iterative bugfix (`--diff @last`) | 1,147 | **108** | **107** | **90.6%** | **90.7%** |
| 12. Multi-endpoint check (4 URLs batch) | 27,762 | **187** | **194** | **99.3%** | **99.3%** |
| 13. Auto-pagination (3 pages) | 2,455 | **279** | **278** | **88.6%** | **88.7%** |
| 14. OpenAPI 3.0 spec discovery (30 routes) | 6,598 | **167** | **167** | **97.5%** | **97.5%** |
| 15. 5-step API test suite (all pass) | 30,542 | **8** | **8** | **100.0%** | **100.0%** |
| 16. Realtime API monitoring (5× live, `Cache-Control: no-cache`) | 9,637 | **425** | **545** | **95.6%** | **94.3%** |
| **TOTAL (17 scenarios, vs `curl -sS`)** | **147,884** | **2,925** | **3,048** | **98.0%** | **97.9%** |

*Reference: against `curl -sS -i` (including response headers), the total curl baseline is **153,085 tokens** (CLI saved **98.1%**, MCP saved **98.0%**).*

### Honest Comparison: `curl | jq -c` vs `pulse` (JSON-only)

| JSON Scenario | `curl \| jq -c` | `pulse` | Saved vs `jq -c` | Why |
|---|---:|---:|---:|---|
| Unknown REST list (discover + sample) | 208 *(3 calls)* | **303** *(1 call)* | −45.7% | 1 req + schema + local cache vs 3 probe calls |
| Pick 10 rows `{id,name,status}` | 173 | **138** | **20.2%** | Offline 0 ms + table format (no repeated keys/braces) |
| Dynamic-key JSON map (50 IDs) | 256 | **188** | **26.6%** | Collapses homogeneous map into `map[50]{...}` |
| JSON with 40 KB base64 + JWT | 13,989 | **123** | **99.1%** | `jq -c` dumps raw base64 & JWT; Pulse folds + redacts |
| OpenAPI filter (`orders` routes) | 316 | **167** | **47.2%** | Compact route+schema map vs raw OpenAPI JSON |
| Realtime monitoring (5× live, `no-cache`) | 1,037 | **425** | **59.0%** | 5 live polls + exact per-tick diff (5× raw `--no-cache` = 1,086 tok) |
| **TOTAL (JSON-only `curl \| jq -c` vs `pulse`)** | **15,979** | **1,344** | **91.6%** | |

*Non-JSON (HTML — `jq` N/A): 48-card catalog `curl -sS` = **12,830 tok** → `pulse --dom` = **239 tok** (**98.1%** saved).*

### CLI vs MCP Session Overhead & Break-Even

- **CLI (`pulse --help-agent`):** **407 tokens** one-time cheatsheet (`--help-agent=full`: 600 tokens); optimal for 1–2 ad-hoc shell calls.
- **MCP (`tools/list`, default 6 core tools):** **1,285 tokens** loaded once per session (`--all-tools`, 8 tools: 1,424 tokens); optimal for multi-step sessions because it eliminates process spawn overhead, keeps HTTP/2 + TLS connections pooled, and avoids shell quoting errors.
- **Break-even vs bare `curl -sS`:** **1 call** on a typical 100-item JSON API (saves ~8,422 tok/call, immediately paying off the 1,285-token MCP schema); on tiny `{"ok":true}` endpoints, bare `curl -sS` is cheaper unless caching or secret redaction is needed.

---

## 3. Real `--dom` Output Example (Scenario #9)

On a 38.2 KB HTML catalog page with 48 product cards, inline CSS, hydration JS, and SVG icons (`curl -sS` = **12,830 tokens**), `pulse get --dom` returns **239 tokens (−98.1%)** while preserving 100% of CSS/XPath selector structure and `<title>`:

```text
200 OK · 0ms · 38.2KB · text/html
<untrusted-body:216c>
dom:
  title "Store Catalog"
  header.site-header
    a.logo [href="/"] "Shop"
    form.search [action="/search" method="get"]
      input [name="q" type="search" placeholder="Search..."]
  main#catalog
    h1.page-title "Catalog"
    ul.products
      li.product-card[x48] [data-sku="SKU-001" data-category="tech"]
        div.card-inner
          a.product-link [href="/p/1"] "Wireless Headset Model 1"
          span.price "$80.99"
          span.rating [data-stars="4.8"] "4.8 ★"
          img.thumb [src="/img/1.webp"]
    nav.pagination
      a.next [href="/catalog?page=2"] "Next Page"
</untrusted-body:216c>
```
