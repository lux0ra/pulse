package httpclient

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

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
	Method                 string
	URL                    string
	Query                  url.Values
	Headers                http.Header
	RemoveHeaders          []string // header names explicitly cleared (e.g. -H "User-Agent:")
	Body                   io.Reader
	BodyBytes              []byte // reusable body for --retry
	FormFields             []FormField
	BasicAuth              string // "user:pass" or "user"
	DigestAuth             bool   // --digest (RFC 7616 challenge-response)
	BrowserProfile         bool   // --browser (Chrome-like headers for scraping)
	Timeout                time.Duration
	ConnectTimeout         time.Duration
	FollowRedirects        bool
	LocationTrusted        bool // --location-trusted (keep Authorization on cross-origin redirect)
	Post301                bool // --post301 (keep POST on 301 redirect)
	Post302                bool // --post302 (keep POST on 302 redirect)
	Post303                bool // --post303 (keep POST on 303 redirect)
	MaxRedirects           int  // 0 -> default 10 when FollowRedirects is true
	Insecure               bool
	MinTLSVersion          uint16
	MaxTLSVersion          uint16
	ForceHTTP1             bool
	HTTP2PriorKnowledge    bool              // --http2-prior-knowledge (cleartext h2c via stdlib http.Protocols)
	IPVersion              int               // 0=auto, 4=IPv4 only, 6=IPv6 only
	DNSServer              string            // custom DNS server (e.g. 1.1.1.1 or 8.8.8.8:53)
	Resolve                map[string]string // host:port -> ip:port overrides (--resolve)
	ConnectTo              map[string]string // host1:port1 -> host2:port2 overrides (--connect-to)
	CertFile               string
	KeyFile                string
	CACertFile             string
	ProxyURL               string
	ProxyUser              string // -U user:pass
	NoProxy                string // --noproxy comma-separated hosts or "*"
	UnixSocket             string
	CookieFile             string          // legacy combined load/save cookies file
	CookieIn               string          // -b file or inline "k=v; ..."
	CookieOut              string          // -c file or "-" for stdout
	CookieOutWriter        io.Writer       // destination for -c -
	Jar                    *cookiejar.Jar  // optional shared jar (e.g. collection cookies: true)
	Retries                int
	RetryDelay             time.Duration
	OutputFile             string    // stream raw response body directly to file (-o) or "-" for stdout
	OutputWriter           io.Writer // destination for -o -
	Range                  string    // -r bytes range (e.g. "0-1023")
	ResumeAt               int64     // -C <offset>
	ResumeAuto             bool      // -C - (auto-detect existing OutputFile size)
	CursorParam            string    // override cursor query parameter for pagination
	PreserveAcceptEncoding bool      // do not sanitize explicit Accept-Encoding header
	MaxBodyBytes           int64
	MaxFileSize            int64     // --max-filesize (abort if Content-Length or read bytes exceed limit)
	LimitRateBytes         int64     // --limit-rate (bytes/sec throttle)
	StopAfterConsumer      bool      // stop reading immediately when consumer returns (for infinite SSE/NDJSON streams)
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
			redactor.RegisterURLSecrets(normalizeProxyURL(req.ProxyURL))
		}
		if req.ProxyUser != "" {
			if _, pass, ok := strings.Cut(req.ProxyUser, ":"); ok && len(pass) >= 6 {
				redactor.Register("PROXY_PASS", pass)
			}
		}
		for k, vals := range req.Headers {
			if security.IsSensitiveHeader(k) {
				for _, v := range vals {
					redactor.RegisterHeaderSecrets(k, v)
				}
			}
		}
	}

	// Buffer body up to 4MB when retries, DigestAuth, or --post301/302/303 need replayable body.
	needReplayBody := req.Retries > 0 || req.DigestAuth || req.Post301 || req.Post302 || req.Post303

	// Build streaming multipart body if FormFields are set (O(1) RAM via io.Pipe unless replayable).
	var (
		formContentType string
		mpPipeCloser    io.Closer
	)
	defer func() {
		if mpPipeCloser != nil {
			_ = mpPipeCloser.Close()
		}
	}()
	if len(req.FormFields) > 0 {
		if err := validateFormFields(req.FormFields); err != nil {
			return nil, &RequestError{Code: ErrInvalidURL, Err: err}
		}
		if needReplayBody {
			mpBytes, ct, mpErr := buildMultipartBuffered(req.FormFields, maxRetryBodyBytes)
			if mpErr != nil {
				return nil, &RequestError{Code: ErrInvalidURL, Err: mpErr}
			}
			req.BodyBytes = mpBytes
			formContentType = ct
		} else {
			mpReader, ct := streamMultipart(req.FormFields)
			mpPipeCloser = mpReader
			req.Body = mpReader
			formContentType = ct
		}
		if method == http.MethodGet {
			method = http.MethodPost
		}
	}

	if needReplayBody && req.Body != nil && len(req.BodyBytes) == 0 {
		buf, rErr := io.ReadAll(io.LimitReader(req.Body, maxRetryBodyBytes+1))
		if rErr != nil {
			return nil, &RequestError{Code: ErrTransport, Err: fmt.Errorf("read request body: %w", rErr)}
		}
		if len(buf) > maxRetryBodyBytes {
			return nil, &RequestError{Code: ErrInvalidURL, Err: fmt.Errorf("request body exceeds 4MB replay buffer limit")}
		}
		req.BodyBytes = buf
	}

	tr, err := c.buildTransport(req)
	if err != nil {
		var re *RequestError
		if errors.As(err, &re) {
			return nil, re
		}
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
		inlineCookie  string
	)
	cookieIn := req.CookieIn
	cookieOut := req.CookieOut
	if req.CookieFile != "" {
		if cookieIn == "" {
			cookieIn = req.CookieFile
		}
		if cookieOut == "" {
			cookieOut = req.CookieFile
		}
	}
	if cookieIn != "" && IsInlineCookieSpec(cookieIn) {
		inlineCookie = cookieIn
		if redactor != nil {
			redactor.RegisterHeaderSecrets("Cookie", inlineCookie)
		}
		cookieIn = ""
	}
	if req.Jar != nil {
		jar = req.Jar
		hc.Jar = jar
		if cookieOut != "" {
			cookieTracker = newCookieStore()
		}
	} else if cookieIn != "" || cookieOut != "" {
		if j, err := NewCookieJar(); err == nil {
			jar = j
			cookieTracker = loadCookieFile(jar, cookieIn, redactor)
			hc.Jar = jar
		}
	}

	var (
		redirMu      sync.Mutex
		redirects    []string
		redirDetails []string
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

			// Always strip credentials on HTTPS->HTTP downgrade; strip on cross-origin unless --location-trusted.
			isDowngrade := strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(r.URL.Scheme, "https")
			if isDowngrade || (!req.LocationTrusted && !sameOrigin(orig.URL, r.URL)) {
				stripSensitiveHeaders(r.Header)
			}

			// Preserve POST method & body on 301/302/303 when --post301/--post302/--post303 is set.
			code := 0
			var hopNotes []string
			if r.Response != nil {
				code = r.Response.StatusCode
				if prev.Method == http.MethodPost && ((code == 301 && req.Post301) || (code == 302 && req.Post302) || (code == 303 && req.Post303)) {
					r.Method = http.MethodPost
					if len(req.BodyBytes) > 0 {
						r.Body = io.NopCloser(bytes.NewReader(req.BodyBytes))
						r.ContentLength = int64(len(req.BodyBytes))
						if ct := prev.Header.Get("Content-Type"); ct != "" {
							r.Header.Set("Content-Type", ct)
						}
					}
				}
				for _, hk := range []string{"Set-Cookie", "Cache-Control", "Server", "CF-Cache-Status", "Via"} {
					if vals := r.Response.Header.Values(hk); len(vals) > 0 {
						if strings.EqualFold(hk, "Set-Cookie") {
							var names []string
							for _, sc := range vals {
								if n, _, ok := strings.Cut(sc, "="); ok {
									names = append(names, strings.TrimSpace(n))
								}
							}
							if len(names) > 0 {
								hopNotes = append(hopNotes, "set-cookie="+strings.Join(names, ","))
							}
						} else {
							v := vals[0]
							if redactor != nil {
								v = redactor.RedactString(v)
							}
							if len(v) > 48 {
								v = v[:45] + "..."
							}
							hopNotes = append(hopNotes, strings.ToLower(hk)+"="+v)
						}
					}
				}
			}

			// Capture any Set-Cookie headers from redirect hops for cookie jar persistence.
			if cookieTracker != nil && r.Response != nil {
				cookieTracker.record(prev.URL, r.Response.Cookies())
			}

			hopLine := fmt.Sprintf("%d %s -> %s", code, redactor.RedactURL(prev.URL.String()), redactor.RedactURL(r.URL.String()))
			detailLine := hopLine
			if len(hopNotes) > 0 {
				detailLine += " [" + strings.Join(hopNotes, " ") + "]"
			}
			redirMu.Lock()
			redirects = append(redirects, hopLine)
			redirDetails = append(redirDetails, detailLine)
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
		redirDetails = redirDetails[:0]
		redirMu.Unlock()

		canRetry := attempt < maxAttempts
		res, retryAfter, retryable, respCookies, respFinalURL, err := c.doOnce(
			ctx, hc, method, finalURL, formContentType, inlineCookie, timeout, req, canRetry, st, redactor, &redirMu, &redirects, &redirDetails, consumer,
		)
		if err == nil {
			res.Attempts = attempt
			if cookieTracker != nil && cookieOut != "" {
				targetURL := parsedURL
				if respFinalURL != nil {
					targetURL = respFinalURL
				}
				cookieTracker.record(targetURL, respCookies)
				if err := cookieTracker.save(cookieOut, req.CookieOutWriter); err != nil {
					res.CacheErr = err
				}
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
		if retryAfter > 0 && retryAfter <= 60*time.Second {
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
	method, finalURL, formContentType, inlineCookie string,
	timeout time.Duration,
	req Request,
	canRetry bool,
	st *store.Store,
	redactor *security.Redactor,
	redirMu *sync.Mutex,
	redirects *[]string,
	redirDetails *[]string,
	consumer func(meta store.EntryMeta, body io.Reader) error,
) (*Result, time.Duration, bool, []*http.Cookie, *url.URL, error) {
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	var (
		traceMu    sync.Mutex
		tStart     = time.Now()
		tDNSStart  time.Time
		connStarts = make(map[string]time.Time)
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
				timings.DNSMs += time.Since(tDNSStart).Milliseconds()
				tDNSStart = time.Time{}
			}
			traceMu.Unlock()
		},
		ConnectStart: func(_, addr string) {
			traceMu.Lock()
			connStarts[addr] = time.Now()
			traceMu.Unlock()
		},
		ConnectDone: func(_, addr string, err error) {
			traceMu.Lock()
			if st, ok := connStarts[addr]; ok {
				delete(connStarts, addr)
				if err == nil {
					timings.ConnectMs += time.Since(st).Milliseconds()
				}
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
				timings.TLSMs += time.Since(tTLSStart).Milliseconds()
				tTLSStart = time.Time{}
			}
			traceMu.Unlock()
		},
		GotFirstResponseByte: func() {
			traceMu.Lock()
			timings.TTFBMs = time.Since(tStart).Milliseconds()
			traceMu.Unlock()
		},
	}

	var (
		bodyReader io.Reader
		reqCap     *boundedCaptureBuffer
	)
	if len(req.BodyBytes) > 0 {
		bodyReader = bytes.NewReader(req.BodyBytes)
	} else if req.Body != nil {
		bodyReader = req.Body
		if st != nil && len(req.FormFields) == 0 {
			reqCap = &boundedCaptureBuffer{max: store.MaxStoredReqBody}
			bodyReader = io.TeeReader(bodyReader, reqCap)
		}
	}

	httpReq, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, finalURL, bodyReader)
	if err != nil {
		return nil, 0, false, nil, nil, &RequestError{Code: ErrInvalidURL, Err: err}
	}
	removed := make(map[string]bool, len(req.RemoveHeaders))
	for _, rk := range req.RemoveHeaders {
		removed[strings.ToLower(strings.TrimSpace(rk))] = true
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
				val := strings.Join(vals, ", ")
				if !req.PreserveAcceptEncoding {
					val = SanitizeAcceptEncoding(val)
				}
				httpReq.Header.Set("Accept-Encoding", val)
			}
			continue
		}
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	if inlineCookie != "" {
		if existing := httpReq.Header.Get("Cookie"); existing != "" {
			httpReq.Header.Set("Cookie", existing+"; "+inlineCookie)
		} else {
			httpReq.Header.Set("Cookie", inlineCookie)
		}
	}
	if formContentType != "" {
		httpReq.Header.Set("Content-Type", formContentType)
	}
	if req.BasicAuth != "" && !req.DigestAuth {
		authVal := req.BasicAuth
		if !strings.Contains(authVal, ":") {
			authVal += ":"
		}
		encoded := base64.StdEncoding.EncodeToString([]byte(authVal))
		httpReq.Header.Set("Authorization", "Basic "+encoded)
		if redactor != nil {
			redactor.Register("BASIC_AUTH", encoded)
			user, pass, _ := strings.Cut(authVal, ":")
			if len(pass) >= 6 {
				redactor.Register("BASIC_PASS", pass)
			} else if pass == "" && len(user) >= 6 {
				redactor.Register("BASIC_USER", user)
			}
		}
	} else if req.BasicAuth != "" && req.DigestAuth && redactor != nil {
		if _, pass, ok := strings.Cut(req.BasicAuth, ":"); ok && len(pass) >= 6 {
			redactor.Register("DIGEST_PASS", pass)
		}
	}

	// Range / Resume (-r / -C)
	var resumeOffset int64
	if req.ResumeAuto && req.OutputFile != "" && req.OutputFile != "-" {
		if fi, sErr := os.Stat(req.OutputFile); sErr == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			resumeOffset = fi.Size()
		}
	} else if req.ResumeAt > 0 {
		resumeOffset = req.ResumeAt
	}
	if resumeOffset > 0 && httpReq.Header.Get("Range") == "" {
		httpReq.Header.Set("Range", fmt.Sprintf("bytes=%d-", resumeOffset))
	} else if req.Range != "" && httpReq.Header.Get("Range") == "" {
		rv := strings.TrimSpace(req.Range)
		if !strings.HasPrefix(strings.ToLower(rv), "bytes=") {
			rv = "bytes=" + rv
		}
		httpReq.Header.Set("Range", rv)
	}

	if req.BrowserProfile {
		ApplyBrowserProfile(httpReq.Header, removed)
	}
	if httpReq.Header.Get("User-Agent") == "" && !removed["user-agent"] {
		httpReq.Header.Set("User-Agent", "pulse/1.5")
	} else if removed["user-agent"] && httpReq.Header.Get("User-Agent") == "" {
		// Prevent net/http from injecting "Go-http-client/1.1" when user explicitly suppressed User-Agent.
		httpReq.Header["User-Agent"] = []string{""}
	}
	if httpReq.Header.Get("Accept") == "" && !removed["accept"] {
		httpReq.Header.Set("Accept", "*/*")
	}
	if httpReq.Header.Get("Accept-Encoding") == "" && !removed["accept-encoding"] && httpReq.Header.Get("Range") == "" && method != http.MethodHead {
		httpReq.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	}

	resp, err := hc.Do(httpReq)
	if err != nil {
		ce := classifyError(err, redactor)
		return nil, 0, isRetryableError(ce), nil, nil, ce
	}

	// RFC 7616 HTTP Digest Auth challenge-response roundtrip when --digest is set.
	if req.DigestAuth && req.BasicAuth != "" && resp.StatusCode == http.StatusUnauthorized {
		targetURL := httpReq.URL
		if resp.Request != nil && resp.Request.URL != nil {
			targetURL = resp.Request.URL
		}
		// Never resend Digest credentials over plaintext if we started on HTTPS.
		downgraded := httpReq.URL != nil && targetURL != nil &&
			strings.EqualFold(httpReq.URL.Scheme, "https") && !strings.EqualFold(targetURL.Scheme, "https")
		if !downgraded && targetURL != nil {
			user, pass, _ := strings.Cut(req.BasicAuth, ":")
			var authHdr string
			for _, ch := range resp.Header.Values("WWW-Authenticate") {
				if hdr, ok := BuildDigestAuthHeader(ch, method, targetURL.RequestURI(), user, pass); ok {
					authHdr = hdr
					break
				}
			}
			if authHdr != "" {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16*1024))
				_ = resp.Body.Close()
				var replayBody io.Reader
				if len(req.BodyBytes) > 0 {
					replayBody = bytes.NewReader(req.BodyBytes)
				}
				retryReq, rErr := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), method, targetURL.String(), replayBody)
				if rErr != nil {
					return nil, 0, false, nil, nil, &RequestError{Code: ErrInvalidURL, Err: rErr}
				}
				if httpReq.URL != nil && strings.EqualFold(targetURL.Host, httpReq.URL.Host) {
					retryReq.Host = httpReq.Host
				}
				retryReq.Header = httpReq.Header.Clone()
				retryReq.Header.Set("Authorization", authHdr)
				if redactor != nil {
					redactor.RegisterHeaderSecrets("Authorization", authHdr)
				}
				httpReq = retryReq
				resp, err = hc.Do(httpReq)
				if err != nil {
					ce := classifyError(err, redactor)
					return nil, 0, isRetryableError(ce), nil, nil, ce
				}
			}
		}
	}
	defer resp.Body.Close()

	if req.MaxFileSize > 0 && resp.ContentLength > req.MaxFileSize {
		return nil, 0, false, nil, nil, &RequestError{
			Code: ErrTransport,
			Err:  fmt.Errorf("response size %d exceeds --max-filesize %d", resp.ContentLength, req.MaxFileSize),
		}
	}

	// Retry on 408/429/502/503/504 ONLY if another attempt remains; on the final attempt
	// return the real HTTP response so callers see the status, headers, and error body.
	if canRetry && (resp.StatusCode == http.StatusRequestTimeout ||
		resp.StatusCode == http.StatusTooManyRequests ||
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
		case "gzip", "x-gzip":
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
				isZlib := (peek[0]&0x0f) == 8 && (int(peek[0])*256+int(peek[1]))%31 == 0
				if isZlib {
					if zr, zErr := zlib.NewReader(br); zErr == nil {
						defer zr.Close()
						respBody = zr
						respHeaders.Del("Content-Encoding")
					} else {
						respBody = br
					}
				} else {
					// Raw RFC 1951 deflate (no 2-byte zlib header).
					fr := flate.NewReader(br)
					defer fr.Close()
					respBody = fr
					respHeaders.Del("Content-Encoding")
				}
			} else {
				respBody = br
			}
		case "br":
			respBody = brotli.NewReader(resp.Body)
			respHeaders.Del("Content-Encoding")
		case "zstd":
			if zr, zErr := zstd.NewReader(
				resp.Body,
				zstd.WithDecoderConcurrency(1),
				zstd.WithDecoderLowmem(true),
				zstd.WithDecoderMaxWindow(32<<20),
				zstd.WithDecoderMaxMemory(64<<20),
			); zErr == nil {
				defer zr.Close()
				respBody = zr
				respHeaders.Del("Content-Encoding")
			}
		}
	}
	if req.LimitRateBytes > 0 {
		respBody = newRateLimitReader(ctx, respBody, req.LimitRateBytes)
	}

	maxCap := req.MaxBodyBytes
	if maxCap <= 0 {
		if req.OutputFile != "" || req.OutputWriter != nil {
			// Do not silently truncate explicit file/stream downloads (-o).
			maxCap = 1<<62 - 1
		} else {
			maxCap = DefaultMaxBodyCap
		}
	}
	if req.MaxFileSize > 0 && req.MaxFileSize < maxCap {
		maxCap = req.MaxFileSize
	}
	limReader := &countingLimitReader{r: respBody, limit: maxCap}

	traceMu.Lock()
	snapTimings := timings
	snapRemote := remoteAddr
	traceMu.Unlock()

	traceInfo := &store.TraceInfo{
		Proto:      resp.Proto,
		RemoteAddr: snapRemote,
		ReqHost:    httpReq.Host,
	}
	if traceInfo.ReqHost == "" && httpReq.URL != nil {
		traceInfo.ReqHost = httpReq.URL.Host
	}
	if len(httpReq.Header) > 0 {
		traceInfo.ReqHeaders = redactor.RedactHeaders(httpReq.Header)
	}
	if redirects != nil {
		redirMu.Lock()
		if len(*redirects) > 0 {
			traceInfo.Redirects = append([]string(nil), (*redirects)...)
		}
		if redirDetails != nil && len(*redirDetails) > 0 {
			traceInfo.RedirectDetails = append([]string(nil), (*redirDetails)...)
		}
		redirMu.Unlock()
	}
	if resp.TLS != nil {
		traceInfo.TLSVersion = tlsVersionName(resp.TLS.Version)
		traceInfo.TLSALPN = resp.TLS.NegotiatedProtocol
		traceInfo.TLSCipher = tls.CipherSuiteName(resp.TLS.CipherSuite)
		if len(resp.TLS.PeerCertificates) > 0 {
			cert := resp.TLS.PeerCertificates[0]
			traceInfo.TLSSubject = cert.Subject.CommonName
			traceInfo.TLSIssuer = cert.Issuer.CommonName
			traceInfo.TLSExpires = cert.NotAfter.UTC().Format("2006-01-02")
			days := int(time.Until(cert.NotAfter).Hours() / 24)
			traceInfo.TLSDaysLeft = &days
			if len(cert.DNSNames) > 0 {
				limit := len(cert.DNSNames)
				if limit > 6 {
					limit = 6
				}
				traceInfo.TLSSANs = append([]string(nil), cert.DNSNames[:limit]...)
			}
		}
	}

	effURL := finalURL
	var respFinalURL *url.URL
	if resp.Request != nil && resp.Request.URL != nil {
		respFinalURL = resp.Request.URL
		effURL = resp.Request.URL.String()
	}

	// Capture redacted request headers and a capped UTF-8 request body preview for replay (`--as-curl`, History -> Send).
	var storedReqHdrs http.Header
	if len(httpReq.Header) > 0 {
		cloneReqH := httpReq.Header.Clone()
		cloneReqH.Del("Accept-Encoding")
		if cloneReqH.Get("User-Agent") == "pulse/1.5" {
			cloneReqH.Del("User-Agent")
		}
		if cloneReqH.Get("Accept") == "*/*" {
			cloneReqH.Del("Accept")
		}
		if len(cloneReqH) > 0 {
			storedReqHdrs = redactor.RedactHeaders(cloneReqH)
		}
	}
	var storedReqBody string
	reqBodySrc := req.BodyBytes
	if len(reqBodySrc) == 0 && reqCap != nil && !reqCap.exceeded && reqCap.buf.Len() > 0 {
		reqBodySrc = reqCap.buf.Bytes()
	}
	if len(reqBodySrc) > 0 && len(reqBodySrc) <= store.MaxStoredReqBody && utf8.Valid(reqBodySrc) && !bytes.ContainsRune(reqBodySrc, 0) {
		storedReqBody = redactor.RedactString(string(reqBodySrc))
	}

	meta := store.EntryMeta{
		Timestamp:   time.Now().UTC(),
		Method:      method,
		URL:         redactor.RedactURL(finalURL),
		StatusCode:  resp.StatusCode,
		Status:      resp.Status,
		ContentType: resp.Header.Get("Content-Type"),
		Headers:     redactor.RedactHeaders(respHeaders),
		ReqHeaders:  storedReqHdrs,
		ReqBody:     storedReqBody,
		Timings:     snapTimings,
		Trace:       traceInfo,
	}

	var (
		ws           *store.WriteSession
		cacheErr     error
		outFile      *os.File
		outIsRegular bool
		streamReader io.Reader = limReader
	)

	if req.OutputFile == "-" {
		dst := req.OutputWriter
		if dst == nil {
			dst = os.Stdout
		}
		streamReader = io.TeeReader(streamReader, dst)
	} else if req.OutputFile != "" {
		// If resuming and server returns 416 Range Not Satisfiable, file is already complete; don't overwrite!
		if !(resumeOffset > 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable) {
			flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
			if resumeOffset > 0 && resp.StatusCode == http.StatusPartialContent {
				flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
			}
			f, fErr := os.OpenFile(req.OutputFile, flags, 0o600)
			if fErr != nil {
				return nil, 0, false, nil, nil, fmt.Errorf("open output file: %w", fErr)
			}
			if fi, sErr := f.Stat(); sErr == nil && fi.Mode().IsRegular() {
				outIsRegular = true
			}
			outFile = f
			streamReader = io.TeeReader(streamReader, outFile)
		}
	} else if req.OutputWriter != nil {
		streamReader = io.TeeReader(streamReader, req.OutputWriter)
	}

	// Skip disk response cache for explicit -o file downloads so downloading large archives
	// doesn't evict the 50 MB response cache.
	if st != nil && req.OutputFile == "" && req.OutputWriter == nil {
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
			if outIsRegular && resumeOffset == 0 {
				_ = os.Remove(req.OutputFile)
			}
		}
	}

	if consumer != nil {
		if err := consumer(meta, streamReader); err != nil {
			cleanupOnErr()
			return nil, 0, false, nil, nil, err
		}
	}
	if !req.StopAfterConsumer {
		if _, copyErr := io.Copy(io.Discard, streamReader); copyErr != nil {
			cleanupOnErr()
			return nil, 0, false, nil, nil, classifyError(copyErr, redactor)
		}
	}
	if req.MaxFileSize > 0 && limReader.exceeded {
		cleanupOnErr()
		return nil, 0, false, nil, nil, &RequestError{
			Code: ErrTransport,
			Err:  fmt.Errorf("response body exceeded --max-filesize %d bytes", req.MaxFileSize),
		}
	}
	if outFile != nil {
		if outIsRegular {
			if err := outFile.Sync(); err != nil {
				cleanupOnErr()
				return nil, 0, false, nil, nil, fmt.Errorf("sync output file: %w", err)
			}
		}
		if err := outFile.Close(); err != nil {
			if ws != nil {
				ws.Abort()
			}
			if outIsRegular && resumeOffset == 0 {
				_ = os.Remove(req.OutputFile)
			}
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
	if (strings.Contains(msg, "stopped after ") && strings.Contains(msg, " redirects")) ||
		strings.Contains(msg, "unsupported protocol scheme") {
		return false
	}
	return true
}

func normalizeProxyURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	return s
}

func matchesNoProxy(noProxy, host string) bool {
	if noProxy == "" {
		return false
	}
	if strings.TrimSpace(noProxy) == "*" {
		return true
	}
	lh := strings.ToLower(host)
	for _, entry := range strings.Split(noProxy, ",") {
		e := strings.ToLower(strings.TrimSpace(entry))
		if e == "" {
			continue
		}
		if e == "*" || lh == e {
			return true
		}
		eNoDot := strings.TrimPrefix(e, ".")
		if lh == eNoDot || strings.HasSuffix(lh, "."+eNoDot) {
			return true
		}
	}
	return false
}

func (c *Client) buildTransport(req Request) (*http.Transport, error) {
	needClone := req.Insecure || req.CertFile != "" || req.CACertFile != "" || req.ProxyURL != "" ||
		req.NoProxy != "" || req.UnixSocket != "" || req.ForceHTTP1 || req.HTTP2PriorKnowledge || req.IPVersion != 0 ||
		req.DNSServer != "" || len(req.Resolve) > 0 || len(req.ConnectTo) > 0 ||
		req.ConnectTimeout > 0 || req.Timeout > 10*time.Second || req.MinTLSVersion != 0 || req.MaxTLSVersion != 0
	if !needClone {
		return c.transport, nil
	}
	tr := c.transport.Clone()

	if req.HTTP2PriorKnowledge {
		var p http.Protocols
		p.SetUnencryptedHTTP2(true)
		tr.Protocols = &p
	} else if req.ForceHTTP1 {
		tr.ForceAttemptHTTP2 = false
		tr.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	}

	dialTimeout := 10 * time.Second
	if req.ConnectTimeout > 0 {
		dialTimeout = req.ConnectTimeout
	} else if req.Timeout > dialTimeout {
		dialTimeout = req.Timeout
	}
	tr.TLSHandshakeTimeout = dialTimeout

	if req.ProxyURL != "" {
		pu, err := url.Parse(normalizeProxyURL(req.ProxyURL))
		if err != nil || pu.Host == "" {
			return nil, &RequestError{Code: ErrInvalidURL, Err: fmt.Errorf("invalid proxy URL %q", req.ProxyURL)}
		}
		if req.ProxyUser != "" && pu.User == nil {
			u, p, ok := strings.Cut(req.ProxyUser, ":")
			if ok {
				pu.User = url.UserPassword(u, p)
			} else {
				pu.User = url.User(u)
			}
		}
		noProxy := req.NoProxy
		tr.Proxy = func(r *http.Request) (*url.URL, error) {
			if matchesNoProxy(noProxy, r.URL.Hostname()) {
				return nil, nil
			}
			return pu, nil
		}
	} else if req.NoProxy != "" {
		noProxy := req.NoProxy
		tr.Proxy = func(r *http.Request) (*url.URL, error) {
			if matchesNoProxy(noProxy, r.URL.Hostname()) {
				return nil, nil
			}
			return http.ProxyFromEnvironment(r)
		}
	}

	if req.UnixSocket != "" {
		sock := req.UnixSocket
		if req.ProxyURL == "" {
			tr.Proxy = nil // don't route Unix socket traffic through HTTP_PROXY
		}
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "unix", sock)
		}
		tr.ForceAttemptHTTP2 = false
	} else {
		dialer := &net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
			Resolver:  BuildResolver(req.DNSServer),
		}
		resolveMap := req.Resolve
		connectToMap := req.ConnectTo
		ipVer := req.IPVersion
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if dst, ok := LookupConnectTo(connectToMap, addr); ok {
				addr = dst
			}
			if override, ok := LookupResolve(resolveMap, addr); ok {
				addr = override
			}
			if ipVer == 4 {
				network = "tcp4"
			} else if ipVer == 6 {
				network = "tcp6"
			}
			return dialer.DialContext(ctx, network, addr)
		}
	}

	if req.Insecure || req.CertFile != "" || req.CACertFile != "" || req.MinTLSVersion != 0 || req.MaxTLSVersion != 0 {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: req.Insecure, //nolint:gosec // explicit --insecure flag
			MinVersion:         req.MinTLSVersion,
			MaxVersion:         req.MaxTLSVersion,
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

type parsedFormField struct {
	key         string
	value       string
	isFile      bool // @filepath (upload as file attachment)
	isTextFile  bool // <filepath (read file contents as text field)
	filename    string
	contentType string
}

func parseFormFieldSpec(f FormField) parsedFormField {
	pf := parsedFormField{key: f.Key, value: f.Value}
	raw := f.Value
	// Parse optional curl `;type=...` and `;filename=...` suffixes.
	parts := strings.Split(raw, ";")
	var baseParts []string
	for idx, p := range parts {
		if idx == 0 {
			baseParts = append(baseParts, p)
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), "type") {
			pf.contentType = strings.TrimSpace(v)
		} else if ok && strings.EqualFold(strings.TrimSpace(k), "filename") {
			pf.filename = strings.Trim(strings.TrimSpace(v), `"`)
		} else {
			baseParts = append(baseParts, p)
		}
	}
	pf.value = strings.Join(baseParts, ";")
	if strings.HasPrefix(pf.value, "@") {
		pf.isFile = true
		pf.value = pf.value[1:]
		if pf.filename == "" {
			pf.filename = filepath.Base(pf.value)
		}
	} else if strings.HasPrefix(pf.value, "<") {
		pf.isTextFile = true
		pf.value = pf.value[1:]
	}
	return pf
}

func validateFormFields(fields []FormField) error {
	for _, f := range fields {
		pf := parseFormFieldSpec(f)
		if pf.isFile || pf.isTextFile {
			file, err := os.Open(pf.value)
			if err != nil {
				return fmt.Errorf("open form file %s: %w", pf.value, err)
			}
			_ = file.Close()
		}
	}
	return nil
}

func writeMultipartParts(mw *multipart.Writer, fields []FormField) error {
	escapeQuotes := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	for _, f := range fields {
		pf := parseFormFieldSpec(f)
		switch {
		case pf.isFile:
			file, err := os.Open(pf.value)
			if err != nil {
				return fmt.Errorf("open form file %s: %w", pf.value, err)
			}
			ct := pf.contentType
			if ct == "" {
				if ext := filepath.Ext(pf.filename); ext != "" {
					ct = mime.TypeByExtension(ext)
				}
				if ct == "" {
					ct = "application/octet-stream"
				}
			}
			h := make(textproto.MIMEHeader)
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, escapeQuotes.Replace(pf.key), escapeQuotes.Replace(pf.filename)))
			h.Set("Content-Type", ct)
			part, err := mw.CreatePart(h)
			if err != nil {
				_ = file.Close()
				return err
			}
			if _, err := io.Copy(part, file); err != nil {
				_ = file.Close()
				return err
			}
			_ = file.Close()

		case pf.isTextFile:
			file, err := os.Open(pf.value)
			if err != nil {
				return fmt.Errorf("open form file %s: %w", pf.value, err)
			}
			var part io.Writer
			if pf.contentType != "" {
				h := make(textproto.MIMEHeader)
				h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"`, escapeQuotes.Replace(pf.key)))
				h.Set("Content-Type", pf.contentType)
				part, err = mw.CreatePart(h)
			} else {
				part, err = mw.CreateFormField(pf.key)
			}
			if err != nil {
				_ = file.Close()
				return err
			}
			if _, err := io.Copy(part, file); err != nil {
				_ = file.Close()
				return err
			}
			_ = file.Close()

		default:
			if pf.contentType != "" {
				h := make(textproto.MIMEHeader)
				h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"`, escapeQuotes.Replace(pf.key)))
				h.Set("Content-Type", pf.contentType)
				part, err := mw.CreatePart(h)
				if err != nil {
					return err
				}
				if _, err := io.WriteString(part, pf.value); err != nil {
					return err
				}
			} else if err := mw.WriteField(pf.key, pf.value); err != nil {
				return err
			}
		}
	}
	return nil
}

// boundedCaptureBuffer records up to max bytes from a streaming request body for replay metadata without buffering large uploads.
type boundedCaptureBuffer struct {
	buf      bytes.Buffer
	max      int
	exceeded bool
}

func (b *boundedCaptureBuffer) Write(p []byte) (int, error) {
	if !b.exceeded {
		if b.buf.Len()+len(p) > b.max {
			b.exceeded = true
			b.buf.Reset()
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

type boundedMultipartWriter struct {
	buf bytes.Buffer
	max int64
}

func (w *boundedMultipartWriter) Write(p []byte) (int, error) {
	if int64(w.buf.Len())+int64(len(p)) > w.max {
		return 0, fmt.Errorf("multipart body exceeds %d byte replay buffer limit; disable --retry/--digest for large uploads", w.max)
	}
	return w.buf.Write(p)
}

// streamMultipart streams multipart form-data via io.Pipe in O(1) RAM (no buffering huge files).
func streamMultipart(fields []FormField) (io.ReadCloser, string) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	ct := mw.FormDataContentType()
	go func() {
		if err := writeMultipartParts(mw, fields); err != nil {
			_ = pw.CloseWithError(err)
			return
		}
		_ = pw.CloseWithError(mw.Close())
	}()
	return pr, ct
}

func buildMultipartBuffered(fields []FormField, maxBytes int64) ([]byte, string, error) {
	bw := &boundedMultipartWriter{max: maxBytes}
	mw := multipart.NewWriter(bw)
	if err := writeMultipartParts(mw, fields); err != nil {
		return nil, "", err
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return bw.buf.Bytes(), mw.FormDataContentType(), nil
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
