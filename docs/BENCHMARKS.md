# Benchmarks & Methodology

Pulse ships with a reproducible benchmark harness in [bench/main.go](../bench/main.go) that runs automatically in GitHub Actions CI on both `ubuntu-latest` and `macos-latest` with enforced gates (`-enforce`).

```bash
make bench
```

---

## 1. What `make bench` Measures

1. **Binary size** — builds both `./pulse` (full CLI + MCP + TUI) and `./pulse-lite` (`-tags no_tui`) with `CGO_ENABLED=0 -trimpath -ldflags="-s -w"`, verifying size `≤ 15 MB` and printing exact TUI cost.
2. **Warm startup latency** — median of 25 runs of `pulse --version` vs `curl --version` (gate: `≤ 20 ms`).
3. **Peak RSS memory** — measured via OS `rusage.Maxrss` (`syscall.Rusage`):
   - Regular JSON request (`≤ 20 MB`)
   - **64 MB streaming JSON response** (`≤ 35 MB`, proving O(1) memory streaming via `encoding/json.Decoder` + `io.TeeReader`).
4. **Token efficiency (`curl` vs `pulse` CLI vs `pulse mcp`)** — runs 14 real-world API scenarios against a deterministic local `httptest.Server`, spawning both the compiled `./pulse` CLI and a live `./pulse mcp` stdio JSON-RPC server subprocess.

---

## 2. Reference Results (`darwin/arm64`, Go 1.27, v1.4.0)

### Footprint & Speed

| Metric | Pulse | `curl` (macOS system) | Target |
|---|---:|---:|---:|
| Binary Size | **9.87 MB** (`no_tui`: 8.43 MB) | 650 KB *(+ OS shared libs)* | ≤ 15 MB |
| Startup (median, 25 runs) | **4.20 ms** | 4.66 ms | ≤ 20 ms |
| Peak RSS (regular JSON) | **11.19 MB** | ~8–12 MB on HTTPS | ≤ 20 MB |
| Peak RSS (64 MB streaming JSON) | **18.33 MB** | — | ≤ 35 MB |

### Token Comparison Across 14 Scenarios (`curl` vs `pulse`)

| Scenario | `curl` tok | `pulse` CLI | `pulse` MCP | CLI Saved | MCP Saved |
|---|---:|---:|---:|---:|---:|
| 1. REST list (100 objects, ~35 KB JSON) | 8,904 | **303** | **303** | **96.6%** | **96.6%** |
| 2. Repeat `GET /list` (schema dedup) | 8,904 | **258** | **257** | **97.1%** | **97.1%** |
| 3. Offline `--pick` 10 rows (table format) | 8,904 | **138** | **138** | **98.5%** | **98.5%** |
| 4. JSON with 40 KB base64 blob + JWT | 14,139 | **123** | **123** | **99.1%** | **99.1%** |
| 5. 500 JSON error + 40-frame stack trace | 1,100 | **206** | **206** | **81.3%** | **81.3%** |
| 6. HTML 500 error page (~20 KB) | 6,324 | **70** | **70** | **98.9%** | **98.9%** |
| 7. HTML docs page (~35 KB) | 6,752 | **89** | **89** | **98.7%** | **98.7%** |
| 8. HTML catalog scraping (`--dom`, 48 cards, bare `curl -s`) | 12,830 | **231** | **231** | **98.2%** | **98.2%** |
| 9. SSE LLM stream (22 chunks) | 812 | **98** | **98** | **87.9%** | **87.9%** |
| 10. Iterative bugfix (`--diff @last`) | 1,326 | **111** | **110** | **91.6%** | **91.7%** |
| 11. Multi-endpoint check (4 URLs batch) | 28,365 | **187** | **151** | **99.3%** | **99.5%** |
| 12. Auto-pagination (3 pages) | 2,991 | **279** | **278** | **90.7%** | **90.7%** |
| 13. OpenAPI 3.0 spec discovery (30 routes) | 6,598 | **167** | **167** | **97.5%** | **97.5%** |
| 14. 5-step API test suite (all pass) | 31,293 | **8** | **8** | **100.0%** | **100.0%** |
| 15. Realtime API monitoring (5× live, `Cache-Control: no-cache`) | 10,638 | **402** | **524** | **96.2%** | **95.1%** |
| **TOTAL (15 scenarios)** | **149,880** | **2,670** | **2,753** | **98.2%** | **98.2%** |

### Honest Comparison: `curl | jq -c` vs `pulse`

| Scenario | `curl \| jq -c` | `pulse` | Saved vs `jq` | Why |
|---|---:|---:|---:|---|
| Unknown REST list (discover + sample) | 242 *(3 calls)* | **258** *(1 call)* | −6.6% | 1 req + schema + local cache vs 3 probe calls |
| Pick 10 rows `{id,name,status}` | 173 | **138** | **20.2%** | Offline 0 ms + table format (no repeated keys/braces) |
| JSON with 40 KB base64 + JWT | 13,989 | **115** | **99.2%** | `jq` dumps raw base64 & JWT; Pulse folds + redacts |
| HTML catalog scraping (48 cards) | 12,830 | **231** | **98.2%** | `jq` cannot parse HTML; Pulse `--dom` extracts structure |
| OpenAPI filter (`orders` routes) | 316 | **167** | **47.2%** | Compact route+schema map vs raw OpenAPI JSON |
| Realtime monitoring (5× live, `no-cache`) | 1,037 | **404** | **61.0%** | 5 live polls + exact per-tick diff (5× raw `--no-cache` = 1,086 tok) |
| **TOTAL (`curl \| jq` vs `pulse`)** | **28,587** | **1,313** | **95.4%** | |

### CLI vs MCP Session Overhead

- **CLI (`pulse --help-agent`):** **448 tokens** one-time cheatsheet; optimal for 1–2 ad-hoc shell calls.
- **MCP (`tools/list` for 8 tools):** **1,640 tokens** loaded once per session; optimal for multi-step sessions (5+ requests) because it eliminates process spawn overhead, keeps HTTP/2 + TLS connections pooled, and avoids shell quoting errors.

---

## 3. Real `--dom` Output Example (Scenario #8)

On a 38.2 KB HTML catalog page with 48 product cards, inline CSS, hydration JS, and SVG icons (`curl -s` = **12,830 tokens**), `pulse get --dom` returns **222 tokens (−98.3%)** while preserving 100% of CSS/XPath selector structure:

```text
200 OK · 0ms · 38.2KB · text/html
<untrusted-body:216c>
dom:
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
