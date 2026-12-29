package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/collection"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
)

const maxWatchDiffBytes = 2 * 1024 * 1024

func cmdWatch(args []string) int {
	args = expandEqFlags(args)
	var (
		rawURL     string
		method     = ""
		count      = 5
		interval   = 1 * time.Second
		headers    = make(http.Header)
		dataStr    string
		untilExpr  string
		timeout    = 15 * time.Second
		maxTokens  = 600
		noCache    = false
		insecure   = false
		jsonOut    = false
		basicAuth  = ""
		proxyURL   = ""
		cookieIn   = ""
		certFile   = ""
		keyFile    = ""
		caCertFile = ""
		resolveMap = make(map[string]string)
		envName    = ""
		cliVars    = make(map[string]string)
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
		case a == "-n" || a == "--count":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return usageErr("invalid --count: " + v)
			}
			count = n
		case a == "-i" || a == "--interval" || a == "--every":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			d, err := parseDurationFlex(v)
			if err != nil || d < 0 {
				return usageErr("invalid --interval: " + v)
			}
			interval = d
		case a == "-X" || a == "--method":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			method = strings.ToUpper(v)
		case a == "-H" || a == "--header":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			k, val, ok := strings.Cut(v, ":")
			if !ok {
				return usageErr("invalid header (want 'Key: Value'): " + v)
			}
			headers.Add(strings.TrimSpace(k), strings.TrimSpace(val))
		case a == "-d" || a == "--data":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			dataStr = v
			if method == "" {
				method = http.MethodPost
			}
		case a == "-u" || a == "--user":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			basicAuth = v
		case a == "-x" || a == "--proxy":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			proxyURL = v
		case a == "-b" || a == "--cookies":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			cookieIn = v
		case a == "--cert":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --cert")
			}
			certFile = v
		case a == "--key":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --key")
			}
			keyFile = v
		case a == "--cacert":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --cacert")
			}
			caCertFile = v
		case a == "--resolve":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --resolve")
			}
			hp, dst, err := httpclient.ParseResolveSpec(v)
			if err != nil {
				return usageErr(err.Error())
			}
			resolveMap[hp] = dst
		case a == "--env":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --env")
			}
			envName = v
		case a == "--var":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --var")
			}
			k, val, ok := strings.Cut(v, "=")
			if !ok {
				return usageErr("invalid --var (want key=val): " + v)
			}
			cliVars[k] = val
		case a == "--until":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --until (want '$.path=value' or 'status=200')")
			}
			untilExpr = v
		case a == "--timeout" || a == "-m":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			d, err := parseDurationFlex(v)
			if err != nil || d <= 0 {
				return usageErr("invalid --timeout: " + v)
			}
			timeout = d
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
		case a == "--no-cache":
			noCache = true
		case a == "-k" || a == "--insecure":
			insecure = true
		case a == "--json":
			jsonOut = true
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag for watch: " + a)
		default:
			if rawURL != "" {
				return usageErr("unexpected extra argument: " + a)
			}
			rawURL = a
		}
	}

	if rawURL == "" {
		return usageErr("usage: pulse watch <url> [-n 5] [-i 1s] [--until '$.status=ready'] [--no-cache]")
	}

	if method == "" {
		method = http.MethodGet
	}

	var untilPath, untilWant string
	if untilExpr != "" {
		p, w, ok := strings.Cut(untilExpr, "=")
		if !ok || strings.TrimSpace(p) == "" {
			return usageErr("invalid --until (want '$.path=expected' or 'status=200'): " + untilExpr)
		}
		untilPath = strings.TrimSpace(p)
		untilWant = strings.TrimSpace(w)
	}

	// Always force live origin fetches unless the caller explicitly passed a Cache-Control header.
	if headers.Get("Cache-Control") == "" {
		headers.Set("Cache-Control", "no-cache")
	}

	redactor := security.NewRedactor()
	vars := security.LoadEnv(".", envName, redactor)
	for k, v := range cliVars {
		vars[k] = v
		if security.IsSensitiveKey(k) {
			redactor.Register(k, v)
		}
	}
	rawURL = collection.Interpolate(rawURL, vars)
	basicAuth = collection.Interpolate(basicAuth, vars)
	for k, vals := range headers {
		for i, v := range vals {
			vals[i] = collection.Interpolate(v, vars)
		}
		if security.IsSensitiveHeader(k) {
			for _, v := range vals {
				redactor.RegisterHeaderSecrets(k, v)
			}
		}
	}
	var bodyBytes []byte
	if dataStr != "" {
		if strings.HasPrefix(dataStr, "@") && len(dataStr) > 1 {
			b, err := os.ReadFile(dataStr[1:])
			if err != nil {
				fmt.Fprintln(os.Stderr, "read body file:", err)
				return agent.ExitUsage
			}
			bodyBytes = b
		} else {
			bodyBytes = []byte(collection.Interpolate(dataStr, vars))
		}
		trim := bytes.TrimSpace(bodyBytes)
		if headers.Get("Content-Type") == "" && (bytes.HasPrefix(trim, []byte("{")) || bytes.HasPrefix(trim, []byte("["))) {
			headers.Set("Content-Type", "application/json")
		}
	}

	watchCtx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	var st *store.Store
	if !noCache {
		st, _ = store.Open("")
	}
	client := httpclient.NewClient()
	defer client.CloseIdleConnections()

	type pollRecord struct {
		Tick       int      `json:"tick"`
		StatusCode int      `json:"status_code,omitempty"`
		Status     string   `json:"status,omitempty"`
		Error      string   `json:"error,omitempty"`
		TimeMs     int64    `json:"time_ms"`
		Bytes      int64    `json:"bytes,omitempty"`
		Ref        string   `json:"ref,omitempty"`
		Changes    []string `json:"changes,omitempty"`
		Unchanged  bool     `json:"unchanged,omitempty"`
		Matched    bool     `json:"matched,omitempty"`
	}

	var (
		prevMeta  store.EntryMeta
		prevBody  []byte
		hasPrev   bool
		records   []pollRecord
		lines     []string
		rawSumTok int64
		matched   bool
	)

	firstBudget := 220
	if maxTokens > 0 && firstBudget > maxTokens/2 {
		firstBudget = maxTokens / 2
		if firstBudget < 80 {
			firstBudget = 80
		}
	}

	for tick := 1; tick <= count; tick++ {
		if tick > 1 && interval > 0 {
			select {
			case <-watchCtx.Done():
				goto finish
			case <-time.After(interval):
			}
		}
		if watchCtx.Err() != nil {
			break
		}

		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}

		var (
			curBuf   bytes.Buffer
			analysis *shrink.Analysis
		)
		res, err := client.Do(watchCtx, httpclient.Request{
			Method:          method,
			URL:             rawURL,
			Headers:         headers.Clone(),
			Body:            bodyReader,
			BasicAuth:       basicAuth,
			ProxyURL:        proxyURL,
			CookieIn:        cookieIn,
			CertFile:        certFile,
			KeyFile:         keyFile,
			CACertFile:      caCertFile,
			Resolve:         resolveMap,
			Timeout:         timeout,
			FollowRedirects: true,
			Insecure:        insecure,
		}, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
			// Capture bounded body for live semantic diffing (works identically even with --no-cache).
			limited := io.TeeReader(body, &boundedWriter{buf: &curBuf, max: maxWatchDiffBytes})
			if !hasPrev {
				an, aErr := shrink.Analyze(meta, limited, shrink.Options{MaxTokens: firstBudget})
				analysis = an
				return aErr
			}
			_, cErr := io.Copy(io.Discard, limited)
			return cErr
		})
		if err != nil {
			if watchCtx.Err() != nil {
				break
			}
			errMsg := security.StripANSI(redactor.RedactString(err.Error()))
			// When waiting for a service restart (`--until`), survive transient network errors instead of aborting!
			if untilPath != "" {
				records = append(records, pollRecord{Tick: tick, Error: errMsg})
				lines = append(lines, fmt.Sprintf("#%d  ERR | %s", tick, errMsg))
				continue
			}
			fmt.Fprintf(os.Stderr, "watch tick #%d failed: %s\n", tick, errMsg)
			return agent.ExitNetwork
		}

		curBody := redactor.RedactBytes(curBuf.Bytes())
		rawSumTok += estimateRawResponseTokens(res.Meta)

		rec := pollRecord{
			Tick:       tick,
			StatusCode: res.Meta.StatusCode,
			Status:     security.StripANSI(res.Meta.Status),
			TimeMs:     res.Meta.Timings.TotalMs,
			Bytes:      res.Meta.BodySize,
			Ref:        res.Meta.ID,
		}

		if untilPath != "" {
			if checkWatchUntil(res.Meta.StatusCode, curBody, untilPath, untilWant) {
				matched = true
				rec.Matched = true
			}
		}

		if !hasPrev {
			head := fmt.Sprintf("#%d  %s · %dms · %s", tick, rec.Status, rec.TimeMs, formatWatchBytes(rec.Bytes))
			if rec.Ref != "" {
				head += " · ref:" + rec.Ref
			}
			lines = append(lines, head)
			if analysis != nil {
				if analysis.Schema != "" && !agent.OmitRedundantSchema(res.Meta, analysis) {
					lines = append(lines, "    schema: "+security.StripANSI(analysis.Schema))
				}
				if analysis.Sample != "" {
					lines = append(lines, "    sample: "+security.StripANSI(analysis.Sample))
				} else if analysis.Text != "" {
					lines = append(lines, "    "+security.StripANSI(analysis.Text))
				}
			}
		} else {
			d, dErr := shrink.Diff(prevMeta, bytes.NewReader(prevBody), res.Meta, bytes.NewReader(curBody))
			if dErr != nil {
				lines = append(lines, fmt.Sprintf("#%d  %s · %dms | diff error: %v", tick, rec.Status, rec.TimeMs, dErr))
			} else if len(d.BodyDiffs) == 0 && prevMeta.StatusCode == res.Meta.StatusCode {
				rec.Unchanged = true
				lines = append(lines, fmt.Sprintf("#%d  %s · %dms | (unchanged)", tick, rec.Status, rec.TimeMs))
			} else {
				var changes []string
				if prevMeta.StatusCode != res.Meta.StatusCode {
					changes = append(changes, fmt.Sprintf("status: %d -> %d", prevMeta.StatusCode, res.Meta.StatusCode))
				}
				for _, bd := range d.BodyDiffs {
					changes = append(changes, security.StripANSI(bd))
				}
				if d.Omitted > 0 {
					changes = append(changes, fmt.Sprintf("...+%d more", d.Omitted))
				}
				rec.Changes = changes
				lines = append(lines, fmt.Sprintf("#%d  %s · %dms | %s", tick, rec.Status, rec.TimeMs, strings.Join(changes, " · ")))
			}
		}

		records = append(records, rec)
		prevMeta = res.Meta
		prevBody = curBody
		hasPrev = true

		if matched {
			break
		}
	}

finish:

	if jsonOut {
		b, _ := json.Marshal(map[string]any{
			"url":     redactor.RedactString(rawURL),
			"method":  method,
			"polls":   len(records),
			"matched": matched,
			"results": records,
		})
		fmt.Println(redactor.RedactString(string(b)))
	} else {
		header := fmt.Sprintf("watch %s %s (%d live polls, Cache-Control: %s)",
			method, security.StripANSI(redactor.RedactString(rawURL)), len(records), security.StripANSI(headers.Get("Cache-Control")))
		if untilPath != "" {
			if matched {
				header += fmt.Sprintf(" · matched %s=%s", untilPath, untilWant)
			} else {
				header += fmt.Sprintf(" · NOT matched %s=%s", untilPath, untilWant)
			}
		}
		body := redactor.RedactString(strings.Join(lines, "\n"))
		if maxTokens > 0 {
			body, _ = shrink.TruncateToTokens(body, maxTokens, "\n...[truncated]")
		}
		out := header + "\n" + security.WrapUntrusted(body, security.NewNonce())
		if st != nil {
			st.RecordSavings(rawSumTok, int64(shrink.EstimateTokens(out)))
		}
		fmt.Println(out)
	}

	if untilPath != "" && !matched {
		return agent.ExitAssert
	}
	return agent.ExitOK
}

type boundedWriter struct {
	buf *bytes.Buffer
	max int
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func checkWatchUntil(statusCode int, raw []byte, path, want string) bool {
	lp := strings.ToLower(strings.TrimPrefix(path, "$."))
	if lp == "status" || lp == "status_code" {
		return strconv.Itoa(statusCode) == want
	}
	val, err := shrink.Pick(bytes.NewReader(raw), path)
	if err != nil || val == nil {
		return false
	}
	got := strings.TrimSpace(fmt.Sprint(val))
	gotUnq := strings.Trim(got, `"`)
	wantUnq := strings.Trim(want, `"`)
	return got == want || gotUnq == wantUnq
}

func formatWatchBytes(n int64) string {
	switch {
	case n >= 1024*1024:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	case n >= 1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%dB", n)
	}
}
