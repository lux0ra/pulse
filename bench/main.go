package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lux0ra/pulse/internal/shrink"
)

const (
	maxBinaryMB     = 15.0
	maxRegularRSSMB = 20.0
	maxStreamRSSMB  = 35.0
	maxStartupMs    = 20.0
	streamPayloadMB = 64
)

func main() {
	pulseBin := flag.String("pulse", "./pulse", "path to pulse binary")
	liteBin := flag.String("lite", "./pulse-lite", "path to optional pulse-lite binary")
	enforce := flag.Bool("enforce", false, "exit non-zero if any budget target is exceeded")
	flag.Parse()

	absPulse, err := filepath.Abs(*pulseBin)
	if err != nil {
		fatalf("resolve pulse binary: %v", err)
	}
	if _, err := os.Stat(absPulse); err != nil {
		fatalf("pulse binary not found at %s (build it first)", absPulse)
	}

	tmpDir, err := os.MkdirTemp("", "pulse-bench-*")
	if err != nil {
		fatalf("temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	cliCache := filepath.Join(tmpDir, "cli-cache")
	mcpCache := filepath.Join(tmpDir, "mcp-cache")

	srv := startFixtureServer()
	defer srv.Close()

	cliEnv := append(os.Environ(), "PULSE_CACHE_DIR="+cliCache)
	mcpEnv := append(os.Environ(), "PULSE_CACHE_DIR="+mcpCache)
	var failures []string

	fmt.Printf("# Pulse Benchmark Report (%s/%s)\n\n", runtime.GOOS, runtime.GOARCH)

	// 1. Binary size
	info, _ := os.Stat(absPulse)
	sizeMB := float64(info.Size()) / (1024 * 1024)
	liteNote := ""
	if linfo, err := os.Stat(*liteBin); err == nil {
		liteMB := float64(linfo.Size()) / (1024 * 1024)
		liteNote = fmt.Sprintf(" (`no_tui`: %.2f MB, TUI cost: +%.2f MB)", liteMB, sizeMB-liteMB)
	}
	sizeStatus := passFail(sizeMB <= maxBinaryMB)
	if sizeMB > maxBinaryMB {
		failures = append(failures, fmt.Sprintf("binary size %.2f MB > %.0f MB", sizeMB, maxBinaryMB))
	}

	// 2. Startup latency (warm median of 25 runs)
	_, _ = runCmd(absPulse, []string{"--version"}, cliEnv)
	pulseStartMs := medianDurationMs(25, func() {
		_, _ = runCmd(absPulse, []string{"--version"}, cliEnv)
	})
	curlStartMs := medianDurationMs(25, func() {
		_, _ = runCmd("curl", []string{"--version"}, cliEnv)
	})
	startStatus := passFail(pulseStartMs <= maxStartupMs)
	if pulseStartMs > maxStartupMs {
		failures = append(failures, fmt.Sprintf("startup %.2f ms > %.0f ms", pulseStartMs, maxStartupMs))
	}

	// 3. Memory (Max RSS) — regular request & large streaming response
	_, regRSSMB, err := runCmdRSS(absPulse, []string{"get", "--no-cache", srv.URL + "/list"}, cliEnv)
	if err != nil {
		fatalf("regular request failed: %v", err)
	}
	regStatus := passFail(regRSSMB <= maxRegularRSSMB)
	if regRSSMB > maxRegularRSSMB {
		failures = append(failures, fmt.Sprintf("regular RSS %.2f MB > %.0f MB", regRSSMB, maxRegularRSSMB))
	}

	_, streamRSSMB, err := runCmdRSS(absPulse, []string{"get", "--no-cache", srv.URL + "/stream-large"}, cliEnv)
	if err != nil {
		fatalf("streaming request failed: %v", err)
	}
	streamStatus := passFail(streamRSSMB <= maxStreamRSSMB)
	if streamRSSMB > maxStreamRSSMB {
		failures = append(failures, fmt.Sprintf("streaming %dMB RSS %.2f MB > %.0f MB", streamPayloadMB, streamRSSMB, maxStreamRSSMB))
	}

	fmt.Println("## 1. Lightweight Targets")
	fmt.Println()
	fmt.Println("| Metric | Measured | Target | Status |")
	fmt.Println("|---|---:|---:|:---:|")
	fmt.Printf("| Binary Size | **%.2f MB**%s | ≤ %.0f MB | %s |\n", sizeMB, liteNote, maxBinaryMB, sizeStatus)
	fmt.Printf("| Startup (median, 25 runs) | **%.2f ms** (curl: %.2f ms) | ≤ %.0f ms | %s |\n", pulseStartMs, curlStartMs, maxStartupMs, startStatus)
	fmt.Printf("| Peak RSS (regular JSON req) | **%.2f MB** | ≤ %.0f MB | %s |\n", regRSSMB, maxRegularRSSMB, regStatus)
	fmt.Printf("| Peak RSS (%d MB streaming JSON) | **%.2f MB** | ≤ %.0f MB | %s |\n", streamPayloadMB, streamRSSMB, maxStreamRSSMB, streamStatus)
	fmt.Println()

	// 4. Token efficiency: curl vs Pulse CLI vs Pulse MCP (real stdio JSON-RPC server!)
	suiteFile := filepath.Join(tmpDir, "bench.pulse.yaml")
	writeBenchSuite(suiteFile, srv.URL)

	mcpClient, err := startMCPSubprocess(absPulse, mcpEnv)
	if err != nil {
		fatalf("start mcp subprocess: %v", err)
	}
	defer mcpClient.Close()

	// Measure MCP tools/list discovery overhead once for transparency.
	toolsListRaw, err := mcpClient.RawCall("tools/list", nil)
	if err != nil {
		fatalf("mcp tools/list failed: %v", err)
	}
	helpAgentOut, _ := runCmd(absPulse, []string{"--help-agent"}, cliEnv)

	type scenario struct {
		name     string
		setup    func()
		curlArgs [][]string
		cliArgs  []string
		mcpTool  string
		mcpArgs  map[string]any
	}

	scenarios := []scenario{
		{
			name:     "1. REST list (100 objects, ~35KB JSON)",
			curlArgs: [][]string{{"-sS", "-i", srv.URL + "/list"}},
			cliArgs:  []string{"get", srv.URL + "/list"},
			mcpTool:  "pulse_request",
			mcpArgs:  map[string]any{"method": "GET", "url": srv.URL + "/list"},
		},
		{
			name:     "2. Repeat GET /list (schema dedup!)",
			curlArgs: [][]string{{"-sS", "-i", srv.URL + "/list"}},
			cliArgs:  []string{"get", srv.URL + "/list"},
			mcpTool:  "pulse_request",
			mcpArgs:  map[string]any{"method": "GET", "url": srv.URL + "/list"},
		},
		{
			name:     "3. Offline --pick 10 rows (table format)",
			curlArgs: [][]string{{"-sS", "-i", srv.URL + "/list"}},
			cliArgs:  []string{"inspect", "@last", "--pick", ".items[0:10].{id,name,status}"},
			mcpTool:  "pulse_inspect",
			mcpArgs:  map[string]any{"ref": "@last", "pick": ".items[0:10].{id,name,status}"},
		},
		{
			name:     "4. JSON with 40KB base64 blob + JWT",
			curlArgs: [][]string{{"-sS", "-i", srv.URL + "/blob"}},
			cliArgs:  []string{"get", srv.URL + "/blob"},
			mcpTool:  "pulse_request",
			mcpArgs:  map[string]any{"method": "GET", "url": srv.URL + "/blob"},
		},
		{
			name:     "5. 500 JSON error + 40-frame stack trace",
			curlArgs: [][]string{{"-sS", "-i", srv.URL + "/err-stack"}},
			cliArgs:  []string{"get", srv.URL + "/err-stack"},
			mcpTool:  "pulse_request",
			mcpArgs:  map[string]any{"method": "GET", "url": srv.URL + "/err-stack"},
		},
		{
			name:     "6. HTML 500 error page (~20KB)",
			curlArgs: [][]string{{"-sS", "-i", srv.URL + "/html-500"}},
			cliArgs:  []string{"get", srv.URL + "/html-500"},
			mcpTool:  "pulse_request",
			mcpArgs:  map[string]any{"method": "GET", "url": srv.URL + "/html-500"},
		},
		{
			name:     "7. HTML docs page (~35KB)",
			curlArgs: [][]string{{"-sS", "-i", srv.URL + "/html-docs"}},
			cliArgs:  []string{"get", srv.URL + "/html-docs"},
			mcpTool:  "pulse_request",
			mcpArgs:  map[string]any{"method": "GET", "url": srv.URL + "/html-docs"},
		},
		{
			name:     "8. HTML catalog scraping (--dom, 48 cards, bare curl -s)",
			curlArgs: [][]string{{"-sS", srv.URL + "/html-catalog"}},
			cliArgs:  []string{"get", "--dom", srv.URL + "/html-catalog"},
			mcpTool:  "pulse_request",
			mcpArgs:  map[string]any{"method": "GET", "url": srv.URL + "/html-catalog", "dom": true},
		},
		{
			name:     "9. SSE LLM stream (22 chunks)",
			curlArgs: [][]string{{"-sS", "-i", srv.URL + "/sse"}},
			cliArgs:  []string{"get", srv.URL + "/sse"},
			mcpTool:  "pulse_request",
			mcpArgs:  map[string]any{"method": "GET", "url": srv.URL + "/sse"},
		},
		{
			name: "10. Iterative bugfix (--diff @last)",
			setup: func() {
				_, _ = runCmd(absPulse, []string{"get", srv.URL + "/diff-v1"}, cliEnv)
				_, _ = mcpClient.CallTool("pulse_request", map[string]any{"method": "GET", "url": srv.URL + "/diff-v1"})
			},
			curlArgs: [][]string{{"-sS", "-i", srv.URL + "/diff-v2"}},
			cliArgs:  []string{"get", "--diff", "@last", srv.URL + "/diff-v2"},
			mcpTool:  "pulse_request",
			mcpArgs:  map[string]any{"method": "GET", "url": srv.URL + "/diff-v2", "diff_ref": "@last"},
		},
		{
			name: "11. Multi-endpoint check (4 URLs batch)",
			curlArgs: [][]string{
				{"-sS", "-i", srv.URL + "/list"},
				{"-sS", "-i", srv.URL + "/blob"},
				{"-sS", "-i", srv.URL + "/diff-v1"},
				{"-sS", "-i", srv.URL + "/html-docs"},
			},
			cliArgs: []string{"batch", "GET", srv.URL + "/list", "GET", srv.URL + "/blob", "GET", srv.URL + "/diff-v1", "GET", srv.URL + "/html-docs"},
			mcpTool: "pulse_batch",
			mcpArgs: map[string]any{
				"requests": []map[string]string{
					{"method": "GET", "url": srv.URL + "/list"},
					{"method": "GET", "url": srv.URL + "/blob"},
					{"method": "GET", "url": srv.URL + "/diff-v1"},
					{"method": "GET", "url": srv.URL + "/html-docs"},
				},
			},
		},
		{
			name: "12. Auto-pagination (3 pages)",
			curlArgs: [][]string{
				{"-sS", "-i", srv.URL + "/pages"},
				{"-sS", "-i", srv.URL + "/pages?cursor=p2"},
				{"-sS", "-i", srv.URL + "/pages?cursor=p3"},
			},
			cliArgs: []string{"get", "--paginate", "--max-pages", "5", srv.URL + "/pages"},
			mcpTool: "pulse_request",
			mcpArgs: map[string]any{"method": "GET", "url": srv.URL + "/pages", "paginate": true, "max_pages": 5},
		},
		{
			name:     "13. OpenAPI 3.0 spec discovery (30 routes)",
			curlArgs: [][]string{{"-sS", srv.URL + "/openapi.json"}},
			cliArgs:  []string{"spec", srv.URL + "/openapi.json", "--grep", "orders"},
			mcpTool:  "pulse_spec",
			mcpArgs:  map[string]any{"source": srv.URL + "/openapi.json", "grep": "orders"},
		},
		{
			name: "14. 5-step API test suite (all pass)",
			curlArgs: [][]string{
				{"-sS", "-i", srv.URL + "/list"},
				{"-sS", "-i", srv.URL + "/diff-v1"},
				{"-sS", "-i", srv.URL + "/diff-v2"},
				{"-sS", "-i", srv.URL + "/blob"},
				{"-sS", "-i", srv.URL + "/list"},
			},
			cliArgs: []string{"run", suiteFile},
			mcpTool: "pulse_run",
			mcpArgs: map[string]any{"file": suiteFile},
		},
		{
			name: "15. Realtime API monitoring (5× live, Cache-Control: no-cache)",
			curlArgs: [][]string{
				{"-sS", "-i", "-H", "Cache-Control: no-cache", srv.URL + "/realtime"},
				{"-sS", "-i", "-H", "Cache-Control: no-cache", srv.URL + "/realtime"},
				{"-sS", "-i", "-H", "Cache-Control: no-cache", srv.URL + "/realtime"},
				{"-sS", "-i", "-H", "Cache-Control: no-cache", srv.URL + "/realtime"},
				{"-sS", "-i", "-H", "Cache-Control: no-cache", srv.URL + "/realtime"},
			},
			cliArgs: []string{"watch", srv.URL + "/realtime", "-n", "5", "-i", "0ms", "--no-cache"},
		},
	}

	fmt.Println("## 2. Token Efficiency: `curl -i` vs `pulse` CLI vs `pulse mcp`")
	fmt.Println()
	fmt.Println("| Scenario | `curl` tok | `pulse` CLI | `pulse` MCP | CLI Saved | MCP Saved |")
	fmt.Println("|---|---:|---:|---:|---:|---:|")

	var totalCurl, totalCLI, totalMCP int
	for _, sc := range scenarios {
		if sc.setup != nil {
			sc.setup()
		}
		var curlOut strings.Builder
		for _, ca := range sc.curlArgs {
			out, err := runCmd("curl", ca, cliEnv)
			if err != nil {
				fatalf("curl failed on %s: %v", sc.name, err)
			}
			curlOut.WriteString(out)
		}
		cliOut, err := runCmd(absPulse, sc.cliArgs, cliEnv)
		if err != nil {
			fatalf("pulse CLI failed on %s: %v\n%s", sc.name, err, cliOut)
		}
		var mcpOut string
		if sc.mcpTool != "" {
			mcpOut, err = mcpClient.CallTool(sc.mcpTool, sc.mcpArgs)
			if err != nil {
				fatalf("pulse MCP failed on %s: %v", sc.name, err)
			}
		} else {
			// Scenario 15 MCP: 5 live Cache-Control: no-cache polls (1st summary + 4 live semantic diffs)
			var mb strings.Builder
			for p := 0; p < 5; p++ {
				mArgs := map[string]any{
					"method":  "GET",
					"url":     srv.URL + "/realtime",
					"headers": map[string]string{"Cache-Control": "no-cache"},
				}
				if p > 0 {
					mArgs["diff_ref"] = "@last"
				}
				out, callErr := mcpClient.CallTool("pulse_request", mArgs)
				if callErr != nil {
					fatalf("pulse MCP realtime poll %d failed: %v", p+1, callErr)
				}
				mb.WriteString(out)
				mb.WriteByte('\n')
			}
			mcpOut = mb.String()
		}

		ct := shrink.EstimateTokens(curlOut.String())
		pt := shrink.EstimateTokens(cliOut)
		mt := shrink.EstimateTokens(mcpOut)
		totalCurl += ct
		totalCLI += pt
		totalMCP += mt

		cliSaved := (1.0 - float64(pt)/float64(ct)) * 100
		mcpSaved := (1.0 - float64(mt)/float64(ct)) * 100
		fmt.Printf("| %s | %d | **%d** | **%d** | **%.1f%%** | **%.1f%%** |\n",
			sc.name, ct, pt, mt, cliSaved, mcpSaved)
	}

	totCLISaved := (1.0 - float64(totalCLI)/float64(totalCurl)) * 100
	totMCPSaved := (1.0 - float64(totalMCP)/float64(totalCurl)) * 100
	fmt.Printf("| **TOTAL (%d scenarios)** | **%d** | **%d** | **%d** | **%.1f%%** | **%.1f%%** |\n",
		len(scenarios), totalCurl, totalCLI, totalMCP, totCLISaved, totMCPSaved)
	fmt.Println()

	fmt.Println("## 3. Honest Comparison: `curl | jq` vs `pulse`")
	fmt.Println()
	fmt.Println("| Scenario | `curl \\| jq` (compact `-c`) | `pulse` | Saved vs `jq` | Why |")
	fmt.Println("|---|---:|---:|---:|---|")

	type jqCase struct {
		name  string
		jqTok int
		pTok  int
		why   string
	}
	var jqCases []jqCase

	// Case A: Unknown REST list — discover schema + 2 sample rows
	// Realistic curl|jq requires probing keys + first item + slice (2-3 requests); pulse does it in 1 call + caches.
	listRaw, _ := runCmd("curl", []string{"-sS", srv.URL + "/list"}, cliEnv)
	var listObj map[string]any
	_ = json.Unmarshal([]byte(listRaw), &listObj)
	var jqDiscover strings.Builder
	topKeys := sortedMapKeys(listObj)
	kb, _ := json.Marshal(topKeys)
	jqDiscover.Write(kb)
	jqDiscover.WriteByte('\n')
	if items, ok := listObj["items"].([]any); ok && len(items) >= 2 {
		if m0, ok := items[0].(map[string]any); ok {
			ik, _ := json.Marshal(sortedMapKeys(m0))
			jqDiscover.Write(ik)
			jqDiscover.WriteByte('\n')
		}
		s2, _ := json.MarshalIndent(items[:2], "", "  ")
		jqDiscover.Write(s2)
	}
	pulseListOut, _ := runCmd(absPulse, []string{"get", srv.URL + "/list"}, cliEnv)
	jqCases = append(jqCases, jqCase{
		name:  "Unknown REST list (discover + sample)",
		jqTok: shrink.EstimateTokens(jqDiscover.String()),
		pTok:  shrink.EstimateTokens(pulseListOut),
		why:   "1 req + schema + local cache vs 3 probe calls",
	})

	// Case B: Known schema — pick 10 rows {id, name, status} (even vs best-case `jq -c`!)
	var jqPickRows []map[string]any
	if items, ok := listObj["items"].([]any); ok {
		for i := 0; i < 10 && i < len(items); i++ {
			if m, ok := items[i].(map[string]any); ok {
				jqPickRows = append(jqPickRows, map[string]any{
					"id":     m["id"],
					"name":   m["name"],
					"status": m["status"],
				})
			}
		}
	}
	jqPickBytes, _ := json.Marshal(jqPickRows) // best-case minified `jq -c`
	pulsePickOut, _ := runCmd(absPulse, []string{"inspect", "@last", "--pick", ".items[0:10].{id,name,status}"}, cliEnv)
	jqCases = append(jqCases, jqCase{
		name:  "Pick 10 rows `{id,name,status}`",
		jqTok: shrink.EstimateTokens(string(jqPickBytes)),
		pTok:  shrink.EstimateTokens(pulsePickOut),
		why:   "Offline 0ms + table format (no repeated keys/braces)",
	})

	// Case C: JSON with 40KB base64 blob + JWT
	blobRaw, _ := runCmd("curl", []string{"-sS", srv.URL + "/blob"}, cliEnv)
	pulseBlobOut, _ := runCmd(absPulse, []string{"get", srv.URL + "/blob"}, cliEnv)
	jqCases = append(jqCases, jqCase{
		name:  "JSON with 40KB base64 + JWT",
		jqTok: shrink.EstimateTokens(blobRaw),
		pTok:  shrink.EstimateTokens(pulseBlobOut),
		why:   "`jq` dumps raw base64 & JWT; Pulse folds + redacts",
	})

	// Case D: HTML catalog scraping (--dom)
	htmlRaw, _ := runCmd("curl", []string{"-sS", srv.URL + "/html-catalog"}, cliEnv)
	pulseDOMOut, _ := runCmd(absPulse, []string{"get", "--dom", srv.URL + "/html-catalog"}, cliEnv)
	jqCases = append(jqCases, jqCase{
		name:  "HTML catalog scraping (48 cards)",
		jqTok: shrink.EstimateTokens(htmlRaw),
		pTok:  shrink.EstimateTokens(pulseDOMOut),
		why:   "`jq` cannot parse HTML; Pulse `--dom` extracts structure",
	})

	// Case E: OpenAPI 3.0 search for "orders"
	oaRaw, _ := runCmd("curl", []string{"-sS", srv.URL + "/openapi.json"}, cliEnv)
	var oaDoc map[string]any
	_ = json.Unmarshal([]byte(oaRaw), &oaDoc)
	oaFiltered := make(map[string]any)
	if paths, ok := oaDoc["paths"].(map[string]any); ok {
		for k, v := range paths {
			if strings.Contains(strings.ToLower(k), "orders") {
				oaFiltered[k] = v
			}
		}
	}
	jqOABytes, _ := json.Marshal(oaFiltered)
	pulseSpecOut, _ := runCmd(absPulse, []string{"spec", srv.URL + "/openapi.json", "--grep", "orders"}, cliEnv)
	jqCases = append(jqCases, jqCase{
		name:  "OpenAPI filter (`orders` routes)",
		jqTok: shrink.EstimateTokens(string(jqOABytes)),
		pTok:  shrink.EstimateTokens(pulseSpecOut),
		why:   "Compact route+schema map vs raw OpenAPI JSON",
	})

	// Case F: Realtime API monitoring (5 live uncached polls with Cache-Control: no-cache)
	var jqRT strings.Builder
	var pulseNoCacheRT strings.Builder
	for p := 0; p < 5; p++ {
		rtRaw, _ := runCmd("curl", []string{"-sS", "-H", "Cache-Control: no-cache", srv.URL + "/realtime"}, cliEnv)
		var rtObj map[string]any
		_ = json.Unmarshal([]byte(rtRaw), &rtObj)
		// Even with compact jq picking only top metrics + first 5 workers per live tick:
		var workersSubset []any
		if ws, ok := rtObj["workers"].([]any); ok {
			if len(ws) > 5 {
				workersSubset = ws[:5]
			} else {
				workersSubset = ws
			}
		}
		jb, _ := json.Marshal(map[string]any{
			"tick":        rtObj["tick"],
			"queue_depth": rtObj["queue_depth"],
			"p99_ms":      rtObj["p99_ms"],
			"workers":     workersSubset,
		})
		jqRT.Write(jb)
		jqRT.WriteByte('\n')

		pOut, _ := runCmd(absPulse, []string{"get", "--no-cache", "-H", "Cache-Control: no-cache", srv.URL + "/realtime"}, cliEnv)
		pulseNoCacheRT.WriteString(pOut)
		pulseNoCacheRT.WriteByte('\n')
	}
	pulseWatchRT, _ := runCmd(absPulse, []string{"watch", srv.URL + "/realtime", "-n", "5", "-i", "0ms", "--no-cache"}, cliEnv)
	jqCases = append(jqCases, jqCase{
		name:  "Realtime monitoring (5× live, `no-cache`)",
		jqTok: shrink.EstimateTokens(jqRT.String()),
		pTok:  shrink.EstimateTokens(pulseWatchRT),
		why:   fmt.Sprintf("5 live polls + exact per-tick diff (5× raw `--no-cache` = %d tok)", shrink.EstimateTokens(pulseNoCacheRT.String())),
	})

	var sumJQ, sumJP int
	for _, c := range jqCases {
		sumJQ += c.jqTok
		sumJP += c.pTok
		saved := (1.0 - float64(c.pTok)/float64(c.jqTok)) * 100
		fmt.Printf("| %s | %d | **%d** | **%.1f%%** | %s |\n", c.name, c.jqTok, c.pTok, saved, c.why)
	}
	totJQSaved := (1.0 - float64(sumJP)/float64(sumJQ)) * 100
	fmt.Printf("| **TOTAL (`curl \\| jq` vs `pulse`)** | **%d** | **%d** | **%.1f%%** | |\n", sumJQ, sumJP, totJQSaved)
	fmt.Println()

	fmt.Println("## 4. One-Time Session Discovery Overhead (CLI vs MCP)")
	fmt.Println()
	fmt.Printf("- `pulse --help-agent` (CLI cheatsheet): **%d tokens**\n", shrink.EstimateTokens(helpAgentOut))
	fmt.Printf("- `pulse mcp` (`tools/list` schema for 8 tools): **%d tokens** (loaded once per session, zero bash/shell-quoting retries)\n", shrink.EstimateTokens(toolsListRaw))

	if totCLISaved < 85.0 || totMCPSaved < 85.0 {
		failures = append(failures, fmt.Sprintf("total token savings below 85%% (cli=%.1f%% mcp=%.1f%%)", totCLISaved, totMCPSaved))
	}

	if *enforce && len(failures) > 0 {
		fmt.Fprintln(os.Stderr, "\nBENCHMARK GATE FAILED:")
		for _, f := range failures {
			fmt.Fprintln(os.Stderr, "  -", f)
		}
		os.Exit(1)
	}
}

// --- Real stdio MCP client for benchmarking `./pulse mcp` ---

type mcpClient struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Scanner
	nextID int
}

func startMCPSubprocess(pulseBin string, env []string) (*mcpClient, error) {
	cmd := exec.Command(pulseBin, "mcp")
	cmd.Env = env
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	c := &mcpClient{cmd: cmd, stdin: stdin, reader: sc, nextID: 1}
	if _, err := c.RawCall("initialize", map[string]any{}); err != nil {
		_ = c.Close()
		return nil, err
	}
	_, _ = io.WriteString(c.stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	return c, nil
}

func (c *mcpClient) RawCall(method string, params any) (string, error) {
	id := c.nextID
	c.nextID++
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	b, _ := json.Marshal(req)
	if _, err := c.stdin.Write(append(b, '\n')); err != nil {
		return "", err
	}
	if !c.reader.Scan() {
		return "", fmt.Errorf("mcp stdout closed: %v", c.reader.Err())
	}
	return c.reader.Text(), nil
}

func (c *mcpClient) CallTool(name string, args map[string]any) (string, error) {
	raw, err := c.RawCall("tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	var resp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		return "", err
	}
	if resp.Error != nil {
		return "", fmt.Errorf("rpc error: %s", resp.Error.Message)
	}
	if len(resp.Result.Content) == 0 {
		return "", nil
	}
	return resp.Result.Content[0].Text, nil
}

func (c *mcpClient) Close() error {
	_ = c.stdin.Close()
	return c.cmd.Wait()
}

// --- Deterministic HTTP fixture server ---

func startFixtureServer() *httptest.Server {
	var rtTick atomic.Int64
	addNoisyHeaders := func(w http.ResponseWriter) {
		w.Header().Set("Server", "cloudflare")
		w.Header().Set("Cf-Ray", "8a9b7c6d5e4f3a2b-FRA")
		w.Header().Set("X-Amz-Request-Id", "REQ-9988776655443322")
		w.Header().Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains; preload")
		w.Header().Set("Report-To", `{"group":"cf-nel","max_age":604800,"endpoints":[{"url":"https://a.nel.cloudflare.com/report/v4"}]}`)
		w.Header().Set("Nel", `{"success_fraction":0,"report_to":"cf-nel","max_age":604800}`)
		w.Header().Set("Vary", "Accept-Encoding, Origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Ratelimit-Remaining", "59")
	}

	statuses := []string{"active", "paused", "active", "active"}
	listItems := make([]map[string]any, 100)
	for i := 0; i < 100; i++ {
		listItems[i] = map[string]any{
			"id":          1000 + i,
			"name":        fmt.Sprintf("Project Alpha %d", i),
			"slug":        fmt.Sprintf("project-alpha-%d", i),
			"status":      statuses[i%len(statuses)],
			"region":      "eu-central-1",
			"owner_email": fmt.Sprintf("owner%d@acme.example", i),
			"created_at":  "2026-12-01T10:20:30Z",
			"description": "Production API deployment with automated canary rollouts and multi-region failover.",
		}
	}
	listBody, _ := json.Marshal(map[string]any{
		"total":       100,
		"next_cursor": "cur_page_2",
		"items":       listItems,
	})

	blobBody, _ := json.Marshal(map[string]any{
		"id":           "usr_99",
		"email":        "ada@pulse.dev",
		"session_jwt":  "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + strings.Repeat("eyJzdWIiOiIxMjM0NTY3ODkwIn0", 6) + ".SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c",
		"avatar_png":   "data:image/png;base64," + strings.Repeat("iVBORw0KGgoAAAANSUhEUgAA", 1600),
		"audit_bundle": strings.Repeat("QWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXo=", 400),
	})

	var stackLines []string
	stackLines = append(stackLines, "Error: connection pool exhausted on shard-03")
	stackLines = append(stackLines, "    at fetchOrder (/app/src/orders/repo.ts:84:15)")
	for i := 0; i < 36; i++ {
		stackLines = append(stackLines, fmt.Sprintf("    at Layer.handle (/app/node_modules/express/lib/router/layer.js:%d:5)", 90+i))
	}
	stackLines = append(stackLines, "    at handleCheckout (/app/src/orders/handler.ts:42:9)")
	errStackBody, _ := json.Marshal(map[string]any{
		"error":   "INTERNAL_ERROR",
		"message": "connection pool exhausted on shard-03",
		"stack":   strings.Join(stackLines, "\n"),
	})

	html500 := "<!doctype html><html><head><title>500 Internal Server Error</title><style>" +
		strings.Repeat(".err-box{margin:0;padding:12px;color:#333;font-family:sans-serif}", 220) +
		"</style><script>" + strings.Repeat("window.__telemetry=window.__telemetry||[];", 120) + "</script></head>" +
		"<body><nav>Home | Docs | Status | Login</nav><main><h1>500 Internal Server Error</h1><p>Database connection pool exhausted on shard-03.</p></main>" +
		"<footer>Cloud Corp 2026</footer></body></html>"

	htmlDocs := "<!doctype html><html><head><title>Pulse API Docs</title><style>" +
		strings.Repeat(".doc{line-height:1.5;font-size:14px}", 400) +
		"</style><script>" + strings.Repeat("console.log('hydration');", 250) + "</script></head>" +
		"<body><nav>Home | Quickstart | API | Pricing | Blog</nav><main><h1>Authentication</h1>" +
		"<p>Pass your bearer token in the Authorization header.</p><h2>Rate Limits</h2>" +
		"<p>Standard tier allows 60 requests per minute per workspace.</p></main><footer>Copyright 2026</footer></body></html>"

	var catBuf strings.Builder
	catBuf.WriteString("<!doctype html><html><head><title>Store Catalog</title><style>" +
		strings.Repeat(".product-card{display:flex;border:1px solid #eee;padding:12px}", 260) +
		"</style><script>" + strings.Repeat("window.__hydrate=window.__hydrate||[];", 160) + "</script></head><body>")
	catBuf.WriteString(`<header class="site-header"><a class="logo" href="/">Shop</a><form class="search" action="/search" method="get"><input name="q" type="search" placeholder="Search..."></form></header>`)
	catBuf.WriteString(`<main id="catalog"><h1 class="page-title">Catalog</h1><ul class="products">`)
	for i := 1; i <= 48; i++ {
		fmt.Fprintf(&catBuf, `<li class="product-card" data-sku="SKU-%03d" data-category="tech"><div class="card-inner"><a class="product-link" href="/p/%d">Wireless Headset Model %d</a><span class="price">$%d.99</span><span class="rating" data-stars="4.8">4.8 ★</span><img class="thumb" src="/img/%d.webp"><svg viewBox="0 0 24 24"><path d="M12 2L15 8L22 9L17 14L18 21L12 18L6 21L7 14L2 9L9 8Z"/></svg></div></li>`, i, i, i, 79+i, i)
	}
	catBuf.WriteString(`</ul><nav class="pagination"><a class="next" href="/catalog?page=2">Next Page</a></nav></main></body></html>`)
	htmlCatalog := catBuf.String()

	// Build a realistic 30-endpoint OpenAPI 3.0 spec (~35KB JSON)
	paths := make(map[string]any)
	resources := []string{"users", "orders", "invoices", "products", "webhooks", "tokens", "projects", "teams", "events", "audit"}
	for _, res := range resources {
		paths["/v1/"+res] = map[string]any{
			"get": map[string]any{
				"summary":     "List " + res,
				"description": "Returns paginated " + res + " with filtering, sorting, and cursor pagination across workspaces.",
				"parameters": []map[string]any{
					{"name": "limit", "in": "query", "schema": map[string]any{"type": "integer"}},
					{"name": "cursor", "in": "query", "schema": map[string]any{"type": "string"}},
				},
				"responses": map[string]any{"200": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Item"}}}}},
			},
			"post": map[string]any{
				"summary":     "Create " + res,
				"description": "Creates a new resource in " + res + " with idempotency key support.",
				"requestBody": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Item"}}}},
				"responses":   map[string]any{"201": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Item"}}}}},
			},
		}
		paths["/v1/"+res+"/{id}"] = map[string]any{
			"get": map[string]any{
				"summary":     "Get " + res + " by ID",
				"description": "Fetches full detail record for a single " + res + " entity.",
				"parameters":  []map[string]any{{"name": "id", "in": "path", "required": true, "schema": map[string]any{"type": "string"}}},
				"responses":   map[string]any{"200": map[string]any{"content": map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Item"}}}}},
			},
		}
	}
	openAPIBody, _ := json.MarshalIndent(map[string]any{
		"openapi": "3.0.3",
		"info":    map[string]any{"title": "Acme Platform API", "version": "2.4.0"},
		"servers": []map[string]any{{"url": "https://api.acme.example"}},
		"components": map[string]any{
			"schemas": map[string]any{
				"Item": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":         map[string]any{"type": "string"},
						"status":     map[string]any{"type": "string"},
						"amount":     map[string]any{"type": "number"},
						"created_at": map[string]any{"type": "string"},
					},
				},
			},
		},
		"paths": paths,
	}, "", "  ")

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addNoisyHeaders(w)
		switch r.URL.Path {
		case "/list":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(listBody)
		case "/blob":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(blobBody)
		case "/err-stack":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write(errStackBody)
		case "/html-500":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(html500))
		case "/html-docs":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(htmlDocs))
		case "/html-catalog":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(htmlCatalog))
		case "/sse":
			w.Header().Set("Content-Type", "text/event-stream")
			words := strings.Fields("Pulse streams Server-Sent Events and coalesces LLM token deltas into a single compact summary saving over ninety percent of agent context tokens without losing meaning")
			for i, word := range words {
				sep := " "
				if i == 0 {
					sep = ""
				}
				fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", sep+word)
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		case "/diff-v1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user":  map[string]any{"id": 42, "name": "Ada", "role": "viewer", "verified": false},
				"items": listItems[:12],
			})
		case "/diff-v2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user":  map[string]any{"id": 42, "name": "Ada", "role": "admin", "verified": true},
				"items": listItems[:13],
			})
		case "/pages":
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("cursor") {
			case "":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": listItems[0:10], "next_cursor": "p2"})
			case "p2":
				_ = json.NewEncoder(w).Encode(map[string]any{"items": listItems[10:20], "next_cursor": "p3"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"items": listItems[20:28]})
			}
		case "/openapi.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(openAPIBody)
		case "/realtime":
			t := rtTick.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			workers := make([]map[string]any, 50)
			for i := 0; i < 50; i++ {
				state := "running"
				prog := 40 + (i % 50)
				if i == 0 {
					prog = int((t*20)%100) + 1
					if prog >= 80 {
						state = "finishing"
					}
				}
				workers[i] = map[string]any{
					"id":          fmt.Sprintf("worker-%02d", i+1),
					"region":      "eu-central-1",
					"state":       state,
					"progress":    prog,
					"rps":         120 + (i % 30),
					"mem_mb":      256 + (i % 64),
					"last_commit": "ffd8d20",
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tick":        t,
				"queue_depth": 50 - int(t%10)*4,
				"p99_ms":      32 + int(t%7)*3,
				"healthy":     true,
				"workers":     workers,
			})
		case "/stream-large":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total":100000,"items":[`))
			chunk := []byte(`{"id":1,"name":"streaming-item","status":"ok","payload":"0123456789abcdef0123456789abcdef0123456789abcdef"}`)
			target := streamPayloadMB * 1024 * 1024
			written := 0
			for written < target {
				if written > 0 {
					_, _ = w.Write([]byte(","))
				}
				n, _ := w.Write(chunk)
				written += n + 1
			}
			_, _ = w.Write([]byte(`]}`))
		}
	}))
}

func writeBenchSuite(path, baseURL string) {
	y := fmt.Sprintf(`name: Bench Suite
base_url: %s
requests:
  - name: list
    method: GET
    url: /list
    assert:
      status: 200
      json:
        - path: $.total
          equals: 100
  - name: v1
    method: GET
    url: /diff-v1
    assert:
      status: 200
  - name: v2
    method: GET
    url: /diff-v2
    assert:
      status: 200
      json:
        - path: $.user.role
          equals: admin
  - name: blob
    method: GET
    url: /blob
    assert:
      status: 200
  - name: list-again
    method: GET
    url: /list
    assert:
      status: 200
`, baseURL)
	_ = os.WriteFile(path, []byte(y), 0o600)
}

func runCmd(bin string, args []string, env []string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func runCmdRSS(bin string, args []string, env []string) (string, float64, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err != nil {
		return out.String(), 0, err
	}
	return out.String(), extractPeakRSSMB(cmd.ProcessState), nil
}

func medianDurationMs(runs int, fn func()) float64 {
	times := make([]float64, runs)
	for i := 0; i < runs; i++ {
		t0 := time.Now()
		fn()
		times[i] = float64(time.Since(t0).Microseconds()) / 1000.0
	}
	sort.Float64s(times)
	return times[len(times)/2]
}

func passFail(ok bool) string {
	if ok {
		return "PASS"
	}
	return "FAIL"
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
