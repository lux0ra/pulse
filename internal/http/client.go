package httpclient

import (
	"bytes"
	"compress/gzip"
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
	"time"

	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
)

const (
	DefaultTimeout    = 30 * time.Second
	DefaultMaxBodyCap = 256 * 1024 * 1024 // 256 MB safety valve for disk streaming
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
	Insecure        bool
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
}

// Result contains the response metadata, cache handle, and optional stream consumer output.
type Result struct {
	Meta     store.EntryMeta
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

	// If retries are requested and we only have an io.Reader, buffer up to 4MB so retries can replay.
	if req.Retries > 0 && req.Body != nil && len(req.BodyBytes) == 0 {
		buf, rErr := io.ReadAll(io.LimitReader(req.Body, 4*1024*1024))
		if rErr == nil {
			req.BodyBytes = buf
		}
	}

	tr, err := c.buildTransport(req)
	if err != nil {
		return nil, &RequestError{Code: ErrTLS, Err: err}
	}

	hc := &http.Client{
		Transport: tr,
	}
	var jar *cookiejar.Jar
	if req.CookieFile != "" {
		if j, err := cookiejar.New(nil); err == nil {
			jar = j
			loadCookieFile(jar, req.CookieFile)
			hc.Jar = jar
		}
	}
	var redirects []string
	if !req.FollowRedirects {
		hc.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	} else {
		hc.CheckRedirect = func(r *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			prev := via[len(via)-1]
			code := 0
			if r.Response != nil {
				code = r.Response.StatusCode
			}
			redirects = append(redirects, fmt.Sprintf("%d %s -> %s", code, redactor.RedactURL(prev.URL.String()), redactor.RedactURL(r.URL.String())))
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
		redirects = redirects[:0]
		res, retryAfter, retryable, err := c.doOnce(ctx, hc, method, finalURL, formContentType, timeout, req, st, redactor, &redirects, consumer)
		if err == nil {
			res.Attempts = attempt
			if jar != nil && req.CookieFile != "" {
				saveCookieFile(jar, parsedURL, req.CookieFile)
			}
			return res, nil
		}
		lastErr = err
		if !retryable || attempt == maxAttempts {
			return nil, err
		}
		wait := baseDelay << (attempt - 1)
		if wait > 10*time.Second {
			wait = 10 * time.Second
		}
		if retryAfter > 0 && retryAfter < 30*time.Second {
			wait = retryAfter
		}
		select {
		case <-ctx.Done():
			return nil, classifyError(ctx.Err())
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
	st *store.Store,
	redactor *security.Redactor,
	redirects *[]string,
	consumer func(meta store.EntryMeta, body io.Reader) error,
) (*Result, time.Duration, bool, error) {
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	var (
		tStart     = time.Now()
		tDNSStart  time.Time
		tConnStart time.Time
		tTLSStart  time.Time
		timings    store.Timings
		remoteAddr string
	)
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { tDNSStart = time.Now() },
		DNSDone: func(httptrace.DNSDoneInfo) {
			if !tDNSStart.IsZero() {
				timings.DNSMs = time.Since(tDNSStart).Milliseconds()
			}
		},
		ConnectStart: func(string, string) { tConnStart = time.Now() },
		ConnectDone: func(string, string, error) {
			if !tConnStart.IsZero() {
				timings.ConnectMs = time.Since(tConnStart).Milliseconds()
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			if info.Conn != nil && info.Conn.RemoteAddr() != nil {
				remoteAddr = info.Conn.RemoteAddr().String()
			}
		},
		TLSHandshakeStart: func() { tTLSStart = time.Now() },
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			if !tTLSStart.IsZero() {
				timings.TLSMs = time.Since(tTLSStart).Milliseconds()
			}
		},
		GotFirstResponseByte: func() {
			timings.TTFBMs = time.Since(tStart).Milliseconds()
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
		return nil, 0, false, &RequestError{Code: ErrInvalidURL, Err: err}
	}
	for k, vals := range req.Headers {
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
		return nil, 0, true, classifyError(err)
	}
	defer resp.Body.Close()

	// Retry on 429 or 502/503/504 when retries are enabled.
	if req.Retries > 0 && (resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode == http.StatusBadGateway ||
		resp.StatusCode == http.StatusServiceUnavailable ||
		resp.StatusCode == http.StatusGatewayTimeout) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		ra := parseRetryAfter(resp.Header.Get("Retry-After"))
		return nil, ra, true, fmt.Errorf("HTTP %d (retryable)", resp.StatusCode)
	}

	var respBody io.Reader = resp.Body
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") && !resp.Uncompressed {
		gz, gzErr := gzip.NewReader(resp.Body)
		if gzErr == nil {
			defer gz.Close()
			respBody = gz
		}
	}

	maxCap := req.MaxBodyBytes
	if maxCap <= 0 {
		maxCap = DefaultMaxBodyCap
	}
	limReader := &countingLimitReader{r: respBody, limit: maxCap}

	traceInfo := &store.TraceInfo{
		Proto:      resp.Proto,
		RemoteAddr: remoteAddr,
	}
	if redirects != nil && len(*redirects) > 0 {
		traceInfo.Redirects = append([]string(nil), (*redirects)...)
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

	meta := store.EntryMeta{
		Timestamp:   time.Now().UTC(),
		Method:      method,
		URL:         redactor.RedactURL(finalURL),
		StatusCode:  resp.StatusCode,
		Status:      resp.Status,
		ContentType: resp.Header.Get("Content-Type"),
		Headers:     redactor.RedactHeaders(resp.Header),
		Timings:     timings,
		Trace:       traceInfo,
	}

	var (
		ws           *store.WriteSession
		cacheErr     error
		outFile      *os.File
		streamReader io.Reader = limReader
	)

	if req.OutputFile != "" {
		f, fErr := os.OpenFile(req.OutputFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if fErr != nil {
			return nil, 0, false, fmt.Errorf("open output file: %w", fErr)
		}
		outFile = f
		defer outFile.Close()
		streamReader = io.TeeReader(streamReader, outFile)
	}

	if st != nil {
		ws, cacheErr = st.BeginWrite(redactor)
		if cacheErr == nil {
			streamReader = io.TeeReader(streamReader, ws)
		}
	}

	if consumer != nil {
		if err := consumer(meta, streamReader); err != nil {
			if ws != nil {
				ws.Abort()
			}
			return nil, 0, false, err
		}
	}
	_, _ = io.Copy(io.Discard, streamReader)

	timings.TotalMs = time.Since(tStart).Milliseconds()
	meta.Timings = timings
	meta.BodySize = limReader.n
	meta.Truncated = limReader.exceeded

	res := &Result{Meta: meta, CacheErr: cacheErr}
	if ws != nil {
		committed, err := ws.Commit(meta)
		if err != nil {
			res.CacheErr = err
		} else {
			res.Meta = committed
			res.Cached = true
		}
	}
	return res, 0, false, nil
}

func (c *Client) buildTransport(req Request) (*http.Transport, error) {
	needClone := req.Insecure || req.CertFile != "" || req.CACertFile != "" || req.ProxyURL != "" || req.UnixSocket != ""
	if !needClone {
		return c.transport, nil
	}
	tr := c.transport.Clone()

	if req.ProxyURL != "" {
		pu, err := url.Parse(req.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL: %w", err)
		}
		tr.Proxy = http.ProxyURL(pu)
	}

	if req.UnixSocket != "" {
		sock := req.UnixSocket
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", sock)
		}
		tr.ForceAttemptHTTP2 = false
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

func loadCookieFile(jar *cookiejar.Jar, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var entries []savedCookie
	if err := json.Unmarshal(data, &entries); err != nil {
		return
	}
	for _, e := range entries {
		if u, err := url.Parse(e.URL); err == nil {
			jar.SetCookies(u, e.Cookies)
		}
	}
}

func saveCookieFile(jar *cookiejar.Jar, u *url.URL, path string) {
	existing := make(map[string][]*http.Cookie)
	if data, err := os.ReadFile(path); err == nil {
		var prev []savedCookie
		if json.Unmarshal(data, &prev) == nil {
			for _, e := range prev {
				existing[e.URL] = e.Cookies
			}
		}
	}
	origin := u.Scheme + "://" + u.Host
	if cookies := jar.Cookies(u); len(cookies) > 0 {
		existing[origin] = cookies
	}
	out := make([]savedCookie, 0, len(existing))
	for k, v := range existing {
		out = append(out, savedCookie{URL: k, Cookies: v})
	}
	if b, err := json.Marshal(out); err == nil {
		_ = os.WriteFile(path, b, 0o600)
	}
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

func classifyError(err error) error {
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
