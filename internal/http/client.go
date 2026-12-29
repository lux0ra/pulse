package httpclient

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
)

const (
	DefaultTimeout    = 30 * time.Second
	DefaultMaxBodyCap = 256 * 1024 * 1024 // 256 MB safety valve for disk streaming
	maxRetryBodyBytes = 4 * 1024 * 1024
)

// ErrorCode categorizes transport errors for deterministic agent handling.
type ErrorCode string

const (
	ErrNone        ErrorCode = ""
	ErrDNS         ErrorCode = "ERR_DNS"
	ErrConnRefused ErrorCode = "ERR_CONN_REFUSED"
	ErrTLS         ErrorCode = "ERR_TLS"
	ErrTimeout     ErrorCode = "ERR_TIMEOUT"
	ErrInvalidURL  ErrorCode = "ERR_INVALID_URL"
	ErrTransport   ErrorCode = "ERR_TRANSPORT"
)

// RequestError wraps a network or protocol error with a machine-readable ErrorCode.
type RequestError struct {
	Code ErrorCode
	Err  error
}

func (e *RequestError) Error() string {
	return fmt.Sprintf("%s: %v", e.Code, e.Err)
}

func (e *RequestError) Unwrap() error { return e.Err }

// FormField represents a single -F/--form field (text or @filepath upload).
type FormField struct {
	Key   string
	Value string // prefix "@" for file upload
}

// Request defines an outgoing HTTP request with full curl-parity options.
type Request struct {
	Method          string
	URL             string
	Query           url.Values
	Headers         http.Header
	Body            io.Reader
	BodyBytes       []byte // reusable body for --retry
	FormFields      []FormField
	BasicAuth       string // "user:pass"
	Timeout         time.Duration
	FollowRedirects bool
	MaxRedirects    int // 0 -> default 10 when FollowRedirects is true
	Insecure        bool
	ForceHTTP1      bool
	IPVersion       int               // 0=auto, 4=IPv4 only, 6=IPv6 only
	DNSServer       string            // custom DNS server (e.g. 1.1.1.1 or 8.8.8.8:53)
	Resolve         map[string]string // host:port -> ip:port overrides (--resolve)
	CertFile        string
	KeyFile         string
	CACertFile      string
	ProxyURL        string
	UnixSocket      string
	CookieFile      string // load/save cookies JSON file
	Retries         int
	RetryDelay      time.Duration
	OutputFile      string // stream raw response body directly to file (-o)
	MaxBodyBytes    int64
	// OnRawHeaders, if set, receives unredacted response headers (e.g. for collection secret extract).
	OnRawHeaders func(http.Header)
}

// Result contains the response metadata, cache handle, and optional stream consumer output.
type Result struct {
	Meta     store.EntryMeta
	FinalURL string // final effective URL after redirects (redacted in Meta.URL)
	Cached   bool
	CacheErr error
	Attempts int
}

// Client is a lightweight, streaming HTTP/1.1 + HTTP/2 client on Go stdlib.
type Client struct {
	transport *http.Transport
}

// NewClient constructs a pooled HTTP client.
func NewClient() *Client {
	return &Client{
		transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			DisableCompression:    false,
		},
	}
}

// CloseIdleConnections closes any idle pooled connections on the client's transport.
func (c *Client) CloseIdleConnections() {
	if c != nil && c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

// Do executes req (with optional retries, mTLS, Unix sockets, multipart, cookie jar, and -o output),
// streaming the response body through both the disk cache and consumer in O(1) memory.
func (c *Client) Do(
	ctx context.Context,
	req Request,
	st *store.Store,
	redactor *security.Redactor,
	consumer func(meta store.EntryMeta, body io.Reader) error,
) (*Result, error) {
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	rawURL := strings.TrimSpace(req.URL)
	if rawURL == "" {
		return nil, &RequestError{Code: ErrInvalidURL, Err: errors.New("empty URL")}
	}
	if !strings.Contains(rawURL, "://") {
		if req.UnixSocket != "" {
			rawURL = "http://localhost/" + strings.TrimLeft(rawURL, "/")
		} else {
			rawURL = "https://" + rawURL
		}
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, &RequestError{Code: ErrInvalidURL, Err: err}
	}
	if len(req.Query) > 0 {
		q := parsedURL.Query()
		for k, vals := range req.Query {
			for _, v := range vals {
				q.Add(k, v)
			}
		}
		parsedURL.RawQuery = q.Encode()
	}
	finalURL := parsedURL.String()

	// Register URL, proxy, and header secrets before any I/O so errors & cached bodies stay scrubbed.
	if redactor != nil {
		redactor.RegisterURLSecrets(finalURL)
		if req.ProxyURL != "" {
			redactor.RegisterURLSecrets(req.ProxyURL)
		}
		for k, vals := range req.Headers {
			if security.IsSensitiveHeader(k) {
				for _, v := range vals {
					redactor.RegisterHeaderSecrets(k, v)
				}
			}
		}
	}

	// Build multipart body if FormFields are set.
	var formContentType string
	if len(req.FormFields) > 0 {
		mpBytes, ct, mpErr := buildMultipart(req.FormFields)
		if mpErr != nil {
			return nil, &RequestError{Code: ErrInvalidURL, Err: mpErr}
		}
		req.BodyBytes = mpBytes
		formContentType = ct
		if method == http.MethodGet {
			method = http.MethodPost
		}
	}

	// If retries are requested and we only have an io.Reader, buffer up to 4MB (erroring if larger)
	// so retries never silently send a truncated or empty body.
	if req.Retries > 0 && req.Body != nil && len(req.BodyBytes) == 0 {
		buf, rErr := io.ReadAll(io.LimitReader(req.Body, maxRetryBodyBytes+1))
		if rErr != nil {
			return nil, &RequestError{Code: ErrTransport, Err: fmt.Errorf("read request body for retry: %w", rErr)}
		}
		if len(buf) > maxRetryBodyBytes {
			return nil, &RequestError{Code: ErrInvalidURL, Err: fmt.Errorf("request body exceeds 4MB retry buffer limit; disable --retry for huge uploads")}
		}
		req.BodyBytes = buf
	}

	tr, err := c.buildTransport(req)
	if err != nil {
		return nil, &RequestError{Code: ErrTLS, Err: err}
	}
	if tr != c.transport {
		defer tr.CloseIdleConnections()
	}

	hc := &http.Client{
		Transport: tr,
	}
	var (
		jar           *cookiejar.Jar
		cookieTracker *cookieStore
	)
	if req.CookieFile != "" {
		if j, err := cookiejar.New(nil); err == nil {
			jar = j
			cookieTracker = loadCookieFile(jar, req.CookieFile, redactor)
			hc.Jar = jar
		}
	}

	var (
		redirMu   sync.Mutex
		redirects []string
	)
	if !req.FollowRedirects {
		hc.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	} else {
		maxRedirs := req.MaxRedirects
		if maxRedirs <= 0 {
			maxRedirs = 10
		}
		hc.CheckRedirect = func(r *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirs {
				return fmt.Errorf("stopped after %d redirects", maxRedirs)
			}
			orig := via[0]
			prev := via[len(via)-1]

			// Strip ALL sensitive credentials on cross-origin redirect or HTTPS->HTTP downgrade.
			if !sameOrigin(orig.URL, r.URL) || (strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(r.URL.Scheme, "https")) {
				stripSensitiveHeaders(r.Header)
			}

			// Capture any Set-Cookie headers from redirect hops for cookie jar persistence.
			if cookieTracker != nil && r.Response != nil {
				cookieTracker.record(prev.URL, r.Response.Cookies())
			}

			code := 0
			if r.Response != nil {
				code = r.Response.StatusCode
			}
			redirMu.Lock()
			redirects = append(redirects, fmt.Sprintf("%d %s -> %s", code, redactor.RedactURL(prev.URL.String()), redactor.RedactURL(r.URL.String())))
			redirMu.Unlock()
			return nil
		}
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	maxAttempts := 1 + req.Retries
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	baseDelay := req.RetryDelay
	if baseDelay <= 0 {
		baseDelay = 400 * time.Millisecond
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		redirMu.Lock()
		redirects = redirects[:0]
		redirMu.Unlock()

		canRetry := attempt < maxAttempts
		res, retryAfter, retryable, respCookies, respFinalURL, err := c.doOnce(
			ctx, hc, method, finalURL, formContentType, timeout, req, canRetry, st, redactor, &redirMu, &redirects, consumer,
		)
		if err == nil {
			res.Attempts = attempt
			if cookieTracker != nil && req.CookieFile != "" {
				targetURL := parsedURL
				if respFinalURL != nil {
					targetURL = respFinalURL
				}
				cookieTracker.record(targetURL, respCookies)
				_ = cookieTracker.save(req.CookieFile)
			}
			return res, nil
		}
		lastErr = err
		if !retryable || !canRetry {
			return nil, err
		}
		shift := attempt - 1
		if shift > 6 {
			shift = 6
		}
		wait := baseDelay << uint(shift)
		if wait > 10*time.Second {
			wait = 10 * time.Second
		}
		if retryAfter > 0 && retryAfter < 30*time.Second {
			wait = retryAfter
		}
		select {
		case <-ctx.Done():
			return nil, classifyError(ctx.Err(), redactor)
		case <-time.After(wait):
		}
	}
	return nil, lastErr
}

func (c *Client) doOnce(
	parentCtx context.Context,
	hc *http.Client,
	method, finalURL, formContentType string,
	timeout time.Duration,
	req Request,
	canRetry bool,
	st *store.Store,
	redactor *security.Redactor,
	redirMu *sync.Mutex,
	redirects *[]string,
	consumer func(meta store.EntryMeta, body io.Reader) error,
) (*Result, time.Duration, bool, []*http.Cookie, *url.URL, error) {
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	var (
		traceMu    sync.Mutex
		tStart     = time.Now()
		tDNSStart  time.Time
		tConnStart time.Time
		tTLSStart  time.Time
		timings    store.Timings
		remoteAddr string
	)
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			traceMu.Lock()
			tDNSStart = time.Now()
			traceMu.Unlock()
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			traceMu.Lock()
			if !tDNSStart.IsZero() {
				timings.DNSMs = time.Since(tDNSStart).Milliseconds()
			}
			traceMu.Unlock()
		},
		ConnectStart: func(string, string) {
			traceMu.Lock()
			tConnStart = time.Now()
			traceMu.Unlock()
		},
		ConnectDone: func(string, string, error) {
			traceMu.Lock()
			if !tConnStart.IsZero() {
				timings.ConnectMs = time.Since(tConnStart).Milliseconds()
			}
			traceMu.Unlock()
		},
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				traceMu.Lock()
				remoteAddr = info.Conn.RemoteAddr().String()
				traceMu.Unlock()
			}
		},
		TLSHandshakeStart: func() {
			traceMu.Lock()
			tTLSStart = time.Now()
			traceMu.Unlock()
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			traceMu.Lock()
			if !tTLSStart.IsZero() {
				timings.TLSMs = time.Since(tTLSStart).Milliseconds()
			}
			traceMu.Unlock()
		},
		GotFirstResponseByte: func() {
			traceMu.Lock()
			timings.TTFBMs = time.Since(tStart).Milliseconds()
			traceMu.Unlock()
		},
	}

	var bodyReader io.Reader
	if len(req.BodyBytes) > 0 {
		bodyReader = bytes.NewReader(req.BodyBytes)
	} else if req.Body != nil {
		bodyReader = req.Body
	}

	httpReq, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, finalURL, bodyReader)
	if err != nil {
		return nil, 0, false, nil, nil, &RequestError{Code: ErrInvalidURL, Err: err}
	}
	for k, vals := range req.Headers {
		if strings.EqualFold(k, "Host") {
			if len(vals) > 0 && vals[0] != "" {
				httpReq.Host = vals[0]
			}
			continue
		}
		if strings.EqualFold(k, "Accept-Encoding") {
			if len(vals) > 0 {
				httpReq.Header.Set("Accept-Encoding", SanitizeAcceptEncoding(strings.Join(vals, ", ")))
			}
			continue
		}
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	if formContentType != "" {
		httpReq.Header.Set("Content-Type", formContentType)
	}
	if req.BasicAuth != "" {
		encoded := base64.StdEncoding.EncodeToString([]byte(req.BasicAuth))
		httpReq.Header.Set("Authorization", "Basic "+encoded)
		if redactor != nil {
			redactor.Register("BASIC_AUTH", encoded)
			if _, pass, ok := strings.Cut(req.BasicAuth, ":"); ok && len(pass) >= 6 {
				redactor.Register("BASIC_PASS", pass)
			}
		}
	}
	if httpReq.Header.Get("User-Agent") == "" {
		httpReq.Header.Set("User-Agent", "pulse/1.0")
	}
	if httpReq.Header.Get("Accept") == "" {
		httpReq.Header.Set("Accept", "*/*")
	}

	resp, err := hc.Do(httpReq)
	if err != nil {
		ce := classifyError(err, redactor)
		return nil, 0, isRetryableError(ce), nil, nil, ce
	}
	defer resp.Body.Close()

	// Retry on 429 or 502/503/504 ONLY if another attempt remains; on the final attempt
	// return the real HTTP response so callers see the status, headers, and error body.
	if canRetry && (resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode == http.StatusBadGateway ||
		resp.StatusCode == http.StatusServiceUnavailable ||
		resp.StatusCode == http.StatusGatewayTimeout) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		ra := parseRetryAfter(resp.Header.Get("Retry-After"))
		return nil, ra, true, nil, nil, fmt.Errorf("HTTP %d (retryable)", resp.StatusCode)
	}

	if req.OnRawHeaders != nil {
		req.OnRawHeaders(resp.Header.Clone())
	}

	respHeaders := resp.Header.Clone()
	var respBody io.Reader = resp.Body
	if !resp.Uncompressed {
		enc := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
		switch enc {
		case "gzip":
			br := bufio.NewReader(resp.Body)
			if peek, pErr := br.Peek(2); pErr == nil && len(peek) == 2 && peek[0] == 0x1f && peek[1] == 0x8b {
				if gz, gzErr := gzip.NewReader(br); gzErr == nil {
					defer gz.Close()
					respBody = gz
					respHeaders.Del("Content-Encoding")
				} else {
					respBody = br
				}
			} else {
				respBody = br
			}
		case "deflate":
			br := bufio.NewReader(resp.Body)
			if peek, pErr := br.Peek(2); pErr == nil && len(peek) == 2 {
				if zr, zErr := zlib.NewReader(br); zErr == nil {
					defer zr.Close()
					respBody = zr
					respHeaders.Del("Content-Encoding")
				} else {
					respBody = br
				}
			} else {
				respBody = br
			}
		}
	}

	maxCap := req.MaxBodyBytes
	if maxCap <= 0 {
		maxCap = DefaultMaxBodyCap
	}
	limReader := &countingLimitReader{r: respBody, limit: maxCap}

	traceMu.Lock()
	snapTimings := timings
	snapRemote := remoteAddr
	traceMu.Unlock()

	traceInfo := &store.TraceInfo{
		Proto:      resp.Proto,
		RemoteAddr: snapRemote,
	}
	if redirects != nil {
		redirMu.Lock()
		if len(*redirects) > 0 {
			traceInfo.Redirects = append([]string(nil), (*redirects)...)
		}
		redirMu.Unlock()
	}
	if resp.TLS != nil {
		traceInfo.TLSVersion = tlsVersionName(resp.TLS.Version)
		if len(resp.TLS.PeerCertificates) > 0 {
			cert := resp.TLS.PeerCertificates[0]
			traceInfo.TLSSubject = cert.Subject.CommonName
			traceInfo.TLSIssuer = cert.Issuer.CommonName
			traceInfo.TLSExpires = cert.NotAfter.UTC().Format("2006-01-02")
		}
	}

	effURL := finalURL
	var respFinalURL *url.URL
	if resp.Request != nil && resp.Request.URL != nil {
		respFinalURL = resp.Request.URL
		effURL = resp.Request.URL.String()
	}

	meta := store.EntryMeta{
		Timestamp:   time.Now().UTC(),
		Method:      method,
		URL:         redactor.RedactURL(finalURL),
		StatusCode:  resp.StatusCode,
		Status:      resp.Status,
		ContentType: resp.Header.Get("Content-Type"),
		Headers:     redactor.RedactHeaders(respHeaders),
		Timings:     snapTimings,
		Trace:       traceInfo,
	}

	var (
		ws           *store.WriteSession
		cacheErr     error
		outFile      *os.File
		streamReader io.Reader = limReader
	)

	if req.OutputFile != "" {
		f, fErr := os.OpenFile(req.OutputFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if fErr != nil {
			return nil, 0, false, nil, nil, fmt.Errorf("open output file: %w", fErr)
		}
		outFile = f
		streamReader = io.TeeReader(streamReader, outFile)
	}

	if st != nil {
		ws, cacheErr = st.BeginWrite(redactor)
		if cacheErr == nil {
			streamReader = io.TeeReader(streamReader, ws)
		}
	}

	cleanupOnErr := func() {
		if ws != nil {
			ws.Abort()
		}
		if outFile != nil {
			_ = outFile.Close()
			_ = os.Remove(req.OutputFile)
		}
	}

	if consumer != nil {
		if err := consumer(meta, streamReader); err != nil {
			cleanupOnErr()
			return nil, 0, false, nil, nil, err
		}
	}
	if _, copyErr := io.Copy(io.Discard, streamReader); copyErr != nil {
		cleanupOnErr()
		return nil, 0, false, nil, nil, classifyError(copyErr, redactor)
	}
	if outFile != nil {
		if err := outFile.Sync(); err != nil {
			cleanupOnErr()
			return nil, 0, false, nil, nil, fmt.Errorf("sync output file: %w", err)
		}
		if err := outFile.Close(); err != nil {
			if ws != nil {
				ws.Abort()
			}
			_ = os.Remove(req.OutputFile)
			return nil, 0, false, nil, nil, fmt.Errorf("close output file: %w", err)
		}
		outFile = nil
	}

	snapTimings.TotalMs = time.Since(tStart).Milliseconds()
	meta.Timings = snapTimings
	meta.BodySize = limReader.n
	meta.Truncated = limReader.exceeded

	res := &Result{Meta: meta, FinalURL: effURL, CacheErr: cacheErr}
	if ws != nil {
		committed, err := ws.Commit(meta)
		if err != nil {
			res.CacheErr = err
		} else {
			res.Meta = committed
			res.Cached = true
		}
	}
	return res, 0, false, resp.Cookies(), respFinalURL, nil
}

func sameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(canonicalHostPort(a), canonicalHostPort(b))
}

func canonicalHostPort(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return net.JoinHostPort(host, port)
}

func stripSensitiveHeaders(h http.Header) {
	for k := range h {
		if security.IsSensitiveHeader(k) {
			h.Del(k)
		}
	}
	h.Del("Authorization")
	h.Del("Proxy-Authorization")
	h.Del("Cookie")
}

func isRetryableError(err error) bool {
	var re *RequestError
	if errors.As(err, &re) {
		switch re.Code {
		case ErrTLS, ErrInvalidURL:
			return false
		}
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "stopped after 10 redirects") || strings.Contains(msg, "unsupported protocol scheme") {
		return false
	}
	return true
}

func (c *Client) buildTransport(req Request) (*http.Transport, error) {
	needClone := req.Insecure || req.CertFile != "" || req.CACertFile != "" || req.ProxyURL != "" ||
		req.UnixSocket != "" || req.ForceHTTP1 || req.IPVersion != 0 || req.DNSServer != "" || len(req.Resolve) > 0
	if !needClone {
		return c.transport, nil
	}
	tr := c.transport.Clone()

	if req.ForceHTTP1 {
		tr.ForceAttemptHTTP2 = false
		tr.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	}

	if req.ProxyURL != "" {
		pu, err := url.Parse(req.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL: %w", err)
		}
		tr.Proxy = http.ProxyURL(pu)
	}

	if req.UnixSocket != "" {
		sock := req.UnixSocket
		if req.ProxyURL == "" {
			tr.Proxy = nil // don't route Unix socket traffic through HTTP_PROXY
		}
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", sock)
		}
		tr.ForceAttemptHTTP2 = false
	} else if req.IPVersion != 0 || req.DNSServer != "" || len(req.Resolve) > 0 {
		dialer := &net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
			Resolver:  BuildResolver(req.DNSServer),
		}
		resolveMap := req.Resolve
		ipVer := req.IPVersion
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if len(resolveMap) > 0 {
				if h, p, err := net.SplitHostPort(addr); err == nil {
					if override, ok := resolveMap[net.JoinHostPort(strings.ToLower(h), p)]; ok {
						addr = override
					}
				}
			}
			if ipVer == 4 {
				network = "tcp4"
			} else if ipVer == 6 {
				network = "tcp6"
			}
			return dialer.DialContext(ctx, network, addr)
		}
	}

	if req.Insecure || req.CertFile != "" || req.CACertFile != "" {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: req.Insecure, //nolint:gosec // explicit --insecure flag
		}
		if req.CertFile != "" {
			keyFile := req.KeyFile
			if keyFile == "" {
				keyFile = req.CertFile
			}
			cert, err := tls.LoadX509KeyPair(req.CertFile, keyFile)
			if err != nil {
				return nil, fmt.Errorf("load client cert/key: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}
		if req.CACertFile != "" {
			pemData, err := os.ReadFile(req.CACertFile)
			if err != nil {
				return nil, fmt.Errorf("read cacert: %w", err)
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pemData) {
				return nil, errors.New("no valid PEM certificates in --cacert")
			}
			tlsCfg.RootCAs = pool
		}
		tr.TLSClientConfig = tlsCfg
	}
	return tr, nil
}

func buildMultipart(fields []FormField) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range fields {
		if strings.HasPrefix(f.Value, "@") {
			filePath := f.Value[1:]
			file, err := os.Open(filePath)
			if err != nil {
				return nil, "", fmt.Errorf("open form file %s: %w", filePath, err)
			}
			part, err := mw.CreateFormFile(f.Key, filepath.Base(filePath))
			if err != nil {
				_ = file.Close()
				return nil, "", err
			}
			if _, err := io.Copy(part, file); err != nil {
				_ = file.Close()
				return nil, "", err
			}
			_ = file.Close()
		} else {
			if err := mw.WriteField(f.Key, f.Value); err != nil {
				return nil, "", err
			}
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

type savedCookie struct {
	URL     string         `json:"url"`
	Cookies []*http.Cookie `json:"cookies"`
}

type cookieStore struct {
	mu      sync.Mutex
	byURL   map[string][]*http.Cookie
	changed bool
}

func loadCookieFile(jar *cookiejar.Jar, path string, redactor *security.Redactor) *cookieStore {
	cs := &cookieStore{byURL: make(map[string][]*http.Cookie)}
	data, err := os.ReadFile(path)
	if err != nil {
		return cs
	}
	var entries []savedCookie
	if err := json.Unmarshal(data, &entries); err != nil {
		return cs
	}
	now := time.Now()
	for _, e := range entries {
		u, err := url.Parse(e.URL)
		if err != nil {
			continue
		}
		var live []*http.Cookie
		for _, ck := range e.Cookies {
			if ck == nil {
				continue
			}
			if !ck.Expires.IsZero() && ck.Expires.Before(now) {
				continue
			}
			live = append(live, ck)
			if redactor != nil && len(ck.Value) >= 6 {
				redactor.Register("COOKIE_"+strings.ToUpper(ck.Name), ck.Value)
			}
		}
		if len(live) > 0 {
			cs.byURL[e.URL] = live
			jar.SetCookies(u, live)
		}
	}
	return cs
}

func (cs *cookieStore) record(u *url.URL, incoming []*http.Cookie) {
	if cs == nil || u == nil || len(incoming) == 0 {
		return
	}
	origin := u.Scheme + "://" + u.Host
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cur := cs.byURL[origin]
	byKey := make(map[string]*http.Cookie, len(cur))
	for _, c := range cur {
		byKey[c.Name+"|"+c.Path] = c
	}
	now := time.Now()
	for _, c := range incoming {
		if c == nil {
			continue
		}
		key := c.Name + "|" + c.Path
		if c.MaxAge < 0 || (!c.Expires.IsZero() && c.Expires.Before(now)) {
			delete(byKey, key)
		} else {
			cp := *c
			if cp.MaxAge > 0 && cp.Expires.IsZero() {
				cp.Expires = now.Add(time.Duration(cp.MaxAge) * time.Second)
			}
			byKey[key] = &cp
		}
	}
	if len(byKey) == 0 {
		delete(cs.byURL, origin)
	} else {
		list := make([]*http.Cookie, 0, len(byKey))
		for _, c := range byKey {
			list = append(list, c)
		}
		cs.byURL[origin] = list
	}
	cs.changed = true
}

func (cs *cookieStore) save(path string) error {
	if cs == nil || !cs.changed {
		return nil
	}
	cs.mu.Lock()
	out := make([]savedCookie, 0, len(cs.byURL))
	for k, v := range cs.byURL {
		if len(v) > 0 {
			out = append(out, savedCookie{URL: k, Cookies: v})
		}
	}
	cs.mu.Unlock()

	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pulse-cookies-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func parseRetryAfter(val string) time.Duration {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0
	}
	if secs, err := strconv.Atoi(val); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(val); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

type countingLimitReader struct {
	r        io.Reader
	limit    int64
	n        int64
	exceeded bool
}

func (c *countingLimitReader) Read(p []byte) (int, error) {
	if c.n >= c.limit {
		var one [1]byte
		k, _ := c.r.Read(one[:])
		if k > 0 {
			c.exceeded = true
		}
		return 0, io.EOF
	}
	rem := c.limit - c.n
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func tlsVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS13:
		return "TLS1.3"
	case tls.VersionTLS12:
		return "TLS1.2"
	case tls.VersionTLS11:
		return "TLS1.1"
	case tls.VersionTLS10:
		return "TLS1.0"
	default:
		return fmt.Sprintf("0x%x", v)
	}
}

func classifyError(err error, redactor *security.Redactor) error {
	// Scrub credentials inside *url.Error before surfacing error strings.
	var ue *url.Error
	if errors.As(err, &ue) && ue.URL != "" {
		ueCopy := *ue
		ueCopy.URL = redactor.RedactURL(ue.URL)
		err = &ueCopy
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &RequestError{Code: ErrTimeout, Err: err}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &RequestError{Code: ErrTimeout, Err: err}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return &RequestError{Code: ErrDNS, Err: err}
	}
	msg := err.Error()
	if strings.Contains(msg, "connection refused") {
		return &RequestError{Code: ErrConnRefused, Err: err}
	}
	if strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:") {
		return &RequestError{Code: ErrTLS, Err: err}
	}
	return &RequestError{Code: ErrTransport, Err: err}
}
