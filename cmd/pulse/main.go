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
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lux0ra/pulse/internal/agent"
	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/curl"
	"github.com/lux0ra/pulse/internal/graphql"
	"github.com/lux0ra/pulse/internal/har"
	"github.com/lux0ra/pulse/internal/hook"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/load"
	"github.com/lux0ra/pulse/internal/mcp"
	"github.com/lux0ra/pulse/internal/postman"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/snapshot"
	"github.com/lux0ra/pulse/internal/spec"
	"github.com/lux0ra/pulse/internal/store"
	"github.com/lux0ra/pulse/internal/update"
	"github.com/lux0ra/pulse/internal/ws"
)

var (
	version = "1.4.0"
	commit  = "local"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
			if err := runTUI(version); err != nil {
				fmt.Fprintln(os.Stderr, "tui error:", err)
				return 1
			}
			return agent.ExitOK
		}
		fmt.Fprintln(os.Stderr, agent.HelpAgent())
		return agent.ExitUsage
	}

	if args[0] == "-I" || args[0] == "--head" {
		return cmdRequest(http.MethodHead, append([]string{"--headers", "all"}, args[1:]...))
	}

	cmd := strings.ToLower(args[0])
	switch cmd {
	case "-v", "--version", "version":
		fmt.Printf("pulse %s (%s)\n", version, commit)
		return agent.ExitOK
	case "--help-agent":
		fmt.Println(agent.HelpAgent())
		return agent.ExitOK
	case "-h", "--help", "help":
		printHelp()
		return agent.ExitOK
	case "tui":
		if err := runTUI(version); err != nil {
			fmt.Fprintln(os.Stderr, "tui error:", err)
			return 1
		}
		return agent.ExitOK
	case "mcp":
		return cmdMCP(args[1:])
	case "hook", "hooks":
		return cmdHook(args[1:])
	case "get", "post", "put", "patch", "delete", "head", "options", "req":
		method := strings.ToUpper(cmd)
		if cmd == "req" {
			method = ""
		}
		return cmdRequest(method, args[1:])
	case "inspect":
		return cmdInspect(args[1:])
	case "diff":
		return cmdDiff(args[1:])
	case "run":
		return cmdRun(args[1:])
	case "spec":
		return cmdSpec(args[1:])
	case "gql", "graphql":
		return cmdGraphQL(args[1:])
	case "load", "bench":
		return cmdLoad(args[1:])
	case "watch", "poll":
		return cmdWatch(args[1:])
	case "dns", "dig":
		return cmdDNS(args[1:])
	case "from-curl":
		return cmdFromCurl(args[1:])
	case "import-postman", "from-postman":
		return cmdImportPostman(args[1:])
	case "import-har", "from-har":
		return cmdImportHAR(args[1:])
	case "completion", "completions":
		return cmdCompletion(args[1:])
	case "ws", "websocket":
		return cmdWS(args[1:])
	case "batch":
		return cmdBatch(args[1:])
	case "stats":
		return cmdStats(args[1:])
	case "history":
		return cmdHistory(args[1:])
	case "cache":
		return cmdCache(args[1:])
	case "update", "upgrade":
		return cmdUpdate(args[1:])
	default:
		if strings.HasPrefix(args[0], "http://") || strings.HasPrefix(args[0], "https://") {
			return cmdRequest(http.MethodGet, args)
		}
		if strings.HasPrefix(args[0], "ws://") || strings.HasPrefix(args[0], "wss://") {
			return cmdWS(args)
		}
		fmt.Fprintf(os.Stderr, "unknown command %q (try: pulse --help-agent)\n", args[0])
		return agent.ExitUsage
	}
}

func cmdMCP(args []string) int {
	allowOSEnv := false
	if len(args) > 0 && args[0] == "--allow-env" {
		allowOSEnv = true
		args = args[1:]
	}
	if len(args) > 0 {
		binPath := mcp.PulseBinaryPath()
		targets := mcp.DetectClients("", "")
		switch strings.ToLower(args[0]) {
		case "status":
			fmt.Printf("pulse binary: %s\n", binPath)
			for _, t := range targets {
				state := "not configured"
				if t.Installed {
					state = "installed (" + t.InstalledCmd + ")"
				}
				fmt.Printf("  %-14s %-18s %s  [%s]\n", t.ID, t.Name, state, t.ConfigPath)
			}
			return agent.ExitOK
		case "install":
			if len(args) < 2 {
				return usageErr("usage: pulse mcp install <antigravity|codex|claude|cursor|vscode|windsurf|opencode|all>")
			}
			want := strings.ToLower(args[1])
			matched := false
			for _, t := range targets {
				if want == "all" || t.ID == want {
					matched = true
					if err := mcp.InstallClient(t, binPath); err != nil {
						fmt.Fprintf(os.Stderr, "install %s failed: %v\n", t.ID, err)
						return 1
					}
					fmt.Printf("installed pulse MCP in %s (%s)\n", t.Name, t.ConfigPath)
				}
			}
			if !matched {
				return usageErr("unknown MCP client " + want + " (use: antigravity, codex, claude, cursor, vscode, windsurf, opencode, all)")
			}
			return agent.ExitOK
		case "uninstall", "remove":
			if len(args) < 2 {
				return usageErr("usage: pulse mcp uninstall <antigravity|codex|claude|cursor|vscode|windsurf|opencode|all>")
			}
			want := strings.ToLower(args[1])
			matched := false
			for _, t := range targets {
				if want == "all" || t.ID == want {
					matched = true
					if err := mcp.UninstallClient(t); err != nil {
						fmt.Fprintf(os.Stderr, "uninstall %s failed: %v\n", t.ID, err)
						return 1
					}
					fmt.Printf("removed pulse MCP from %s (%s)\n", t.Name, t.ConfigPath)
				}
			}
			if !matched {
				return usageErr("unknown MCP client " + want + " (use: antigravity, codex, claude, cursor, vscode, windsurf, opencode, all)")
			}
			return agent.ExitOK
		case "config", "snippet":
			fmt.Println(mcp.SnippetJSON(binPath))
			return agent.ExitOK
		default:
			return usageErr("unknown mcp subcommand: " + args[0] + " (use: status, install, uninstall, config)")
		}
	}
	st, _ := store.Open("")
	srv := mcp.NewServer(version, st)
	srv.SetAllowOSEnv(allowOSEnv)
	if err := srv.ServeStdio(context.Background(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "mcp error:", err)
		return 1
	}
	return agent.ExitOK
}

func expandEqFlags(args []string) []string {
	out := make([]string, 0, len(args))
	stop := false
	for _, a := range args {
		if stop {
			out = append(out, a)
			continue
		}
		if a == "--" {
			stop = true
			out = append(out, a)
			continue
		}
		if strings.HasPrefix(a, "--") {
			if fl, val, ok := strings.Cut(a, "="); ok {
				out = append(out, fl, val)
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

func parseHeaderMode(v string) (shrink.HeaderMode, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "signal":
		return shrink.HeadersSignal, true
	case "all":
		return shrink.HeadersAll, true
	case "none":
		return shrink.HeadersNone, true
	default:
		return "", false
	}
}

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

func estimateRawResponseTokens(meta store.EntryMeta) int64 {
	hdrBytes := int64(len(meta.Status) + 12)
	for k, vals := range meta.Headers {
		hdrBytes += int64(len(k) + 4)
		for _, v := range vals {
			hdrBytes += int64(len(v) + 2)
		}
	}
	return (meta.BodySize + hdrBytes) * 10 / 34
}

func cmdInspect(args []string) int {
	args = expandEqFlags(args)
	var (
		ref        = "@last"
		hasRef     = false
		pickExpr   = ""
		grepPat    = ""
		schemaOnly = false
		domMode    = false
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
		fmt.Println(security.StripANSI(outStr))
		return agent.ExitOK
	}

	if grepPat != "" {
		matches, total := shrink.GrepStream(f, grepPat, 30)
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

func cmdSpec(args []string) int {
	args = expandEqFlags(args)
	genMode := false
	if len(args) > 0 && strings.EqualFold(args[0], "gen") {
		genMode = true
		args = args[1:]
	}
	var (
		source    string
		grep      string
		endpoint  string
		initYAML  string
		maxTokens = 600
		jsonOut   = false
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
		case a == "--grep" || a == "-g":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --grep")
			}
			grep = v
		case a == "--endpoint" || a == "-e":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --endpoint")
			}
			endpoint = v
		case a == "--init-yaml" || a == "-o" || a == "--output":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			initYAML = v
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
		case a == "--json":
			jsonOut = true
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag: " + a)
		default:
			if source != "" {
				return usageErr("unexpected extra argument: " + a)
			}
			source = a
		}
	}
	if source == "" {
		if genMode {
			return usageErr("usage: pulse spec gen <openapi.json|yaml|url> [-o pulse.yaml] [--grep text]")
		}
		return usageErr("usage: pulse spec <openapi.json|yaml|url> [--grep text] [--endpoint 'POST /path'] | pulse spec gen <spec> [-o pulse.yaml]")
	}
	if genMode || initYAML != "" {
		raw, err := spec.LoadRaw(context.Background(), source)
		if err != nil {
			fmt.Fprintln(os.Stderr, security.StripANSI(err.Error()))
			return agent.ExitUsage
		}
		col, err := spec.GenerateCollection(raw, grep, endpoint)
		if err != nil {
			fmt.Fprintln(os.Stderr, security.StripANSI(err.Error()))
			return agent.ExitUsage
		}
		y, err := spec.MarshalCollectionYAML(col)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		outPath := initYAML
		if outPath == "" {
			outPath = "pulse.yaml"
		}
		if outPath == "-" {
			fmt.Print(string(y))
			return agent.ExitOK
		}
		if err := os.WriteFile(outPath, y, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("generated %s (%d requests, base=%s)\n", outPath, len(col.Requests), col.BaseURL)
		return agent.ExitOK
	}
	doc, err := spec.Load(context.Background(), source)
	if err != nil {
		fmt.Fprintln(os.Stderr, security.StripANSI(err.Error()))
		return agent.ExitUsage
	}
	eps := doc.Filter(grep, endpoint)
	if jsonOut {
		b, _ := json.Marshal(eps)
		fmt.Println(string(b))
		return agent.ExitOK
	}
	out := doc.FormatCompact(eps, endpoint != "" || grep != "")
	if maxTokens > 0 {
		out, _ = shrink.TruncateToTokens(out, maxTokens, "\n...[truncated, narrow with --grep or --endpoint]")
	}
	fmt.Println(security.WrapUntrusted(out, security.NewNonce()))
	return agent.ExitOK
}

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
	payload, err := graphql.BuildPayload(queryStr, varsJSON)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return agent.ExitUsage
	}
	headers.Set("Content-Type", "application/json")
	redactor := security.NewRedactor()
	vars := security.LoadEnv(".", "", redactor)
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
		FollowRedirects: true,
		Insecure:        insecure,
	}, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
		if introspect {
			_, rErr := io.Copy(&rawBuf, io.LimitReader(body, 8*1024*1024))
			return rErr
		}
		an, anErr := shrink.Analyze(meta, body, shrink.Options{MaxTokens: maxTokens})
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
			return 1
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

	out := redactor.RedactString(agent.FormatResponse(res.Meta, analysis, agent.FormatOptions{MaxTokens: maxTokens}))
	if st != nil {
		st.RecordSavings(estimateRawResponseTokens(res.Meta), int64(shrink.EstimateTokens(out)))
	}
	fmt.Println(out)
	return agent.ExitOK
}

func cmdLoad(args []string) int {
	args = expandEqFlags(args)
	var (
		rawURL      string
		method      = http.MethodGet
		requests    = 50
		concurrency = 5
		headers     = make(http.Header)
		bodyBytes   []byte
		timeout     = 10 * time.Second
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
		case a == "--timeout":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --timeout")
			}
			d, err := time.ParseDuration(v)
			if err != nil {
				return usageErr("invalid --timeout")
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
	rep, err := load.Run(context.Background(), load.Options{
		Method:      method,
		URL:         rawURL,
		Headers:     headers,
		Body:        bodyBytes,
		Requests:    requests,
		Concurrency: concurrency,
		Timeout:     timeout,
		Insecure:    insecure,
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

func cmdFromCurl(args []string) int {
	var (
		asYAML  bool
		stepNm  string
		runNow  bool
		cmdPart []string
	)
	// Parse pulse from-curl flags before `--` (and also allow trailing --yaml/--run/--name
	// when a single quoted curl command string was passed).
	inCurlTokens := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			cmdPart = append(cmdPart, args[i+1:]...)
			break
		}
		if !inCurlTokens {
			switch a {
			case "--yaml":
				asYAML = true
				continue
			case "--run":
				runNow = true
				continue
			case "--name":
				if i+1 >= len(args) {
					return usageErr("missing value for --name")
				}
				i++
				stepNm = args[i]
				continue
			}
			inCurlTokens = true
		}
		// Allow trailing --yaml / --run / --name after a single quoted curl command argument.
		if len(cmdPart) == 1 && strings.ContainsAny(cmdPart[0], " \t") {
			switch a {
			case "--yaml":
				asYAML = true
				continue
			case "--run":
				runNow = true
				continue
			case "--name":
				if i+1 >= len(args) {
					return usageErr("missing value for --name")
				}
				i++
				stepNm = args[i]
				continue
			}
		}
		cmdPart = append(cmdPart, a)
	}

	var (
		parsed *curl.Parsed
		err    error
	)
	if len(cmdPart) == 0 && !isTerminal(os.Stdin) {
		b, _ := io.ReadAll(io.LimitReader(os.Stdin, 1024*1024))
		parsed, err = curl.Parse(string(b))
	} else if len(cmdPart) == 1 {
		parsed, err = curl.Parse(cmdPart[0])
	} else {
		// Multiple argv tokens were already shell-split by the user's shell — do NOT re-join/re-split!
		parsed, err = curl.ParseTokens(cmdPart)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return agent.ExitUsage
	}
	if asYAML {
		y, err := parsed.ToYAML(stepNm)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Print(y)
		return agent.ExitOK
	}
	if runNow {
		// Execute directly via httpclient so literal bodies starting with '@' never trigger local file reads!
		redactor := security.NewRedactor()
		security.LoadEnv(".", "", redactor)
		hdrs := make(http.Header)
		for k, v := range parsed.Headers {
			hdrs.Set(k, v)
			if security.IsSensitiveHeader(k) {
				redactor.RegisterHeaderSecrets(k, v)
			}
		}
		var bodyReader io.Reader
		if parsed.Body != "" {
			bodyReader = strings.NewReader(parsed.Body)
			trim := strings.TrimSpace(parsed.Body)
			if hdrs.Get("Content-Type") == "" && (strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[")) {
				hdrs.Set("Content-Type", "application/json")
			}
		}
		st, _ := store.Open("")
		client := httpclient.NewClient()
		var analysis *shrink.Analysis
		res, doErr := client.Do(context.Background(), httpclient.Request{
			Method:          parsed.Method,
			URL:             parsed.URL,
			Headers:         hdrs,
			Body:            bodyReader,
			BasicAuth:       parsed.BasicAuth,
			ProxyURL:        parsed.ProxyURL,
			FollowRedirects: true,
			Insecure:        parsed.Insecure,
		}, st, redactor, func(meta store.EntryMeta, body io.Reader) error {
			a, aErr := shrink.Analyze(meta, body, shrink.Options{MaxTokens: 400})
			analysis = a
			return aErr
		})
		if doErr != nil {
			fmt.Fprintln(os.Stderr, security.StripANSI(redactor.RedactString(doErr.Error())))
			return agent.ExitNetwork
		}
		out := redactor.RedactString(agent.FormatResponse(res.Meta, analysis, agent.FormatOptions{MaxTokens: 400}))
		if st != nil {
			st.RecordSavings(estimateRawResponseTokens(res.Meta), int64(shrink.EstimateTokens(out)))
		}
		fmt.Println(out)
		return agent.ExitOK
	}
	fmt.Println(parsed.ToPulseCommand())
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

func cmdRun(args []string) int {
	args = expandEqFlags(args)
	var (
		target    string
		envName   string
		onlyStep  string
		junitPath string
		failFast  bool
		verbose   bool
		jsonOut   bool
		insecure  bool
		maxTokens = 600
		vars      = make(map[string]string)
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
		case a == "--env" || a == "-e":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --env")
			}
			envName = v
		case a == "--only" || a == "--step":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			onlyStep = v
		case a == "--junit":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --junit")
			}
			junitPath = v
		case a == "--fail-fast":
			failFast = true
		case a == "--verbose" || a == "-v":
			verbose = true
		case a == "--json":
			jsonOut = true
		case a == "-k" || a == "--insecure":
			insecure = true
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
		case a == "--var":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --var")
			}
			k, val, ok := strings.Cut(v, "=")
			if !ok {
				return usageErr("invalid --var (want key=val): " + v)
			}
			vars[k] = val
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag: " + a)
		default:
			if target != "" {
				return usageErr("unexpected extra argument: " + a)
			}
			target = a
		}
	}

	var files []string
	if target == "" {
		files = collection.Discover(".")
		if len(files) == 0 {
			return usageErr("no collection file specified and none discovered (create pulse.yaml or pass path)")
		}
	} else {
		info, err := os.Stat(target)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return agent.ExitUsage
		}
		if info.IsDir() {
			files = collection.Discover(target)
			if len(files) == 0 {
				return usageErr("no collection YAML files found in " + target)
			}
		} else {
			files = []string{target}
		}
	}

	st, _ := store.Open("")
	client := httpclient.NewClient()
	anyFailed := false
	var allReports []*collection.RunReport
	for _, f := range files {
		col, err := collection.Load(f)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return agent.ExitUsage
		}
		rep, err := collection.Run(context.Background(), col, client, st, collection.RunOptions{
			Env:      envName,
			Only:     onlyStep,
			FailFast: failFast,
			Vars:     vars,
			Insecure: insecure,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return agent.ExitNetwork
		}
		allReports = append(allReports, rep)
		if !(jsonOut && len(files) > 1) {
			repOut := agent.FormatRunReport(rep, verbose, agent.FormatOptions{
				MaxTokens: maxTokens,
				JSONOut:   jsonOut,
			})
			if st != nil {
				var rawSum int64
				for _, step := range rep.Steps {
					rawSum += estimateRawResponseTokens(step.Meta)
				}
				st.RecordSavings(rawSum, int64(shrink.EstimateTokens(repOut)))
			}
			fmt.Println(repOut)
		}
		if rep.Failed > 0 {
			anyFailed = true
			if failFast {
				break
			}
		}
	}
	if junitPath != "" {
		if err := collection.WriteJUnit(junitPath, allReports); err != nil {
			fmt.Fprintf(os.Stderr, "junit write failed: %v\n", err)
			return 1
		}
	}
	if jsonOut && len(files) > 1 {
		b, _ := json.Marshal(allReports)
		fmt.Println(string(b))
	}
	if anyFailed {
		return agent.ExitAssert
	}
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

func cmdImportPostman(args []string) int {
	args = expandEqFlags(args)
	var (
		colPath string
		envPath string
		outPath string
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
		switch a {
		case "-o", "--output":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			outPath = v
		case "--env-file", "-e":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			envPath = v
		default:
			if strings.HasPrefix(a, "-") {
				return usageErr("unknown flag: " + a)
			}
			if colPath != "" {
				return usageErr("unexpected extra argument: " + a)
			}
			colPath = a
		}
	}
	if colPath == "" {
		return usageErr("usage: pulse import-postman <collection.postman_collection.json> [--env-file env.json] [-o out.pulse.yaml]")
	}
	col, err := postman.ImportFile(colPath, envPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return agent.ExitUsage
	}
	y, err := postman.ToYAML(col)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if outPath != "" {
		if err := os.WriteFile(outPath, []byte(y), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("imported %d requests from Postman into %s\n", len(col.Requests), outPath)
		return agent.ExitOK
	}
	fmt.Print(y)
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

func cmdHook(args []string) int {
	if len(args) == 0 {
		return usageErr("usage: pulse hook <status|install|uninstall|check> [claude|cursor|all]")
	}
	sub := strings.ToLower(args[0])
	switch sub {
	case "check":
		raw, _ := io.ReadAll(io.LimitReader(os.Stdin, 1024*1024))
		res := hook.CheckPayload(raw)
		if !res.Blocked {
			return agent.ExitOK
		}
		if res.ClientKind == "cursor" {
			fmt.Println(hook.FormatCursorDeny(res))
		} else {
			fmt.Fprintln(os.Stderr, res.Message)
		}
		return 2

	case "status":
		targets := hook.DetectTargets("")
		for _, t := range targets {
			state := "not configured"
			if t.Installed {
				state = "installed (" + t.Command + ")"
			}
			fmt.Printf("  %-10s %-14s %s  [%s]\n", t.ID, t.Name, state, t.ConfigPath)
		}
		return agent.ExitOK

	case "install":
		if len(args) < 2 {
			return usageErr("usage: pulse hook install <claude|cursor|all>")
		}
		want := strings.ToLower(args[1])
		binPath := mcp.PulseBinaryPath()
		targets := hook.DetectTargets("")
		matched := false
		for _, t := range targets {
			if want == "all" || t.ID == want {
				matched = true
				if err := hook.Install(t, binPath); err != nil {
					fmt.Fprintf(os.Stderr, "hook install %s failed: %v\n", t.ID, err)
					return 1
				}
				fmt.Printf("installed curl->pulse hook in %s (%s)\n", t.Name, t.ConfigPath)
			}
		}
		if !matched {
			return usageErr("unknown hook target " + want + " (use: claude, cursor, all)")
		}
		return agent.ExitOK

	case "uninstall", "remove":
		if len(args) < 2 {
			return usageErr("usage: pulse hook uninstall <claude|cursor|all>")
		}
		want := strings.ToLower(args[1])
		targets := hook.DetectTargets("")
		matched := false
		for _, t := range targets {
			if want == "all" || t.ID == want {
				matched = true
				if err := hook.Uninstall(t); err != nil {
					fmt.Fprintf(os.Stderr, "hook uninstall %s failed: %v\n", t.ID, err)
					return 1
				}
				fmt.Printf("removed curl->pulse hook from %s (%s)\n", t.Name, t.ConfigPath)
			}
		}
		if !matched {
			return usageErr("unknown hook target " + want + " (use: claude, cursor, all)")
		}
		return agent.ExitOK

	default:
		return usageErr("unknown hook subcommand: " + args[0] + " (use: status, install, uninstall, check)")
	}
}

func cmdImportHAR(args []string) int {
	args = expandEqFlags(args)
	var (
		harPath    string
		outPath    string
		includeAll bool
		hostFilter string
		name       string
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
		case a == "-o" || a == "--output":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			outPath = v
		case a == "--all":
			includeAll = true
		case a == "--host":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --host")
			}
			hostFilter = v
		case a == "--name":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --name")
			}
			name = v
		case strings.HasPrefix(a, "-"):
			return usageErr("unknown flag for import-har: " + a)
		default:
			if harPath != "" {
				return usageErr("unexpected extra argument: " + a)
			}
			harPath = a
		}
	}
	if harPath == "" {
		return usageErr("usage: pulse import-har <session.har> [-o pulse.yaml] [--host api.example.com] [--all]")
	}
	res, err := har.ImportFile(harPath, har.Options{
		IncludeAll: includeAll,
		HostFilter: hostFilter,
		Name:       name,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return agent.ExitUsage
	}
	y, err := har.MarshalYAML(res.Collection)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if outPath == "" || outPath == "-" {
		fmt.Print(string(y))
		return agent.ExitOK
	}
	if err := os.WriteFile(outPath, y, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("imported %d requests (%d filtered) -> %s", res.Imported, res.Skipped, outPath)
	if len(res.RedactedVars) > 0 {
		fmt.Printf(" (masked secrets: %s)", strings.Join(res.RedactedVars, ", "))
	}
	fmt.Println()
	return agent.ExitOK
}

func cmdDNS(args []string) int {
	args = expandEqFlags(args)
	var (
		domain  string
		server  string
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
		return usageErr("usage: pulse dns <domain> [--server 1.1.1.1] [--json]")
	}
	res, err := httpclient.LookupDNS(context.Background(), domain, server)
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

func cmdCompletion(args []string) int {
	if len(args) != 1 {
		return usageErr("usage: pulse completion <zsh|bash|fish>")
	}
	script, err := completionScript(args[0])
	if err != nil {
		return usageErr(err.Error())
	}
	fmt.Print(script)
	return agent.ExitOK
}

func cmdUpdate(args []string) int {
	var (
		checkOnly bool
		force     bool
		jsonOut   bool
	)
	for _, a := range args {
		switch a {
		case "--check":
			checkOnly = true
		case "--force", "-f":
			force = true
		case "--json":
			jsonOut = true
		default:
			return usageErr("unknown flag for update: " + a + " (use: --check, --force, --json)")
		}
	}
	res, err := update.Run(context.Background(), update.Options{
		CurrentVersion: version,
		CheckOnly:      checkOnly,
		Force:          force,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "update error:", err)
		return agent.ExitNetwork
	}
	if jsonOut {
		b, _ := json.Marshal(res)
		fmt.Println(string(b))
		return agent.ExitOK
	}
	switch {
	case res.UpToDate && !res.Updated:
		fmt.Printf("pulse v%s is already up to date\n", res.CurrentVersion)
	case checkOnly:
		fmt.Printf("update available: v%s -> v%s (run: pulse update)\n", res.CurrentVersion, res.LatestVersion)
	default:
		fmt.Printf("updated pulse v%s -> v%s (%s)\n", res.CurrentVersion, res.LatestVersion, res.BinaryPath)
	}
	return agent.ExitOK
}

func usageErr(msg string) int {
	fmt.Fprintln(os.Stderr, "error:", msg)
	return agent.ExitUsage
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func printHelp() {
	fmt.Printf(`Pulse %s — Fast, token-efficient API CLI, MCP server & TUI for AI agents and humans.

USAGE:
  pulse                         Open interactive TUI (in a terminal)
  pulse <method> <url> [flags]  Send HTTP request (get|post|put|patch|delete|head|options)
  pulse inspect [ref] [flags]   Inspect cached response offline (@last, @prev, r_xxxxxx)
  pulse diff [refA] [refB]      Semantic diff between two cached responses
  pulse run [file|dir] [flags]  Run YAML API test collection (--junit xml)
  pulse spec <file|url> [flags] Compact OpenAPI map | pulse spec gen <spec>
  pulse gql <url> [query]       Send GraphQL query or compact --introspect
  pulse ws <ws://url> [-m msg]  Send/receive WebSocket frames (RFC 6455)
  pulse load <url> [-n 50 -c 5] Fast concurrent latency & RPS check
  pulse watch <url> [-n 5 -i 1s] Live uncached API polling with per-tick diffs
  pulse dns <domain> [@1.1.1.1]  Compact DNS lookup (A/AAAA/CNAME/MX/NS/TXT)
  pulse from-curl "curl ..."    Convert/run curl command (--yaml, --run)
  pulse import-postman <file>   Convert Postman v2.x JSON collection to YAML
  pulse import-har <file.har>   Convert browser DevTools HAR to clean YAML
  pulse mcp [status|install]    Stdio MCP server & setup (7 AI clients)
  pulse hook [install|status]   Redirect agent curl calls to pulse (claude|cursor)
  pulse completion <zsh|bash|fish> Generate shell completion script
  pulse history [-n 15]         Show recent cached requests
  pulse cache [dir|clear]       Manage local response cache
  pulse update [--check]        Self-update pulse to the latest GitHub release
  pulse --help-agent            Ultra-compact cheatsheet for AI agents

REQUEST FLAGS:
  -H, --header "Key: Value"     Add header (repeatable)
  -q, --query key=val           Add URL-encoded query param (repeatable)
  -d, --data <str|@file|@->     Request body (or pipe via stdin)
  -j, --json-body <json>        JSON body (sets Content-Type: application/json)
  -F, --form key=val|k=@file    Multipart form field / file upload
      --data-urlencode k=v      URL-encoded form body
  -u, --user user:pass          HTTP Basic Auth (auto-redacted)
  -o, --output <file>           Stream raw response body to file
  -b, -c, --cookies <file>      Load & persist cookies
      --retry <N>               Retry on 429/5xx/network with backoff
      --cert/--key/--cacert     Client mTLS certs & custom CA
      --proxy <url>             Explicit HTTP/HTTPS proxy
      --resolve host:port:ip    Override DNS resolution (keeps TLS SNI & Host)
      --dns-server <ip[:port]>  Custom DNS resolver (e.g. 1.1.1.1)
  -4, -6 / --http1.1            Force IPv4/IPv6 or HTTP/1.1
  -I, --head / --status-only    HEAD headers or numeric status code only
      --raw-body                Pipe raw response body to stdout without wrappers
      --unix-socket <path>      Connect via Unix domain socket (e.g. Docker API)
      --paginate [--max-pages]  Follow Link rel="next" or next_cursor
      --snapshot / --update-snapshot  Check or update JSON schema contract snapshot
      --pick <expr>             Select JSON path (e.g. .items[0:3].{id,name})
      --schema / --diff <ref>   Schema-only or semantic diff output
      --max-tokens <N>          Hard token budget (default: 400)
  -f, --fail                    Exit 4 on HTTP 4xx/5xx

EXIT CODES:
  0  Success   2  Usage/Validation   3  Network/TLS   4  HTTP 4xx/5xx   5  Assert/Drift failed
`, version)
}
