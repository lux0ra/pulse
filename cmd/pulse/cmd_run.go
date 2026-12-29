package main

import (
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
	"github.com/lux0ra/pulse/internal/curl"
	"github.com/lux0ra/pulse/internal/har"
	httpclient "github.com/lux0ra/pulse/internal/http"
	"github.com/lux0ra/pulse/internal/postman"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/shrink"
	"github.com/lux0ra/pulse/internal/spec"
	"github.com/lux0ra/pulse/internal/store"
)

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
		// Allow trailing --yaml / --run / --name after curl args (quoted or unquoted).
		if len(cmdPart) > 0 {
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
		var formFields []httpclient.FormField
		for _, ff := range parsed.FormFields {
			if k, v, ok := strings.Cut(ff, "="); ok {
				formFields = append(formFields, httpclient.FormField{Key: k, Value: v})
			}
		}
		resolveMap := make(map[string]string)
		for _, rs := range parsed.Resolve {
			if hp, dst, rErr := httpclient.ParseResolveSpec(rs); rErr == nil {
				resolveMap[hp] = dst
			}
		}
		connectToMap := make(map[string]string)
		for _, cs := range parsed.ConnectTo {
			if src, dst, cErr := httpclient.ParseConnectToSpec(cs); cErr == nil {
				connectToMap[src] = dst
			}
		}
		var timeoutDur, connTimeoutDur time.Duration
		if parsed.MaxTime != "" {
			timeoutDur, _ = parseDurationFlex(parsed.MaxTime)
		}
		if parsed.ConnectTimeout != "" {
			connTimeoutDur, _ = parseDurationFlex(parsed.ConnectTimeout)
		}
		st, _ := store.Open("")
		client := httpclient.NewClient()
		var analysis *shrink.Analysis
		res, doErr := client.Do(context.Background(), httpclient.Request{
			Method:          parsed.Method,
			URL:             parsed.URL,
			Headers:         hdrs,
			Body:            bodyReader,
			FormFields:      formFields,
			BasicAuth:       parsed.BasicAuth,
			ProxyURL:        parsed.ProxyURL,
			ProxyUser:       parsed.ProxyUser,
			CookieIn:        parsed.CookieIn,
			CookieOut:       parsed.CookieOut,
			Timeout:         timeoutDur,
			ConnectTimeout:  connTimeoutDur,
			CertFile:        parsed.CertFile,
			KeyFile:         parsed.KeyFile,
			CACertFile:      parsed.CACertFile,
			UnixSocket:      parsed.UnixSocket,
			OutputFile:      parsed.OutputFile,
			Resolve:         resolveMap,
			ConnectTo:       connectToMap,
			ForceHTTP1:      parsed.HTTP1,
			FollowRedirects: parsed.Follow,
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
		if parsed.Fail && res.Meta.StatusCode >= 400 {
			return agent.ExitHTTP
		}
		return agent.ExitOK
	}
	fmt.Println(parsed.ToPulseCommand())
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
