package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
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

type reqDataPart struct {
	value string
	mode  string // "normal", "raw", "binary"
}

func isHeaderFileArg(p string) bool {
	if p == "" {
		return false
	}
	if !strings.Contains(p, ":") {
		return true
	}
	// Windows drive-letter path like C:\headers.txt or D:/headers.txt
	if len(p) >= 3 && ((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	return false
}

func cmdRequest(defaultMethod string, args []string) int {
	const reqShortValFlags = "XHqdjuobcFmAwDeTxUrCK"
	// Expand short/eq flags before -K / --config so `-Kfile` and `-sK file` work,
	// then re-expand after loading config entries so flags inside config files are also normalized.
	args = expandShortFlags(expandEqFlags(args), reqShortValFlags)
	var cfgErr error
	args, cfgErr = expandConfigFlags(args)
	if cfgErr != nil {
		return usageErr(cfgErr.Error())
	}
	args = expandShortFlags(expandEqFlags(args), reqShortValFlags)
	var (
		method          = defaultMethod
		rawURL          string
		headers         = make(http.Header)
		removeHeaders   []string
		query           = make(url.Values)
		formFields      []httpclient.FormField
		dataParts       []reqDataPart
		urlEncodedParts []string
		forceGet        bool
		uploadFile      string
		basicAuth       string
		digestAuth      bool
		browserProfile  bool
		useNetrc        bool
		netrcFile       string
		outputFile      string
		remoteName      bool
		dumpHeaderFile  string
		writeOutFmt     string
		includeHeaders  bool
		silentMode      bool
		noRedact        bool
		cookieIn        string
		cookieOut       string
		certFile        string
		keyFile         string
		caCertFile      string
		proxyURL        string
		proxyUser       string
		noProxy         string
		unixSocket      string
		retries         int
		retryDelay      time.Duration
		paginate        bool
		maxPages        = 5
		cursorParam     = ""
		useSnapshot     bool
		snapshotKey     string
		updateSnapshot  bool
		timeout         = httpclient.DefaultTimeout
		timeoutSet      bool
		connectTimeout  time.Duration
		follow          = true
		locationTrusted = false
		post301         = false
		post302         = false
		post303         = false
		maxRedirs       = 0
		insecure        = false
		minTLS          uint16
		maxTLS          uint16
		forceHTTP1      = false
		h2Prior         = false
		ipVersion       = 0
		dnsServer       = ""
		resolveMap      = make(map[string]string)
		connectToMap    = make(map[string]string)
		rangeSpec       = ""
		resumeAt        int64
		resumeAuto      bool
		maxFileSize     int64
		limitRate       int64
		streamMode      bool
		maxEvents       int
		streamWait      time.Duration
		condRef         string
		maxTokens       = 400
		headerMode      = shrink.HeadersSignal
		schemaOnly      = false
		domMode         = false
		metaMode        = false
		extractMode     = ""
		linksMode       = false
		linksFilter     = ""
		formsMode       = false
		pickExpr        = ""
		diffRef         = ""
		rawOut          = false
		rawBodyOnly     = false
		statusOnly      = false
		traceOut        = false
		jsonOut         = false
		failHTTP        = false
		noCache         = false
		envName         = ""
		cliVars         = make(map[string]string)
		afterDashDash   = false
	)

	for i := 0; i < len(args); i++ {
		a := args[i]
		if afterDashDash {
			if rawURL == "" {
				rawURL = a
			} else {
				return usageErr("unexpected extra argument: " + a)
			}
			continue
		}
		if a == "--" {
			afterDashDash = true
			continue
		}
		nextVal := func() (string, bool) {
			if i+1 < len(args) {
				i++
				return args[i], true
			}
			return "", false
		}
		switch {
		case a == "-X" || a == "--method" || a == "--request":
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
			if strings.HasPrefix(v, "@") && isHeaderFileArg(v[1:]) {
				hBytes, rErr := readBoundedFile(v[1:], 1024*1024)
				if rErr != nil {
					return usageErr("read headers file " + v[1:] + ": " + rErr.Error())
				}
				for _, line := range strings.Split(string(hBytes), "\n") {
					line = strings.TrimSpace(line)
					if line == "" || strings.HasPrefix(line, "#") {
						continue
					}
					if k, val, ok := strings.Cut(line, ":"); ok {
						ck := strings.TrimSpace(k)
						cv := strings.TrimSpace(val)
						if cv == "" {
							headers.Del(ck)
							removeHeaders = append(removeHeaders, ck)
						} else {
							headers.Add(ck, cv)
						}
					}
				}
				continue
			}
			if k, val, ok := strings.Cut(v, ":"); ok {
				ck := strings.TrimSpace(k)
				cv := strings.TrimSpace(val)
				if cv == "" {
					headers.Del(ck)
					removeHeaders = append(removeHeaders, ck)
				} else {
					headers.Add(ck, cv)
				}
			} else if strings.HasSuffix(strings.TrimSpace(v), ";") {
				// curl syntax `-H "X-Empty;"` sends an empty header
				ck := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), ";"))
				headers.Add(ck, "")
			} else {
				return usageErr("invalid header (want 'Key: Value'): " + v)
			}
		case a == "--url":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --url")
			}
			rawURL = v
		case a == "--oauth2-bearer":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --oauth2-bearer")
			}
			headers.Set("Authorization", "Bearer "+v)
		case a == "--digest":
			digestAuth = true
		case a == "--browser":
			browserProfile = true
		case a == "--profile":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --profile")
			}
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "chrome", "browser":
				browserProfile = true
			default:
				return usageErr("unknown --profile (use: chrome): " + v)
			}
		case a == "-A" || a == "--user-agent":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			headers.Set("User-Agent", v)
		case a == "-e" || a == "--referer":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			headers.Set("Referer", v)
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
		case a == "-d" || a == "--data" || a == "--body" || a == "--data-ascii":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			dataParts = append(dataParts, reqDataPart{value: v, mode: "normal"})
			if method == "" {
				method = http.MethodPost
			}
		case a == "--data-raw":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --data-raw")
			}
			dataParts = append(dataParts, reqDataPart{value: v, mode: "raw"})
			if method == "" {
				method = http.MethodPost
			}
		case a == "--data-binary":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --data-binary")
			}
			dataParts = append(dataParts, reqDataPart{value: v, mode: "binary"})
			if method == "" {
				method = http.MethodPost
			}
		case a == "--data-urlencode":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --data-urlencode")
			}
			urlEncodedParts = append(urlEncodedParts, v)
			if method == "" {
				method = http.MethodPost
			}
		case a == "-G" || a == "--get":
			forceGet = true
		case a == "-j" || a == "--json-body":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			dataParts = append(dataParts, reqDataPart{value: v, mode: "normal"})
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
		case a == "-T" || a == "--upload-file":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			uploadFile = v
			if method == "" {
				method = http.MethodPut
			}
		case a == "-u" || a == "--user":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			basicAuth = v
		case a == "-n" || a == "--netrc" || a == "--netrc-optional":
			useNetrc = true
		case a == "--netrc-file":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --netrc-file")
			}
			useNetrc = true
			netrcFile = v
		case a == "-o" || a == "--output":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			outputFile = v
		case a == "-O" || a == "--remote-name":
			remoteName = true
		case a == "-D" || a == "--dump-header":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			dumpHeaderFile = v
		case a == "-w" || a == "--write-out":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			writeOutFmt = v
		case a == "-i" || a == "--include":
			includeHeaders = true
			headerMode = shrink.HeadersAll
		case a == "-s" || a == "--silent":
			silentMode = true
		case a == "-S" || a == "--show-error" || a == "--compressed":
			// curl compatibility no-ops (Pulse already shows errors & auto-decompresses gzip/deflate)
		case a == "--no-redact":
			noRedact = true
		case a == "-b" || a == "--cookie":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			cookieIn = v
		case a == "-c" || a == "--cookie-jar":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			cookieOut = v
		case a == "--cookies":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --cookies")
			}
			cookieIn = v
			cookieOut = v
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
		case a == "-x" || a == "--proxy":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			proxyURL = v
		case a == "--socks5":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --socks5")
			}
			proxyURL = "socks5://" + strings.TrimPrefix(v, "socks5://")
		case a == "--socks5-hostname":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --socks5-hostname")
			}
			proxyURL = "socks5h://" + strings.TrimPrefix(v, "socks5h://")
		case a == "-U" || a == "--proxy-user":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			proxyUser = v
		case a == "--noproxy":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --noproxy")
			}
			noProxy = v
		case a == "--unix-socket":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --unix-socket")
			}
			unixSocket = v
		case a == "-r" || a == "--range":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			rangeSpec = v
		case a == "-C" || a == "--continue-at":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			if v == "-" {
				resumeAuto = true
			} else {
				off, err := strconv.ParseInt(v, 10, 64)
				if err != nil || off < 0 {
					return usageErr("invalid --continue-at: " + v)
				}
				resumeAt = off
			}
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
		case a == "--retry-delay":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --retry-delay")
			}
			d, err := parseDurationFlex(v)
			if err != nil {
				return usageErr("invalid --retry-delay: " + err.Error())
			}
			retryDelay = d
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
		case a == "--cursor-param":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --cursor-param")
			}
			cursorParam = v
		case a == "--snapshot":
			useSnapshot = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && !strings.Contains(args[i+1], "://") {
				if rawURL != "" {
					i++
					snapshotKey = args[i]
				}
			}
		case a == "--update-snapshot":
			useSnapshot = true
			updateSnapshot = true
		case a == "-L" || a == "--follow" || a == "--location":
			follow = true
		case a == "--follow-redirects":
			if i+1 < len(args) {
				lv := strings.ToLower(args[i+1])
				if lv == "true" || lv == "1" {
					follow = true
					i++
					continue
				}
				if lv == "false" || lv == "0" {
					follow = false
					i++
					continue
				}
			}
			follow = true
		case a == "--no-follow" || a == "--no-redirect" || a == "--no-redirects":
			follow = false
		case a == "--location-trusted":
			follow = true
			locationTrusted = true
		case a == "--post301":
			post301 = true
		case a == "--post302":
			post302 = true
		case a == "--post303":
			post303 = true
		case a == "-k" || a == "--insecure":
			insecure = true
		case a == "--tlsv1.2":
			minTLS = tls.VersionTLS12
		case a == "--tlsv1.3":
			minTLS = tls.VersionTLS13
		case a == "--tls-max":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --tls-max")
			}
			switch v {
			case "1.2":
				maxTLS = tls.VersionTLS12
			case "1.3":
				maxTLS = tls.VersionTLS13
			default:
				return usageErr("invalid --tls-max (want 1.2 or 1.3): " + v)
			}
		case a == "--timeout" || a == "-m" || a == "--max-time":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for " + a)
			}
			d, err := parseDurationFlex(v)
			if err != nil {
				return usageErr("invalid " + a + ": " + err.Error())
			}
			timeout = d
			timeoutSet = true
		case a == "--connect-timeout":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --connect-timeout")
			}
			d, err := parseDurationFlex(v)
			if err != nil {
				return usageErr("invalid --connect-timeout: " + err.Error())
			}
			connectTimeout = d
		case a == "--max-filesize":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --max-filesize")
			}
			sz, err := parseByteSize(v)
			if err != nil || sz <= 0 {
				return usageErr("invalid --max-filesize: " + v)
			}
			maxFileSize = sz
		case a == "--limit-rate":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --limit-rate")
			}
			sz, err := parseByteSize(v)
			if err != nil || sz <= 0 {
				return usageErr("invalid --limit-rate: " + v)
			}
			limitRate = sz
		case a == "-N" || a == "--no-buffer" || a == "--stream":
			streamMode = true
			if maxEvents == 0 {
				maxEvents = 20
			}
		case a == "--max-events":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --max-events")
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return usageErr("invalid --max-events: " + v)
			}
			streamMode = true
			maxEvents = n
		case a == "--wait":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --wait")
			}
			d, err := parseDurationFlex(v)
			if err != nil {
				return usageErr("invalid --wait: " + err.Error())
			}
			streamWait = d
		case a == "--if-modified" || a == "--etag":
			if i+1 < len(args) && isCacheRefToken(args[i+1]) {
				i++
				condRef = args[i]
			} else {
				condRef = "@last"
			}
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
		case a == "--schema":
			schemaOnly = true
		case a == "--dom":
			domMode = true
		case a == "--meta":
			metaMode = true
		case a == "--spa":
			extractMode = "auto"
		case a == "--extract":
			if i+1 < len(args) && isExtractModeToken(args[i+1]) {
				i++
				extractMode = args[i]
			} else {
				extractMode = "auto"
			}
		case a == "--links":
			linksMode = true
		case a == "--internal":
			linksMode = true
			linksFilter = "internal"
		case a == "--external":
			linksMode = true
			linksFilter = "external"
		case a == "--forms":
			formsMode = true
		case a == "--pick":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --pick")
			}
			pickExpr = v
		case a == "--diff":
			if i+1 < len(args) && isCacheRefToken(args[i+1]) {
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
		case a == "--http2":
			// HTTP/2 is enabled by default via ALPN.
		case a == "--http2-prior-knowledge":
			h2Prior = true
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
		case a == "--connect-to":
			v, ok := nextVal()
			if !ok {
				return usageErr("missing value for --connect-to (want host1:port1:host2:port2)")
			}
			src, dst, err := httpclient.ParseConnectToSpec(v)
			if err != nil {
				return usageErr(err.Error())
			}
			connectToMap[src] = dst
		case a == "-v" || a == "--trace":
			traceOut = true
		case a == "--json":
			jsonOut = true
		case a == "--fail" || a == "-f" || a == "--fail-with-body":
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
	if forceGet {
		method = http.MethodGet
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
	if useNetrc && basicAuth == "" {
		uTmp := rawURL
		if !strings.Contains(uTmp, "://") {
			uTmp = "https://" + uTmp
		}
		if pu, err := url.Parse(uTmp); err == nil && pu.Hostname() != "" {
			if nu, np, ok := httpclient.LookupNetrc(netrcFile, pu.Hostname()); ok {
				basicAuth = nu + ":" + np
			}
		}
	}
	if remoteName && outputFile == "" {
		uTmp := rawURL
		if !strings.Contains(uTmp, "://") {
			uTmp = "https://" + uTmp
		}
		if pu, err := url.Parse(uTmp); err == nil {
			base := path.Base(pu.Path)
			if base == "" || base == "/" || base == "." {
				base = "index.html"
			}
			outputFile = filepath.Base(base)
		}
	}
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
	for i := range formFields {
		formFields[i].Value = collection.Interpolate(formFields[i].Value, vars)
	}

	var (
		bodyReader io.Reader
		bodyFile   *os.File
	)
	defer func() {
		if bodyFile != nil {
			_ = bodyFile.Close()
		}
	}()

	if uploadFile != "" {
		if uploadFile == "-" {
			bodyReader = os.Stdin
		} else {
			f, err := os.Open(uploadFile)
			if err != nil {
				fmt.Fprintln(os.Stderr, "open upload file:", err)
				return agent.ExitUsage
			}
			bodyFile = f
			bodyReader = f
		}
	} else if len(dataParts) > 0 || len(urlEncodedParts) > 0 {
		// Handle single streaming `@file` or `@-` cleanly in O(1) RAM when not converting to query via -G.
		if !forceGet && len(dataParts) == 1 && len(urlEncodedParts) == 0 && dataParts[0].mode != "raw" && (dataParts[0].value == "@-" || (dataParts[0].mode == "normal" && dataParts[0].value == "-")) {
			const maxStdinBody = 32 * 1024 * 1024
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
			if dataParts[0].mode != "binary" && headers.Get("Content-Type") == "" && (bytes.HasPrefix(trim, []byte("{")) || bytes.HasPrefix(trim, []byte("["))) {
				headers.Set("Content-Type", "application/json")
			}
		} else if !forceGet && len(dataParts) == 1 && len(urlEncodedParts) == 0 && dataParts[0].mode != "raw" && strings.HasPrefix(dataParts[0].value, "@") && len(dataParts[0].value) > 1 {
			filePath := dataParts[0].value[1:]
			f, err := os.Open(filePath)
			if err != nil {
				fmt.Fprintln(os.Stderr, "read body file:", err)
				return agent.ExitUsage
			}
			bodyFile = f
			// Sniff first 512 bytes for JSON Content-Type without loading entire file into RAM.
			var sniff [512]byte
			n, _ := f.Read(sniff[:])
			if _, sErr := f.Seek(0, io.SeekStart); sErr != nil {
				bodyReader = io.MultiReader(bytes.NewReader(sniff[:n]), f)
			} else {
				bodyReader = f
			}
			if dataParts[0].mode != "binary" && headers.Get("Content-Type") == "" {
				trim := bytes.TrimSpace(sniff[:n])
				if bytes.HasPrefix(trim, []byte("{")) || bytes.HasPrefix(trim, []byte("[")) {
					headers.Set("Content-Type", "application/json")
				}
			}
		} else {
			const maxPartBytes = 32 * 1024 * 1024
			var combined []string
			for _, part := range dataParts {
				if part.mode != "raw" && (part.value == "@-" || (part.mode == "normal" && part.value == "-")) {
					b, err := io.ReadAll(io.LimitReader(os.Stdin, maxPartBytes+1))
					if err != nil {
						fmt.Fprintln(os.Stderr, "read stdin:", err)
						return agent.ExitUsage
					}
					if len(b) > maxPartBytes {
						fmt.Fprintln(os.Stderr, "stdin body exceeds 32MB limit")
						return agent.ExitUsage
					}
					combined = append(combined, string(b))
				} else if part.mode != "raw" && strings.HasPrefix(part.value, "@") && len(part.value) > 1 {
					b, err := readBoundedFile(part.value[1:], maxPartBytes)
					if err != nil {
						fmt.Fprintln(os.Stderr, "read body file:", err)
						return agent.ExitUsage
					}
					combined = append(combined, string(b))
				} else if part.mode == "raw" || part.mode == "binary" {
					combined = append(combined, part.value)
				} else {
					combined = append(combined, collection.Interpolate(part.value, vars))
				}
			}
			for _, uep := range urlEncodedParts {
				enc, err := encodeDataURLEncode(collection.Interpolate(uep, vars))
				if err != nil {
					fmt.Fprintln(os.Stderr, err)
					return agent.ExitUsage
				}
				combined = append(combined, enc)
			}
			joined := strings.Join(combined, "&")
			if forceGet {
				// -G/--get appends -d / --data-urlencode to URL query string instead of request body.
				if strings.Contains(rawURL, "?") {
					rawURL += "&" + joined
				} else {
					rawURL += "?" + joined
				}
			} else {
				bodyReader = strings.NewReader(joined)
				trim := strings.TrimSpace(joined)
				if headers.Get("Content-Type") == "" {
					if strings.HasPrefix(trim, "{") || strings.HasPrefix(trim, "[") {
						headers.Set("Content-Type", "application/json")
					} else if len(urlEncodedParts) > 0 || len(dataParts) > 1 || (strings.Contains(trim, "=") && !strings.ContainsAny(trim, "\n<")) {
						headers.Set("Content-Type", "application/x-www-form-urlencoded")
					}
				}
			}
		}
	}

	var st *store.Store
	if !noCache {
		if opened, err := store.Open(""); err == nil {
			st = opened
		}
	}

	// Conditional request (--if-modified / --etag): pull ETag / Last-Modified from cached ref.
	if condRef != "" {
		readSt := st
		if readSt == nil {
			if opened, err := store.Open(""); err == nil {
				readSt = opened
			}
		}
		if readSt == nil {
			return usageErr("--if-modified/--etag requires cache")
		}
		cm, err := readSt.Resolve(condRef)
		if err != nil {
			fmt.Fprintln(os.Stderr, "conditional ref error:", err)
			return agent.ExitUsage
		}
		if etag := cm.Headers.Get("ETag"); etag != "" && headers.Get("If-None-Match") == "" {
			headers.Set("If-None-Match", etag)
		}
		if lm := cm.Headers.Get("Last-Modified"); lm != "" && headers.Get("If-Modified-Since") == "" {
			headers.Set("If-Modified-Since", lm)
		}
	}
	if streamMode && streamWait > 0 {
		timeout = streamWait
	} else if streamMode && !timeoutSet {
		timeout = 8 * time.Second
	}

	reqObj := httpclient.Request{
		Method:              method,
		URL:                 rawURL,
		Query:               query,
		Headers:             headers,
		RemoveHeaders:       removeHeaders,
		Body:                bodyReader,
		FormFields:          formFields,
		BasicAuth:           basicAuth,
		DigestAuth:          digestAuth,
		BrowserProfile:      browserProfile,
		Timeout:             timeout,
		ConnectTimeout:      connectTimeout,
		FollowRedirects:     follow,
		LocationTrusted:     locationTrusted,
		Post301:             post301,
		Post302:             post302,
		Post303:             post303,
		MaxRedirects:        maxRedirs,
		Insecure:            insecure,
		MinTLSVersion:       minTLS,
		MaxTLSVersion:       maxTLS,
		ForceHTTP1:          forceHTTP1,
		HTTP2PriorKnowledge: h2Prior,
		IPVersion:           ipVersion,
		DNSServer:           dnsServer,
		Resolve:             resolveMap,
		ConnectTo:           connectToMap,
		CertFile:            certFile,
		KeyFile:             keyFile,
		CACertFile:          caCertFile,
		ProxyURL:            proxyURL,
		ProxyUser:           proxyUser,
		NoProxy:             noProxy,
		UnixSocket:          unixSocket,
		CookieIn:            cookieIn,
		CookieOut:           cookieOut,
		Retries:             retries,
		RetryDelay:          retryDelay,
		OutputFile:          outputFile,
		Range:               rangeSpec,
		ResumeAt:            resumeAt,
		ResumeAuto:          resumeAuto,
		CursorParam:         cursorParam,
		MaxFileSize:         maxFileSize,
		LimitRateBytes:      limitRate,
		StopAfterConsumer:   streamMode,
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
		if statusOnly || (outputFile != "" && writeOutFmt != "") {
			_, _ = io.Copy(io.Discard, body)
			return nil
		}
		if rawBodyOnly {
			if failHTTP && meta.StatusCode >= 400 {
				_, _ = io.Copy(io.Discard, body)
				return nil
			}
			if includeHeaders {
				writeRawHeaders(os.Stdout, meta)
			}
			if noRedact {
				_, cErr := io.Copy(os.Stdout, body)
				return cErr
			}
			rw := redactor.NewRedactingWriter(os.Stdout)
			if _, cErr := io.Copy(rw, body); cErr != nil {
				return cErr
			}
			return rw.Close()
		}
		a, aErr := shrink.Analyze(meta, body, shrink.Options{
			MaxTokens:   maxTokens,
			HeaderMode:  headerMode,
			SchemaOnly:  schemaOnly,
			DOM:         domMode,
			Meta:        metaMode,
			Extract:     extractMode,
			Links:       linksMode,
			LinksFilter: linksFilter,
			Forms:       formsMode,
			MaxEvents:   maxEvents,
			Pick:        pickExpr,
			Raw:         rawOut,
		})
		analysis = a
		return aErr
	})
	if err != nil {
		if !silentMode {
			var reqErr *httpclient.RequestError
			if errors.As(err, &reqErr) {
				fmt.Fprintln(os.Stderr, security.StripANSI(redactor.RedactString(reqErr.Error())))
			} else {
				fmt.Fprintln(os.Stderr, "ERR_TRANSPORT:", security.StripANSI(redactor.RedactString(err.Error())))
			}
		}
		return agent.ExitNetwork
	}

	if dumpHeaderFile != "" {
		if dErr := dumpHeadersToFile(dumpHeaderFile, res.Meta); dErr != nil {
			fmt.Fprintln(os.Stderr, "dump headers:", dErr)
		}
	}

	if statusOnly {
		fmt.Println(res.Meta.StatusCode)
		if failHTTP && res.Meta.StatusCode >= 400 {
			return agent.ExitHTTP
		}
		return agent.ExitOK
	}
	if rawBodyOnly {
		if writeOutFmt != "" {
			fmt.Print(formatWriteOut(writeOutFmt, res))
		}
		if failHTTP && res.Meta.StatusCode >= 400 {
			return agent.ExitHTTP
		}
		return agent.ExitOK
	}
	if writeOutFmt != "" && outputFile != "" {
		fmt.Print(formatWriteOut(writeOutFmt, res))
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
	if outputFile != "" && outputFile != "-" {
		out += fmt.Sprintf("\nsaved: %s (%d bytes)", outputFile, res.Meta.BodySize)
	}
	redactedOut := redactor.RedactString(out)
	if st != nil {
		rawTok := estimateRawResponseTokens(res.Meta)
		outTok := int64(shrink.EstimateTokens(redactedOut))
		st.RecordSavings(rawTok, outTok)
	}
	fmt.Println(redactedOut)
	if writeOutFmt != "" {
		fmt.Print(formatWriteOut(writeOutFmt, res))
	}

	if failHTTP && res.Meta.StatusCode >= 400 {
		return agent.ExitHTTP
	}
	return agent.ExitOK
}

func isCacheRefToken(s string) bool {
	if s == "@last" || s == "@prev" || strings.HasPrefix(s, "@-") {
		return true
	}
	return strings.HasPrefix(s, "r_") && len(s) >= 8
}

func encodeDataURLEncode(spec string) (string, error) {
	if strings.HasPrefix(spec, "=") {
		return url.QueryEscape(spec[1:]), nil
	}
	if strings.HasPrefix(spec, "@") && len(spec) > 1 {
		b, err := os.ReadFile(spec[1:])
		if err != nil {
			return "", fmt.Errorf("read --data-urlencode file %s: %w", spec[1:], err)
		}
		return url.QueryEscape(string(b)), nil
	}
	if k, rest, ok := strings.Cut(spec, "@"); ok && k != "" && !strings.Contains(k, "=") {
		b, err := os.ReadFile(rest)
		if err != nil {
			return "", fmt.Errorf("read --data-urlencode file %s: %w", rest, err)
		}
		return k + "=" + url.QueryEscape(string(b)), nil
	}
	if k, v, ok := strings.Cut(spec, "="); ok {
		return k + "=" + url.QueryEscape(v), nil
	}
	return url.QueryEscape(spec), nil
}

func writeRawHeaders(w io.Writer, meta store.EntryMeta) {
	proto := "HTTP/1.1"
	if meta.Trace != nil && meta.Trace.Proto != "" {
		proto = meta.Trace.Proto
	}
	fmt.Fprintf(w, "%s %s\r\n", proto, meta.Status)
	keys := make([]string, 0, len(meta.Headers))
	for k := range meta.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range meta.Headers[k] {
			fmt.Fprintf(w, "%s: %s\r\n", k, v)
		}
	}
	fmt.Fprint(w, "\r\n")
}

func dumpHeadersToFile(path string, meta store.EntryMeta) error {
	var buf bytes.Buffer
	writeRawHeaders(&buf, meta)
	if path == "-" {
		_, err := os.Stdout.Write(buf.Bytes())
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

func formatWriteOut(tmpl string, res *httpclient.Result) string {
	m := res.Meta
	proto, remoteIP := "", ""
	numRedirs := 0
	if m.Trace != nil {
		proto = m.Trace.Proto
		remoteIP = m.Trace.RemoteAddr
		numRedirs = len(m.Trace.Redirects)
	}
	scheme := ""
	if u, err := url.Parse(m.URL); err == nil {
		scheme = u.Scheme
	}
	sec := func(ms int64) string { return fmt.Sprintf("%.6f", float64(ms)/1000.0) }
	vars := map[string]string{
		"http_code":          strconv.Itoa(m.StatusCode),
		"response_code":      strconv.Itoa(m.StatusCode),
		"time_namelookup":    sec(m.Timings.DNSMs),
		"time_connect":       sec(m.Timings.ConnectMs),
		"time_appconnect":    sec(m.Timings.TLSMs),
		"time_starttransfer": sec(m.Timings.TTFBMs),
		"time_total":         sec(m.Timings.TotalMs),
		"size_download":      strconv.FormatInt(m.BodySize, 10),
		"url_effective":      m.URL,
		"content_type":       m.ContentType,
		"num_redirects":      strconv.Itoa(numRedirs),
		"remote_ip":          remoteIP,
		"http_version":       proto,
		"scheme":             scheme,
		"method":             m.Method,
		"ref":                m.ID,
	}
	if strings.Contains(tmpl, "%{json}") {
		jb, _ := json.Marshal(vars)
		vars["json"] = string(jb)
	}
	out := tmpl
	out = strings.ReplaceAll(out, `\n`, "\n")
	out = strings.ReplaceAll(out, `\t`, "\t")
	out = strings.ReplaceAll(out, `\r`, "\r")
	for k, v := range vars {
		out = strings.ReplaceAll(out, "%{"+k+"}", v)
	}
	return out
}

func cmdBatch(args []string) int {
	args = expandEqFlags(args)
	type item struct {
		method string
		url    string
	}
	var (
		items      []item
		headers    = make(http.Header)
		timeout    = httpclient.DefaultTimeout
		insecure   bool
		jsonOut    bool
		basicAuth  string
		proxyURL   string
		dnsServer  string
		resolveMap = make(map[string]string)
		ipVersion  int
		forceHTTP1 bool
		certFile   string
		keyFile    string
		caCertFile string
		retries    int
	)
	for i := 0; i < len(args); i++ {
		a := args[i]
		nextV := func() (string, bool) {
			if i+1 < len(args) {
				i++
				return args[i], true
			}
			return "", false
		}
		switch {
		case a == "-H" || a == "--header":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for " + a)
			}
			k, val, ok := strings.Cut(v, ":")
			if !ok {
				return usageErr("invalid header (want 'Key: Value'): " + v)
			}
			headers.Add(strings.TrimSpace(k), strings.TrimSpace(val))
		case a == "--timeout" || a == "-m":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for " + a)
			}
			d, err := parseDurationFlex(v)
			if err != nil {
				return usageErr("invalid " + a + ": " + err.Error())
			}
			timeout = d
		case a == "-u" || a == "--user":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for " + a)
			}
			basicAuth = v
		case a == "-x" || a == "--proxy":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for " + a)
			}
			proxyURL = v
		case a == "--dns-server":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for --dns-server")
			}
			dnsServer = v
		case a == "--resolve":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for --resolve")
			}
			hp, dst, err := httpclient.ParseResolveSpec(v)
			if err != nil {
				return usageErr(err.Error())
			}
			resolveMap[hp] = dst
		case a == "--cert":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for --cert")
			}
			certFile = v
		case a == "--key":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for --key")
			}
			keyFile = v
		case a == "--cacert":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for --cacert")
			}
			caCertFile = v
		case a == "--retry":
			v, ok := nextV()
			if !ok {
				return usageErr("missing value for --retry")
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return usageErr("invalid --retry: " + v)
			}
			retries = n
		case a == "-4" || a == "--ipv4":
			ipVersion = 4
		case a == "-6" || a == "--ipv6":
			ipVersion = 6
		case a == "--http1.1":
			forceHTTP1 = true
		case a == "-k" || a == "--insecure":
			insecure = true
		case a == "--json":
			jsonOut = true
		case isHTTPMethodToken(a):
			v, ok := nextV()
			if !ok {
				return usageErr("missing URL after " + a)
			}
			items = append(items, item{method: strings.ToUpper(a), url: v})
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
				BasicAuth:       collection.Interpolate(basicAuth, vars),
				ProxyURL:        proxyURL,
				DNSServer:       dnsServer,
				Resolve:         resolveMap,
				IPVersion:       ipVersion,
				ForceHTTP1:      forceHTTP1,
				CertFile:        certFile,
				KeyFile:         keyFile,
				CACertFile:      caCertFile,
				Retries:         retries,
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
