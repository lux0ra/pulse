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

## 2. Reference Results (`darwin/arm64`, Go 1.27, v1.0.0)

### Footprint & Speed

| Metric | Pulse | `curl` (macOS system) | Target |
|---|---:|---:|---:|
| Binary Size | **8.85 MB** (`no_tui`: 7.54 MB) | 650 KB *(+ OS shared libs)* | ≤ 15 MB |
| Startup (median, 25 runs) | **4.95 ms** | 4.99 ms | ≤ 20 ms |
| Peak RSS (regular JSON) | **10.84 MB** | ~8–12 MB on HTTPS | ≤ 20 MB |
| Peak RSS (64 MB streaming JSON) | **18.03 MB** | — | ≤ 35 MB |

### Token Comparison Across 14 Scenarios

| Scenario | `curl` tok | `pulse` CLI | `pulse` MCP | CLI Saved | MCP Saved |
|---|---:|---:|---:|---:|---:|
| 1. REST list (100 objects, ~35 KB JSON) | 8,904 | **294** | **294** | **96.7%** | **96.7%** |
| 2. Repeat `GET /list` (schema dedup) | 8,904 | **249** | **248** | **97.2%** | **97.2%** |
| 3. Offline `--pick` 10 rows (table format) | 8,904 | **130** | **130** | **98.5%** | **98.5%** |
| 4. JSON with 40 KB base64 blob + JWT | 14,139 | **114** | **114** | **99.2%** | **99.2%** |
| 5. 500 JSON error + 40-frame stack trace | 1,100 | **235** | **235** | **78.6%** | **78.6%** |
| 6. HTML 500 error page (~20 KB) | 6,324 | **62** | **62** | **99.0%** | **99.0%** |
| 7. HTML docs page (~35 KB) | 6,752 | **81** | **81** | **98.8%** | **98.8%** |
| 8. HTML catalog scraping (`--dom`, 48 cards, bare `curl -s`) | 12,830 | **222** | **222** | **98.3%** | **98.3%** |
| 9. SSE LLM stream (22 chunks) | 812 | **90** | **90** | **88.9%** | **88.9%** |
| 10. Iterative bugfix (`--diff @last`) | 1,326 | **85** | **85** | **93.6%** | **93.6%** |
| 11. Multi-endpoint check (4 URLs batch) | 28,365 | **180** | **143** | **99.4%** | **99.5%** |
| 12. Auto-pagination (3 pages) | 2,991 | **252** | **251** | **91.6%** | **91.6%** |
| 13. OpenAPI 3.0 spec discovery (30 routes) | 6,598 | **149** | **149** | **97.7%** | **97.7%** |
| 14. 5-step API test suite (all pass) | 31,293 | **8** | **7** | **100.0%** | **100.0%** |
| **TOTAL** | **139,242** | **2,151** | **2,111** | **98.5%** | **98.5%** |

### CLI vs MCP Session Overhead

- **CLI (`pulse --help-agent`):** **409 tokens** one-time cheatsheet; optimal for 1–2 ad-hoc shell calls.
- **MCP (`tools/list` for 8 tools):** **1,448 tokens** loaded once per session; optimal for multi-step sessions (5+ requests) because it eliminates process spawn overhead, keeps HTTP/2 + TLS connections pooled, and avoids shell quoting errors.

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
