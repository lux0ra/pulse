package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/curl"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
)

func cmdInspect(args []string) int {
	args = expandEqFlags(args)
	var (
		ref        = "@last"
		hasRef     = false
		pickExpr   = ""
		grepPat    = ""
		grepRegex  = false
		grepFixed  = false
		schemaOnly = false
		domMode    = false
		metaMode   = false
		rawOut     = false
		rawBodyOut = false
		prettyOut  = false
		outputFile = ""
		traceOut   = false
		asCurl     = false
		jsonOut    = false
		headerMode = shrink.HeadersSignal
		maxTokens  = 500
		maxTokSet  = false
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		nextVal := func() (string, bool) {
			if i+1 < len(args) {
				i++
				return args[i], true
			}
			return "", false
		}
		switch {
		case a == "--pick":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --pick")
			}
			pickExpr = v
		case a == "--grep":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --grep")
			}
			grepPat = v
		case a == "-E" || a == "--regex":
			grepRegex = true
		case a == "-F" || a == "--fixed-strings":
			grepFixed = true
		case a == "-o" || a == "--output":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			outputFile = v
		case a == "--pretty":
			prettyOut = true
		case a == "--schema":
			schemaOnly = true
		case a == "--dom":
			domMode = true
		case a == "--meta":
			metaMode = true
		case a == "--raw":
			rawOut = true
		case a == "--raw-body" || a == "--body-only":
			rawBodyOut = true
		case a == "-v" || a == "--trace":
			traceOut = true
		case a == "--as-curl":
			asCurl = true
		case a == "--json":
			jsonOut = true
		case a == "--headers" || a == "--headers-mode":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --headers")
			}
			hm, valid := parseHeaderMode(v)
			if !valid {
				return usageErr("invalid --headers (want signal, all, or none): " + v)
			}
			headerMode = hm
		case a == "--max-tokens":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --max-tokens")
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return usageErr("invalid --max-tokens: " + v)
			}
			maxTokens = n
			maxTokSet = true
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag: " + a)
		default:
			if hasRef {
				return usageErr("unexpected extra argument: " + a)
			}
			ref = a
			hasRef = true
		}
	}

	st, err := store.Open("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if asCurl {
		meta, err := st.Resolve(ref)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return agent.ExitUsage
		}
		fmt.Println(curl.ExportCurl(meta))
		return agent.ExitOK
	}

	f, meta, err := st.OpenBody(ref)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return agent.ExitUsage
	}
	defer f.Close()

	// Offline export to file (-o / --output) without token truncation or untrusted-body wrappers.
	if outputFile != "" {
		if dir := filepath.Dir(outputFile); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		var written int64
		if pickExpr != "" {
			val, err := shrink.Pick(f, pickExpr)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return agent.ExitUsage
			}
			var outBytes []byte
			if prettyOut {
				outBytes, err = json.MarshalIndent(val, "", "  ")
			} else {
				outBytes, err = json.Marshal(val)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			outBytes = append(outBytes, '\n')
			if err := os.WriteFile(outputFile, outBytes, 0o644); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			written = int64(len(outBytes))
			fmt.Printf("saved: %s (%s, pick=%s, from %s)\n", outputFile, formatWatchBytes(written), pickExpr, meta.ID)
			return agent.ExitOK
		}
		if prettyOut {
			raw, err := io.ReadAll(io.LimitReader(f, 32*1024*1024))
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			var buf bytes.Buffer
			if json.Indent(&buf, bytes.TrimSpace(raw), "", "  ") == nil {
				buf.WriteByte('\n')
				raw = buf.Bytes()
			}
			if err := os.WriteFile(outputFile, raw, 0o644); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			written = int64(len(raw))
		} else {
			outF, err := os.Create(outputFile)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			n, copyErr := io.Copy(outF, f)
			closeErr := outF.Close()
			if copyErr != nil {
				fmt.Fprintln(os.Stderr, copyErr)
				return 1
			}
			if closeErr != nil {
				fmt.Fprintln(os.Stderr, closeErr)
				return 1
			}
			written = n
		}
		fmt.Printf("saved: %s (%s, from %s)\n", outputFile, formatWatchBytes(written), meta.ID)
		return agent.ExitOK
	}

	// Raw pipeable stdout (--raw-body / --body-only): clean body or picked JSON without wrappers.
	if rawBodyOut {
		if pickExpr != "" {
			val, err := shrink.Pick(f, pickExpr)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return agent.ExitUsage
			}
			var outBytes []byte
			if prettyOut {
				outBytes, err = json.MarshalIndent(val, "", "  ")
			} else {
				outBytes, err = json.Marshal(val)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			fmt.Println(string(outBytes))
			return agent.ExitOK
		}
		if _, err := io.Copy(os.Stdout, f); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return agent.ExitOK
	}

	// Pretty-printed JSON output directly to terminal (--pretty).
	if prettyOut {
		var formatted []byte
		if pickExpr != "" {
			val, err := shrink.Pick(f, pickExpr)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return agent.ExitUsage
			}
			formatted, err = json.MarshalIndent(val, "", "  ")
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		} else {
			raw, err := io.ReadAll(io.LimitReader(f, 16*1024*1024))
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			var buf bytes.Buffer
			if json.Indent(&buf, bytes.TrimSpace(raw), "", "  ") == nil {
				formatted = buf.Bytes()
			} else {
				formatted = raw
			}
		}
		outStr := string(formatted)
		if maxTokSet && maxTokens > 0 {
			outStr, _ = shrink.TruncateToTokens(outStr, maxTokens, "\n...[truncated]")
		}
		fmt.Println(security.WrapUntrusted(outStr, security.NewNonce()))
		return agent.ExitOK
	}

	if grepPat != "" {
		matches, total, gErr := shrink.GrepStreamWithOptions(f, grepPat, shrink.GrepOptions{
			MaxMatches: 30,
			Regex:      grepRegex,
			Fixed:      grepFixed,
		})
		if gErr != nil {
			return usageErr(gErr.Error())
		}
		if jsonOut {
			cleanMatches := make([]string, len(matches))
			for i, m := range matches {
				cleanMatches[i] = security.StripANSI(m)
			}
			b, _ := json.Marshal(map[string]any{
				"ref":     meta.ID,
				"pattern": grepPat,
				"total":   total,
				"matches": cleanMatches,
			})
			fmt.Println(string(b))
			return agent.ExitOK
		}
		nonce := security.NewNonce()
		header := fmt.Sprintf("grep %q in %s (%d matches)", grepPat, meta.ID, total)
		if len(matches) == 0 {
			fmt.Println(header)
			return agent.ExitOK
		}
		body := strings.Join(matches, "\n")
		if total > len(matches) {
			body += fmt.Sprintf("\n...(+%d more matches)", total-len(matches))
		}
		if maxTokens > 0 {
			body, _ = shrink.TruncateToTokens(body, maxTokens, "\n...[truncated]")
		}
		fmt.Println(header + "\n" + security.WrapUntrusted(body, nonce))
		return agent.ExitOK
	}

	a, err := shrink.Analyze(meta, f, shrink.Options{
		MaxTokens:  maxTokens,
		HeaderMode: headerMode,
		SchemaOnly: schemaOnly,
		DOM:        domMode,
		Meta:       metaMode,
		Pick:       pickExpr,
		Raw:        rawOut,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(agent.FormatResponse(meta, a, agent.FormatOptions{
		MaxTokens: maxTokens,
		JSONOut:   jsonOut,
		Trace:     traceOut,
	}))
	return agent.ExitOK
}

func cmdDiff(args []string) int {
	args = expandEqFlags(args)
	var (
		refs      []string
		maxTokens = 400
		jsonOut   = false
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--max-tokens":
			if i+1 >= len(args) {
				return usageErr("missing value for --max-tokens")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 0 {
				return usageErr("invalid --max-tokens")
			}
			maxTokens = n
		case a == "--json":
			jsonOut = true
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag: " + a)
		default:
			refs = append(refs, a)
		}
	}
	refA, refB := "@prev", "@last"
	if len(refs) == 1 {
		refA, refB = refs[0], "@last"
	} else if len(refs) >= 2 {
		refA, refB = refs[0], refs[1]
	}

	st, err := store.Open("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fA, metaA, err := st.OpenBody(refA)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return agent.ExitUsage
	}
	defer fA.Close()
	fB, metaB, err := st.OpenBody(refB)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return agent.ExitUsage
	}
	defer fB.Close()

	d, err := shrink.Diff(metaA, fA, metaB, fB)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if jsonOut {
		b, _ := json.Marshal(d)
		fmt.Println(string(b))
		return agent.ExitOK
	}
	out := shrink.FormatDiff(d)
	if maxTokens > 0 {
		out, _ = shrink.TruncateToTokens(out, maxTokens, "\n...[truncated]")
	}
	fmt.Println(security.WrapUntrusted(out, security.NewNonce()))
	return agent.ExitOK
}

func cmdHistory(args []string) int {
	args = expandEqFlags(args)
	if len(args) > 0 && strings.EqualFold(args[0], "clear") {
		st, err := store.Open("")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if err := st.ClearHistory(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("history cleared (token stats preserved)")
		return agent.ExitOK
	}
	limit := 15
	jsonOut := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--limit", "-n":
			if i+1 >= len(args) {
				return usageErr("missing value for --limit")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 {
				return usageErr("invalid --limit")
			}
			limit = n
		case "--json":
			jsonOut = true
		default:
			return usageErr("unknown flag or argument for history: " + args[i])
		}
	}
	st, err := store.Open("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	entries, err := st.List(limit)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println(agent.FormatHistory(entries, jsonOut))
	return agent.ExitOK
}

func cmdStats(args []string) int {
	args = expandEqFlags(args)
	st, err := store.Open("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(args) > 0 && strings.EqualFold(args[0], "reset") {
		if err := st.ResetStats(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("token stats reset (history preserved)")
		return agent.ExitOK
	}
	jsonOut := false
	for _, a := range args {
		switch a {
		case "--json":
			jsonOut = true
		default:
			return usageErr("unknown flag or argument for stats: " + a)
		}
	}
	ts := st.ReadStats()
	if jsonOut {
		b, _ := json.Marshal(ts)
		fmt.Println(string(b))
		return agent.ExitOK
	}
	fmt.Printf("stats: %d requests · %d tokens saved (%.1f%%) · raw=%d pulse=%d\n",
		ts.Requests, ts.SavedTokens(), ts.SavedPercent(), ts.RawTokens, ts.PulseTokens)
	return agent.ExitOK
}

func cmdCache(args []string) int {
	if len(args) == 0 {
		fmt.Println(store.DefaultDir())
		return agent.ExitOK
	}
	st, err := store.Open("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	switch args[0] {
	case "dir":
		fmt.Println(st.Dir())
	case "clear":
		if err := st.Clear(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println("cache cleared:", filepath.Clean(st.Dir()))
	default:
		return usageErr("unknown cache subcommand: " + args[0])
	}
	return agent.ExitOK
}
