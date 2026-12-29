package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/collection"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/snapshot"
	"github.com/lux0ra/pulse/internal/store"
)

func cmdRequest(defaultMethod string, args []string) int {
	args = expandEqFlags(args)
	var (
		method         = defaultMethod
		rawURL         string
		headers        = make(http.Header)
		query          = make(url.Values)
		formFields     []httpclient.FormField
		urlEncoded     = make(url.Values)
		dataStr        string
		hasData        bool
		basicAuth      string
		outputFile     string
		cookieFile     string
		certFile       string
		keyFile        string
		caCertFile     string
		proxyURL       string
		unixSocket     string
		retries        int
		paginate       bool
		maxPages       = 5
		useSnapshot    bool
		snapshotKey    string
		updateSnapshot bool
		timeout        = httpclient.DefaultTimeout
		follow         = true
		maxRedirs      = 0
		insecure       = false
		forceHTTP1     = false
		ipVersion      = 0
		dnsServer      = ""
		resolveMap     = make(map[string]string)
		maxTokens      = 400
		headerMode     = shrink.HeadersSignal
		schemaOnly     = false
		domMode        = false
		pickExpr       = ""
		diffRef        = ""
		rawOut         = false
		rawBodyOnly    = false
		statusOnly     = false
		traceOut       = false
		jsonOut        = false
		failHTTP       = false
		noCache        = false
		envName        = ""
		cliVars        = make(map[string]string)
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
		case a == "-q" || a == "--query":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			k, val, ok := strings.Cut(v, "=")
			if !ok {
				query.Add(v, "")
			} else {
				query.Add(k, val)
			}
		case a == "-d" || a == "--data" || a == "--body":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			dataStr = v
			hasData = true
			if method == "" {
				method = http.MethodPost
			}
		case a == "--data-urlencode":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --data-urlencode")
			}
			k, val, ok := strings.Cut(v, "=")
			if !ok {
				urlEncoded.Add(v, "")
			} else {
				urlEncoded.Add(k, val)
			}
			if method == "" {
				method = http.MethodPost
			}
		case a == "-j" || a == "--json-body":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			dataStr = v
			hasData = true
			if headers.Get("Content-Type") == "" {
				headers.Set("Content-Type", "application/json")
			}
			if method == "" {
				method = http.MethodPost
			}
		case a == "-F" || a == "--form":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			k, val, ok := strings.Cut(v, "=")
			if !ok {
				return usageErr("invalid form field (want key=val or key=@file): " + v)
			}
			formFields = append(formFields, httpclient.FormField{Key: k, Value: val})
			if method == "" {
				method = http.MethodPost
			}
		case a == "-u" || a == "--user":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			basicAuth = v
		case a == "-o" || a == "--output":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			outputFile = v
		case a == "-b" || a == "-c" || a == "--cookies":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			cookieFile = v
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
		case a == "--proxy":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --proxy")
			}
			proxyURL = v
		case a == "--unix-socket":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --unix-socket")
			}
			unixSocket = v
		case a == "--retry":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --retry")
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return usageErr("invalid --retry: " + v)
			}
			retries = n
		case a == "--paginate":
			paginate = true
		case a == "--max-pages":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --max-pages")
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return usageErr("invalid --max-pages: " + v)
			}
			maxPages = n
		case a == "--snapshot":
			useSnapshot = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && !strings.Contains(args[i+1], "://") {
				// Optional explicit key only if URL already seen.
				if rawURL != "" {
					i++
					snapshotKey = args[i]
				}
			}
		case a == "--update-snapshot":
			useSnapshot = true
			updateSnapshot = true
		case a == "-L" || a == "--follow":
			follow = true
		case a == "--no-follow":
			follow = false
		case a == "-k" || a == "--insecure":
			insecure = true
		case a == "--timeout":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --timeout")
			}
			d, err := time.ParseDuration(v)
			if err != nil {
				return usageErr("invalid --timeout: " + err.Error())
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
		case a == "--headers":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --headers")
			}
			hm, valid := parseHeaderMode(v)
			if !valid {
				return usageErr("invalid --headers (want signal, all, or none): " + v)
			}
			headerMode = hm
		case a == "--schema":
			schemaOnly = true
		case a == "--dom":
			domMode = true
		case a == "--pick":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --pick")
			}
			pickExpr = v
		case a == "--diff":
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && !strings.Contains(args[i+1], "://") {
				i++
				diffRef = args[i]
			} else {
				diffRef = "@last"
			}
		case a == "--raw":
			rawOut = true
		case a == "--raw-body" || a == "--body-only":
			rawBodyOnly = true
		case a == "--status-only":
			statusOnly = true
		case a == "-I" || a == "--head":
			method = http.MethodHead
			headerMode = shrink.HeadersAll
		case a == "-4" || a == "--ipv4":
			ipVersion = 4
		case a == "-6" || a == "--ipv6":
			ipVersion = 6
		case a == "--http1.1" || a == "--http1":
			forceHTTP1 = true
		case a == "--max-redirs":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --max-redirs")
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return usageErr("invalid --max-redirs: " + v)
			}
			if n == 0 {
				follow = false
			} else {
				maxRedirs = n
			}
		case a == "--dns-server":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --dns-server")
			}
			dnsServer = v
		case a == "--resolve":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --resolve (want host:port:ip)")
			}
			hp, target, err := httpclient.ParseResolveSpec(v)
			if err != nil {
				return usageErr(err.Error())
			}
			resolveMap[hp] = target
		case a == "-v" || a == "--trace":
			traceOut = true
		case a == "--json":
			jsonOut = true
		case a == "--fail" || a == "-f":
			failHTTP = true
		case a == "--no-cache":
			noCache = true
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
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag: " + a)
		default:
			if rawURL == "" {
				rawURL = a
			} else {
				return usageErr("unexpected extra argument: " + a)
			}
		}
	}

	if rawURL == "" {
		return usageErr("missing URL (example: pulse get https://api.example.com/health)")
	}
	if method == "" {
		method = http.MethodGet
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
	for _, vals := range query {
		for i, v := range vals {
			vals[i] = collection.Interpolate(v, vars)
		}
	}
	for _, vals := range urlEncoded {
		for i, v := range vals {
			vals[i] = collection.Interpolate(v, vars)
		}
	}
	for i := range formFields {
		formFields[i].Value = collection.Interpolate(formFields[i].Value, vars)
	}

	var bodyReader io.Reader
	if len(urlEncoded) > 0 {
		encoded := urlEncoded.Encode()
		bodyReader = strings.NewReader(encoded)
		if headers.Get("Content-Type") == "" {
			headers.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	} else if hasData {
		const maxStdinBody = 32 * 1024 * 1024
		switch {
		case dataStr == "@-" || dataStr == "-":
			b, err := io.ReadAll(io.LimitReader(os.Stdin, maxStdinBody+1))
			if err != nil {
				fmt.Fprintln(os.Stderr, "read stdin:", err)
				return agent.ExitUsage
			}
			if len(b) > maxStdinBody {
				fmt.Fprintln(os.Stderr, "stdin body exceeds 32MB limit")
				return agent.ExitUsage
			}
			bodyReader = bytes.NewReader(b)
			trim := bytes.TrimSpace(b)
			if headers.Get("Content-Type") == "" && (bytes.HasPrefix(trim, []byte("{")) || bytes.HasPrefix(trim, []byte("["))) {
				headers.Set("Content-Type", "application/json")
			}
		case strings.HasPrefix(dataStr, "@"):
			filePath := dataStr[1:]
			b, err := os.ReadFile(filePath)
			if err != nil {
				fmt.Fprintln(os.Stderr, "read body file:", err)
				return agent.ExitUsage
			}
			// Avoid corrupting binary files with {{var}} interpolation.
			if bytes.IndexByte(b, 0) >= 0 {
				bodyReader = bytes.NewReader(b)
			} else {
				expanded := collection.Interpolate(string(b), vars)
				bodyReader = strings.NewReader(expanded)
				trim := strings.TrimSpace(expanded)
				if headers.Get("Content-Type") == "" && (strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[")) {
					headers.Set("Content-Type", "application/json")
				}
			}
		default:
			expanded := collection.Interpolate(dataStr, vars)
			bodyReader = strings.NewReader(expanded)
			trim := strings.TrimSpace(expanded)
			if headers.Get("Content-Type") == "" && (strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[")) {
				headers.Set("Content-Type", "application/json")
			}
		}
	}

	var st *store.Store
	if !noCache {
		if opened, err := store.Open(""); err == nil {
			st = opened
		}
	}

	reqObj := httpclient.Request{
		Method:          method,
		URL:             rawURL,
		Query:           query,
		Headers:         headers,
		Body:            bodyReader,
		FormFields:      formFields,
		BasicAuth:       basicAuth,
		Timeout:         timeout,
		FollowRedirects: follow,
		MaxRedirects:    maxRedirs,
		Insecure:        insecure,
		ForceHTTP1:      forceHTTP1,
		IPVersion:       ipVersion,
		DNSServer:       dnsServer,
		Resolve:         resolveMap,
		CertFile:        certFile,
		KeyFile:         keyFile,
		CACertFile:      caCertFile,
		ProxyURL:        proxyURL,
		UnixSocket:      unixSocket,
		CookieFile:      cookieFile,
		Retries:         retries,
		OutputFile:      outputFile,
	}

	client := httpclient.NewClient()

	// Paginated fetch mode (--paginate)
	if paginate {
		pr, err := client.DoPaginated(context.Background(), reqObj, maxPages, st, redactor)
		if err != nil {
			fmt.Fprintln(os.Stderr, security.StripANSI(redactor.RedactString(err.Error())))
			return agent.ExitNetwork
		}
		if jsonOut {
			b, _ := json.Marshal(pr)
			fmt.Println(redactor.RedactString(string(b)))
		} else {
			out := redactor.RedactString(httpclient.FormatPaginated(pr, pickExpr, maxTokens))
			if st != nil {
				st.RecordSavings(pr.TotalBytes*10/34, int64(shrink.EstimateTokens(out)))
			}
			fmt.Println(out)
		}
		if failHTTP && pr.LastMeta.StatusCode >= 400 {
			return agent.ExitHTTP
		}
		return agent.ExitOK
	}

	// Resolve diff baseline before executing request so @last refers to the prior response.
	var prevRefID string
	if diffRef != "" {
		if st == nil {
			return usageErr("--diff requires cache (cannot combine with --no-cache)")
		}
		prevMeta, err := st.Resolve(diffRef)
		if err != nil {
			fmt.Fprintln(os.Stderr, "diff baseline error:", err)
			return agent.ExitUsage
		}
		prevRefID = prevMeta.ID
	}

	var analysis *shrink.Analysis
	res, err := client.Do(context.Background(), reqObj, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
		if statusOnly {
			_, _ = io.Copy(io.Discard, body)
			return nil
		}
		if rawBodyOnly {
			rw := redactor.NewRedactingWriter(os.Stdout)
			if _, cErr := io.Copy(rw, body); cErr != nil {
				return cErr
			}
			return rw.Close()
		}
		a, aErr := shrink.Analyze(meta, body, shrink.Options{
			MaxTokens:  maxTokens,
			HeaderMode: headerMode,
			SchemaOnly: schemaOnly,
			DOM:        domMode,
			Pick:       pickExpr,
			Raw:        rawOut,
		})
		analysis = a
		return aErr
	})
	if err != nil {
		var reqErr *httpclient.RequestError
		if errors.As(err, &reqErr) {
			fmt.Fprintln(os.Stderr, security.StripANSI(redactor.RedactString(reqErr.Error())))
		} else {
			fmt.Fprintln(os.Stderr, "ERR_TRANSPORT:", security.StripANSI(redactor.RedactString(err.Error())))
		}
		return agent.ExitNetwork
	}

	if statusOnly {
		fmt.Println(res.Meta.StatusCode)
		if failHTTP && res.Meta.StatusCode >= 400 {
			return agent.ExitHTTP
		}
		return agent.ExitOK
	}
	if rawBodyOnly {
		if failHTTP && res.Meta.StatusCode >= 400 {
			return agent.ExitHTTP
		}
		return agent.ExitOK
	}

	// Schema contract snapshot check (--snapshot / --update-snapshot)
	if useSnapshot {
		if analysis == nil || analysis.Schema == "" {
			fmt.Fprintln(os.Stderr, "snapshot requires a JSON response with an inferred schema")
			return agent.ExitAssert
		}
		snapStore, err := snapshot.Load("")
		if err != nil {
			fmt.Fprintln(os.Stderr, "snapshot error:", err)
			return 1
		}
		key := snapshotKey
		if key == "" {
			key = snapshot.KeyFromRequest(method, res.Meta.URL)
		}
		ok, msg, err := snapStore.Check(key, analysis.Schema, updateSnapshot)
		if err != nil {
			fmt.Fprintln(os.Stderr, "snapshot error:", err)
			return 1
		}
		fmt.Println(msg)
		if !ok {
			return agent.ExitAssert
		}
		return agent.ExitOK
	}

	// Semantic diff mode (--diff)
	if prevRefID != "" && st != nil && res.Cached {
		fA, metaA, errA := st.OpenBody(prevRefID)
		if errA == nil {
			defer fA.Close()
		}
		fB, metaB, errB := st.OpenBody(res.Meta.ID)
		if errB == nil {
			defer fB.Close()
		}
		if errA == nil && errB == nil {
			if d, dErr := shrink.Diff(metaA, fA, metaB, fB); dErr == nil {
				if jsonOut {
					b, _ := json.Marshal(d)
					fmt.Println(redactor.RedactString(string(b)))
				} else {
					out := shrink.FormatDiff(d)
					if maxTokens > 0 {
						out, _ = shrink.TruncateToTokens(out, maxTokens, "\n...[truncated]")
					}
					redOut := security.WrapUntrusted(redactor.RedactString(out), security.NewNonce())
					st.RecordSavings(estimateRawResponseTokens(res.Meta), int64(shrink.EstimateTokens(redOut)))
					fmt.Println(redOut)
				}
				if failHTTP && res.Meta.StatusCode >= 400 {
					return agent.ExitHTTP
				}
				return agent.ExitOK
			}
		}
	}

	// Deduplicate repeated identical schemas on the same endpoint (saves 50-75% tokens on repeat calls).
	if !jsonOut && !schemaOnly && !rawOut && pickExpr == "" && analysis != nil && analysis.Schema != "" && !agent.OmitRedundantSchema(res.Meta, analysis) && st != nil {
		epKey := snapshot.KeyFromRequest(method, res.Meta.URL)
		if same, hashID := st.CheckSchemaSeen(epKey, analysis.Schema); same {
			analysis.Schema = "unchanged (" + hashID + ", use --schema to expand)"
		}
	}

	out := agent.FormatResponse(res.Meta, analysis, agent.FormatOptions{
		MaxTokens: maxTokens,
		JSONOut:   jsonOut,
		Trace:     traceOut,
	})
	if outputFile != "" {
		out += fmt.Sprintf("\nsaved: %s (%d bytes)", outputFile, res.Meta.BodySize)
	}
	redactedOut := redactor.RedactString(out)
	if st != nil {
		rawTok := estimateRawResponseTokens(res.Meta)
		outTok := int64(shrink.EstimateTokens(redactedOut))
		st.RecordSavings(rawTok, outTok)
	}
	fmt.Println(redactedOut)

	if failHTTP && res.Meta.StatusCode >= 400 {
		return agent.ExitHTTP
	}
	return agent.ExitOK
}

func cmdBatch(args []string) int {
	args = expandEqFlags(args)
	type item struct {
		method string
		url    string
	}
	var (
		items    []item
		headers  = make(http.Header)
		timeout  = httpclient.DefaultTimeout
		insecure bool
		jsonOut  bool
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-H" || a == "--header":
			if i+1 >= len(args) {
				return usageErr("missing value for " + a)
			}
			i++
			k, v, ok := strings.Cut(args[i], ":")
			if !ok {
				return usageErr("invalid header (want 'Key: Value'): " + args[i])
			}
			headers.Add(strings.TrimSpace(k), strings.TrimSpace(v))
		case a == "--timeout":
			if i+1 >= len(args) {
				return usageErr("missing value for --timeout")
			}
			i++
			d, err := time.ParseDuration(args[i])
			if err != nil {
				return usageErr("invalid --timeout: " + err.Error())
			}
			timeout = d
		case a == "-k" || a == "--insecure":
			insecure = true
		case a == "--json":
			jsonOut = true
		case isHTTPMethodToken(a):
			if i+1 >= len(args) {
				return usageErr("missing URL after " + a)
			}
			i++
			items = append(items, item{method: strings.ToUpper(a), url: args[i]})
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag: " + a)
		default:
			items = append(items, item{method: http.MethodGet, url: a})
		}
	}
	if len(items) == 0 {
		return usageErr("usage: pulse batch [GET] <url1> [GET] <url2> ...")
	}

	redactor := security.NewRedactor()
	vars := security.LoadEnv(".", "", redactor)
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

	st, _ := store.Open("")
	client := httpclient.NewClient()

	type result struct {
		Method  string `json:"method"`
		URL     string `json:"url"`
		Status  int    `json:"status,omitempty"`
		Ms      int64  `json:"ms"`
		Bytes   int64  `json:"bytes,omitempty"`
		Ref     string `json:"ref,omitempty"`
		Summary string `json:"summary,omitempty"`
		Err     string `json:"error,omitempty"`
	}
	results := make([]result, len(items))
	var wg sync.WaitGroup
	var rawTokTotal int64
	var mu sync.Mutex
	sem := make(chan struct{}, 16)

	for idx, it := range items {
		wg.Add(1)
		go func(i int, target item) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			u := collection.Interpolate(target.url, vars)
			var an *shrink.Analysis
			res, err := client.Do(context.Background(), httpclient.Request{
				Method:          target.method,
				URL:             u,
				Headers:         headers.Clone(),
				Timeout:         timeout,
				FollowRedirects: true,
				Insecure:        insecure,
			}, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
				a, aErr := shrink.Analyze(meta, body, shrink.Options{MaxTokens: 120})
				an = a
				return aErr
			})
			if err != nil {
				results[i] = result{
					Method: target.method,
					URL:    redactor.RedactURL(u),
					Err:    security.StripANSI(redactor.RedactString(err.Error())),
				}
				return
			}
			hint := ""
			if an != nil {
				switch {
				case an.ErrorHint != "":
					hint = an.ErrorHint
				case an.Schema != "":
					hint = an.Schema
				case an.Text != "":
					hint = strings.ReplaceAll(an.Text, "\n", " ")
				}
				if len(hint) > 80 {
					hint = shrink.SafeUTF8Slice(hint, 77) + "..."
				}
			}
			results[i] = result{
				Method:  target.method,
				URL:     res.Meta.URL,
				Status:  res.Meta.StatusCode,
				Ms:      res.Meta.Timings.TotalMs,
				Bytes:   res.Meta.BodySize,
				Ref:     res.Meta.ID,
				Summary: security.StripANSI(hint),
			}
			mu.Lock()
			rawTokTotal += estimateRawResponseTokens(res.Meta)
			mu.Unlock()
		}(idx, it)
	}
	wg.Wait()

	anyErr := false
	for _, r := range results {
		if r.Err != "" {
			anyErr = true
			break
		}
	}

	if jsonOut {
		b, _ := json.Marshal(results)
		finalJSON := redactor.RedactString(string(b))
		if st != nil {
			st.RecordSavings(rawTokTotal, int64(shrink.EstimateTokens(finalJSON)))
		}
		fmt.Println(finalJSON)
		if anyErr {
			return agent.ExitNetwork
		}
		return agent.ExitOK
	}

	var out strings.Builder
	for i, r := range results {
		if i > 0 {
			out.WriteByte('\n')
		}
		if r.Err != "" {
			fmt.Fprintf(&out, "ERR  %-6s %s  %s", r.Method, r.URL, r.Err)
			continue
		}
		fmt.Fprintf(&out, "%-3d  %4dms  ref:%-14s  %-6s %s  %s", r.Status, r.Ms, r.Ref, r.Method, r.URL, r.Summary)
	}
	finalOut := redactor.RedactString(out.String())
	if st != nil {
		st.RecordSavings(rawTokTotal, int64(shrink.EstimateTokens(finalOut)))
	}
	fmt.Println(finalOut)
	if anyErr {
		return agent.ExitNetwork
	}
	return agent.ExitOK
}

func isHTTPMethodToken(s string) bool {
	switch strings.ToUpper(s) {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
		return true
	}
	return false
}
