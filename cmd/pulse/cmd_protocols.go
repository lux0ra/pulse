package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/graphql"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/load"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/store"
	"github.com/lux0ra/pulse/internal/ws"
)

func cmdGraphQL(args []string) int {
	args = expandEqFlags(args)
	var (
		rawURL     string
		queryStr   string
		varsJSON   string
		introspect bool
		headers    = make(http.Header)
		maxTokens  = 500
		insecure   = false
		basicAuth  string
		proxyURL   string
		certFile   string
		keyFile    string
		caCertFile string
		cookieFile string
		timeout    = httpclient.DefaultTimeout
		retries    int
		pickExpr   string
		envName    string
		cliVars    = make(map[string]string)
		jsonOut    bool
		failHTTP   bool
		traceOut   bool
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
		case a == "--vars":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --vars")
			}
			varsJSON = v
		case a == "--introspect":
			introspect = true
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
		case a == "-b" || a == "--cookies":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			cookieFile = v
		case a == "--timeout" || a == "-m":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			d, err := parseDurationFlex(v)
			if err != nil {
				return usageErr("invalid " + a)
			}
			timeout = d
		case a == "--retry":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --retry")
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return usageErr("invalid --retry")
			}
			retries = n
		case a == "--pick":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --pick")
			}
			pickExpr = v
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
		case a == "--max-tokens":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --max-tokens")
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return usageErr("invalid --max-tokens")
			}
			maxTokens = n
		case a == "-k" || a == "--insecure":
			insecure = true
		case a == "--json":
			jsonOut = true
		case a == "-f" || a == "--fail":
			failHTTP = true
		case a == "-v" || a == "--trace":
			traceOut = true
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag: " + a)
		default:
			if rawURL == "" {
				rawURL = a
			} else if queryStr == "" {
				queryStr = a
			} else {
				return usageErr("unexpected extra argument: " + a)
			}
		}
	}
	if rawURL == "" {
		return usageErr("usage: pulse gql <url> [query|@file] [--vars '{}'] [--introspect]")
	}
	if introspect {
		queryStr = graphql.IntrospectionQuery
	} else if strings.HasPrefix(queryStr, "@") {
		b, err := os.ReadFile(queryStr[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return agent.ExitUsage
		}
		queryStr = string(b)
	}
	if strings.TrimSpace(queryStr) == "" {
		return usageErr("provide a GraphQL query or pass --introspect")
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
	if !introspect {
		queryStr = collection.Interpolate(queryStr, vars)
		varsJSON = collection.Interpolate(varsJSON, vars)
	}
	payload, err := graphql.BuildPayload(queryStr, varsJSON)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return agent.ExitUsage
	}
	headers.Set("Content-Type", "application/json")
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
	var (
		rawBuf   bytes.Buffer
		analysis *shrink.Analysis
	)
	res, err := client.Do(context.Background(), httpclient.Request{
		Method:          http.MethodPost,
		URL:             rawURL,
		Headers:         headers,
		Body:            bytes.NewReader(payload),
		BasicAuth:       basicAuth,
		ProxyURL:        proxyURL,
		CertFile:        certFile,
		KeyFile:         keyFile,
		CACertFile:      caCertFile,
		CookieIn:        cookieFile,
		Timeout:         timeout,
		Retries:         retries,
		FollowRedirects: true,
		Insecure:        insecure,
	}, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
		if introspect {
			_, rErr := io.Copy(&rawBuf, io.LimitReader(body, 32*1024*1024))
			return rErr
		}
		an, anErr := shrink.Analyze(meta, body, shrink.Options{MaxTokens: maxTokens, Pick: pickExpr})
		analysis = an
		return anErr
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, security.StripANSI(redactor.RedactString(err.Error())))
		return agent.ExitNetwork
	}

	if introspect {
		compact, err := graphql.CompactIntrospection(rawBuf.Bytes())
		if err != nil {
			fmt.Fprintln(os.Stderr, "introspection parse error:", security.StripANSI(redactor.RedactString(err.Error())))
			return agent.ExitHTTP
		}
		if maxTokens > 0 {
			compact, _ = shrink.TruncateToTokens(compact, maxTokens, "\n...[truncated]")
		}
		if st != nil {
			st.RecordSavings(int64(len(rawBuf.Bytes()))*10/34, int64(shrink.EstimateTokens(compact)))
		}
		fmt.Println(security.WrapUntrusted(redactor.RedactString(compact), security.NewNonce()))
		return agent.ExitOK
	}

	out := redactor.RedactString(agent.FormatResponse(res.Meta, analysis, agent.FormatOptions{
		MaxTokens: maxTokens,
		JSONOut:   jsonOut,
		Trace:     traceOut,
	}))
	if st != nil {
		st.RecordSavings(estimateRawResponseTokens(res.Meta), int64(shrink.EstimateTokens(out)))
	}
	fmt.Println(out)
	if failHTTP && res.Meta.StatusCode >= 400 {
		return agent.ExitHTTP
	}
	return agent.ExitOK
}

func cmdLoad(args []string) int {
	args = expandEqFlags(args)
	var (
		rawURL      string
		method      = ""
		requests    = 50
		concurrency = 5
		headers     = make(http.Header)
		bodyBytes   []byte
		timeout     = 10 * time.Second
		proxyURL    = ""
		insecure    = false
		jsonOut     = false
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
		case a == "-n" || a == "--requests":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return usageErr("invalid -n: " + v)
			}
			requests = n
		case a == "-c" || a == "--concurrency":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return usageErr("invalid -c: " + v)
			}
			concurrency = n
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
			bodyBytes = []byte(v)
			if method == "" {
				method = http.MethodPost
			}
		case a == "-x" || a == "--proxy":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			proxyURL = v
		case a == "--timeout" || a == "-m":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			d, err := parseDurationFlex(v)
			if err != nil {
				return usageErr("invalid " + a)
			}
			timeout = d
		case a == "-k" || a == "--insecure":
			insecure = true
		case a == "--json":
			jsonOut = true
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag: " + a)
		default:
			if rawURL != "" {
				return usageErr("unexpected extra argument: " + a)
			}
			rawURL = a
		}
	}
	if rawURL == "" {
		return usageErr("usage: pulse load <url> [-n 50] [-c 5] [-X GET]")
	}
	redactor := security.NewRedactor()
	vars := security.LoadEnv(".", "", redactor)
	rawURL = collection.Interpolate(rawURL, vars)
	redactor.RegisterURLSecrets(rawURL)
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
	if !strings.Contains(rawURL, "://") {
		rawURL = "https://" + rawURL
	}
	if method == "" {
		method = http.MethodGet
	}
	rep, err := load.Run(context.Background(), load.Options{
		Method:      method,
		URL:         rawURL,
		Headers:     headers,
		Body:        bodyBytes,
		Requests:    requests,
		Concurrency: concurrency,
		Timeout:     timeout,
		Insecure:    insecure,
		ProxyURL:    proxyURL,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, security.StripANSI(redactor.RedactString(err.Error())))
		return agent.ExitNetwork
	}
	if jsonOut {
		b, _ := json.Marshal(rep)
		fmt.Println(string(b))
	} else {
		fmt.Println(rep.FormatOneLine())
	}
	if rep.Errors > 0 {
		return agent.ExitHTTP
	}
	return agent.ExitOK
}

func cmdWS(args []string) int {
	args = expandEqFlags(args)
	var (
		rawURL     string
		headers    = make(http.Header)
		sendMsgs   []string
		maxRecv    = 0
		waitDur    = 3 * time.Second
		timeout    = 10 * time.Second
		maxTokens  = 400
		insecure   = false
		jsonOut    = false
		envName    = ""
		proxyURL   = ""
		certFile   = ""
		keyFile    = ""
		caCertFile = ""
		ipVersion  = 0
		unixSocket = ""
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
		case a == "-m" || a == "--send" || a == "-d":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			sendMsgs = append(sendMsgs, v)
		case a == "-n" || a == "--count":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return usageErr("invalid --count: " + v)
			}
			maxRecv = n
		case a == "--wait" || a == "-w":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			d, err := time.ParseDuration(v)
			if err != nil {
				return usageErr("invalid --wait: " + err.Error())
			}
			waitDur = d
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
		case a == "--env":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --env")
			}
			envName = v
		case a == "-x" || a == "--proxy":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			proxyURL = v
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
		case a == "--unix-socket":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --unix-socket")
			}
			unixSocket = v
		case a == "-4" || a == "--ipv4":
			ipVersion = 4
		case a == "-6" || a == "--ipv6":
			ipVersion = 6
		case a == "-k" || a == "--insecure":
			insecure = true
		case a == "--json":
			jsonOut = true
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag: " + a)
		default:
			if rawURL != "" {
				return usageErr("unexpected extra argument: " + a)
			}
			rawURL = a
		}
	}
	if rawURL == "" {
		return usageErr("usage: pulse ws <ws://|wss://url> [-m 'msg'] [-n 1] [--wait 3s] [-H 'Key: Val']")
	}

	redactor := security.NewRedactor()
	vars := security.LoadEnv(".", envName, redactor)
	rawURL = collection.Interpolate(rawURL, vars)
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
	for i, m := range sendMsgs {
		sendMsgs[i] = collection.Interpolate(m, vars)
	}

	res, err := ws.Run(context.Background(), ws.Options{
		URL:        rawURL,
		Headers:    headers,
		Send:       sendMsgs,
		MaxReceive: maxRecv,
		Wait:       waitDur,
		Timeout:    timeout,
		Insecure:   insecure,
		ProxyURL:   proxyURL,
		CertFile:   certFile,
		KeyFile:    keyFile,
		CACertFile: caCertFile,
		IPVersion:  ipVersion,
		UnixSocket: unixSocket,
	}, redactor)
	if err != nil {
		fmt.Fprintln(os.Stderr, security.StripANSI(redactor.RedactString(err.Error())))
		return agent.ExitNetwork
	}
	if jsonOut {
		b, _ := json.Marshal(res)
		fmt.Println(redactor.RedactString(string(b)))
		return agent.ExitOK
	}
	fmt.Println(redactor.RedactString(ws.FormatCompact(res, maxTokens)))
	return agent.ExitOK
}

func cmdDNS(args []string) int {
	args = expandEqFlags(args)
	var (
		domain  string
		server  string
		timeout = 8 * time.Second
		jsonOut bool
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--server" || a == "--dns-server" || a == "-s":
			if i+1 >= len(args) {
				return usageErr("missing value for " + a)
			}
			i++
			server = args[i]
		case a == "--timeout" || a == "-m":
			if i+1 >= len(args) {
				return usageErr("missing value for " + a)
			}
			i++
			d, err := parseDurationFlex(args[i])
			if err != nil {
				return usageErr("invalid " + a)
			}
			timeout = d
		case a == "--json":
			jsonOut = true
		case strings.HasPrefix(a, "@"):
			server = strings.TrimPrefix(a, "@")
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag for dns: " + a)
		default:
			if domain != "" {
				return usageErr("unexpected extra argument: " + a)
			}
			domain = a
		}
	}
	if domain == "" {
		return usageErr("usage: pulse dns <domain> [--server 1.1.1.1] [--timeout 5s] [--json]")
	}
	res, err := httpclient.LookupDNSWithTimeout(context.Background(), domain, server, timeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, security.StripANSI(err.Error()))
		return agent.ExitNetwork
	}
	if jsonOut {
		b, _ := json.Marshal(res)
		fmt.Println(string(b))
		return agent.ExitOK
	}
	fmt.Println(res.FormatCompact())
	return agent.ExitOK
}

func cmdCert(args []string) int {
	args = expandEqFlags(args)
	var (
		host       string
		serverName string
		insecure   bool
		timeout    = 8 * time.Second
		jsonOut    bool
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--servername" || a == "--sni":
			if i+1 >= len(args) {
				return usageErr("missing value for " + a)
			}
			i++
			serverName = args[i]
		case a == "-k" || a == "--insecure":
			insecure = true
		case a == "--timeout" || a == "-m":
			if i+1 >= len(args) {
				return usageErr("missing value for " + a)
			}
			i++
			d, err := parseDurationFlex(args[i])
			if err != nil {
				return usageErr("invalid " + a)
			}
			timeout = d
		case a == "--json":
			jsonOut = true
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag for cert: " + a)
		default:
			if host != "" {
				return usageErr("unexpected extra argument: " + a)
			}
			host = a
		}
	}
	if host == "" {
		return usageErr("usage: pulse cert <host[:port]> [--servername sni] [-k] [--timeout 8s] [--json]")
	}
	rep, err := httpclient.InspectCert(context.Background(), host, serverName, insecure, timeout)
	if err != nil {
		fmt.Fprintln(os.Stderr, security.StripANSI(err.Error()))
		return agent.ExitNetwork
	}
	if jsonOut {
		b, _ := json.Marshal(rep)
		fmt.Println(string(b))
	} else {
		fmt.Println(httpclient.FormatCertReport(rep))
	}
	if !rep.Verified && !insecure {
		return agent.ExitNetwork
	}
	return agent.ExitOK
}

func cmdReplay(args []string) int {
	ref := "@last"
	rest := args
	if len(args) > 0 && isCacheRefToken(args[0]) {
		ref = args[0]
		rest = args[1:]
	}
	st, err := store.Open("")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	meta, err := st.Resolve(ref)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return agent.ExitUsage
	}

	// Inspect caller overrides cleanly so overridden headers/body/URL are not duplicated or misfired.
	normRest := expandShortFlags(expandEqFlags(rest), "XHqdjuobcFmAwDeTxUrCK")
	overriddenHdrs := make(map[string]bool)
	hasBodyOverride := false
	hasURLOverride := false
	afterDashDash := false
	for i := 0; i < len(normRest); i++ {
		a := normRest[i]
		if afterDashDash {
			hasURLOverride = true
			continue
		}
		if a == "--" {
			afterDashDash = true
			continue
		}
		switch a {
		case "-H", "--header":
			if i+1 < len(normRest) {
				i++
				if k, _, ok := strings.Cut(normRest[i], ":"); ok {
					overriddenHdrs[strings.ToLower(strings.TrimSpace(k))] = true
				}
			}
		case "-A", "--user-agent":
			overriddenHdrs["user-agent"] = true
			if i+1 < len(normRest) {
				i++
			}
		case "-e", "--referer":
			overriddenHdrs["referer"] = true
			if i+1 < len(normRest) {
				i++
			}
		case "--oauth2-bearer":
			overriddenHdrs["authorization"] = true
			if i+1 < len(normRest) {
				i++
			}
		case "-d", "--data", "--body", "--data-ascii", "--data-raw", "--data-binary", "--data-urlencode", "-j", "--json-body", "-F", "--form", "-T", "--upload-file":
			hasBodyOverride = true
			if i+1 < len(normRest) {
				i++
			}
		case "--url":
			hasURLOverride = true
			if i+1 < len(normRest) {
				i++
			}
		case "-X", "--method", "--request", "-q", "--query", "-u", "--user", "--netrc-file",
			"-o", "--output", "-D", "--dump-header", "-w", "--write-out",
			"-b", "--cookie", "-c", "--cookie-jar", "--cookies",
			"--cert", "--key", "--cacert", "-x", "--proxy", "--socks5", "-U", "--proxy-user", "--noproxy", "--unix-socket",
			"--retries", "--retry", "--retry-delay", "--max-pages", "--cursor-param", "--snapshot",
			"--timeout", "-m", "--max-time", "--connect-timeout", "--max-redirs",
			"--tls-max", "--dns-servers", "--dns", "--resolve", "--connect-to",
			"-r", "--range", "-C", "--continue-at", "--max-filesize", "--limit-rate",
			"--max-events", "--wait", "--if-modified", "--etag", "--max-tokens",
			"--headers", "--pick", "--diff", "--env", "--var", "--profile", "-K", "--config":
			if i+1 < len(normRest) {
				i++
			}
		case "--extract", "--spa":
			if i+1 < len(normRest) && isExtractModeToken(normRest[i+1]) {
				i++
			}
		default:
			if !strings.HasPrefix(a, "-") {
				hasURLOverride = true
			}
		}
	}

	var rebuilt []string
	for k, vals := range meta.ReqHeaders {
		if overriddenHdrs[strings.ToLower(k)] {
			continue
		}
		for _, v := range vals {
			// Skip redacted placeholders so caller can supply fresh credentials or rely on env.
			if strings.Contains(v, "[REDACTED") {
				continue
			}
			rebuilt = append(rebuilt, "-H", k+": "+v)
		}
	}
	if !hasBodyOverride && meta.ReqBody != "" && !strings.Contains(meta.ReqBody, "[REDACTED") {
		rebuilt = append(rebuilt, "--data-raw", meta.ReqBody)
	}
	rebuilt = append(rebuilt, rest...)
	if !hasURLOverride {
		rebuilt = append(rebuilt, meta.URL)
	}
	return cmdRequest(meta.Method, rebuilt)
}
