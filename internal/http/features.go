package httpclient

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/lux0ra/pulse/internal/security"
)

// ApplyBrowserProfile populates a realistic modern Chrome header set for scraping
// without overriding any header explicitly provided by the caller.
func ApplyBrowserProfile(h http.Header, removed map[string]bool) {
	defaults := [][2]string{
		{"User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/134.0.0.0 Safari/537.36"},
		{"Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8"},
		{"Accept-Language", "en-US,en;q=0.9"},
		{"Sec-Fetch-Dest", "document"},
		{"Sec-Fetch-Mode", "navigate"},
		{"Sec-Fetch-Site", "none"},
		{"Sec-Fetch-User", "?1"},
		{"Upgrade-Insecure-Requests", "1"},
	}
	for _, kv := range defaults {
		if h.Get(kv[0]) == "" && !removed[strings.ToLower(kv[0])] {
			h.Set(kv[0], kv[1])
		}
	}
}

// BuildDigestAuthHeader computes an RFC 7616 HTTP Digest Authorization header from a
// server's WWW-Authenticate challenge (supports MD5, MD5-sess, SHA-256, SHA-256-sess, qop=auth).
func BuildDigestAuthHeader(challenge, method, uri, user, pass string) (string, bool) {
	trim := strings.TrimSpace(challenge)
	if len(trim) < 7 || !strings.EqualFold(trim[:7], "Digest ") {
		return "", false
	}
	params := parseDigestParams(trim[7:])
	realm := params["realm"]
	nonce := params["nonce"]
	if nonce == "" {
		return "", false
	}
	alg := strings.ToUpper(params["algorithm"])
	if alg == "" {
		alg = "MD5"
	}
	var newHash func() hash.Hash
	switch alg {
	case "MD5", "MD5-SESS":
		newHash = md5.New
	case "SHA-256", "SHA-256-SESS":
		newHash = sha256.New
	default:
		return "", false
	}
	hHex := func(s string) string {
		h := newHash()
		_, _ = io.WriteString(h, s)
		return hex.EncodeToString(h.Sum(nil))
	}

	var rb [8]byte
	_, _ = rand.Read(rb[:])
	cnonce := hex.EncodeToString(rb[:])
	nc := "00000001"

	ha1 := hHex(user + ":" + realm + ":" + pass)
	if strings.HasSuffix(alg, "-SESS") {
		ha1 = hHex(ha1 + ":" + nonce + ":" + cnonce)
	}
	ha2 := hHex(strings.ToUpper(method) + ":" + uri)

	qop := ""
	if rawQop := params["qop"]; rawQop != "" {
		for _, tok := range strings.Split(rawQop, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "auth") {
				qop = "auth"
				break
			}
		}
	}

	var respHash string
	if qop != "" {
		respHash = hHex(ha1 + ":" + nonce + ":" + nc + ":" + cnonce + ":" + qop + ":" + ha2)
	} else {
		respHash = hHex(ha1 + ":" + nonce + ":" + ha2)
	}

	var b strings.Builder
	fmt.Fprintf(&b, `Digest username=%q, realm=%q, nonce=%q, uri=%q, response=%q`, user, realm, nonce, uri, respHash)
	if params["algorithm"] != "" {
		fmt.Fprintf(&b, `, algorithm=%s`, params["algorithm"])
	}
	if op := params["opaque"]; op != "" {
		fmt.Fprintf(&b, `, opaque=%q`, op)
	}
	if qop != "" {
		fmt.Fprintf(&b, `, qop=%s, nc=%s, cnonce=%q`, qop, nc, cnonce)
	}
	return b.String(), true
}

func parseDigestParams(s string) map[string]string {
	out := make(map[string]string)
	i, n := 0, len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == ',') {
			i++
		}
		kStart := i
		for i < n && s[i] != '=' && s[i] != ',' {
			i++
		}
		key := strings.ToLower(strings.TrimSpace(s[kStart:i]))
		if i >= n || s[i] != '=' {
			continue
		}
		i++ // skip '='
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		var val string
		if i < n && s[i] == '"' {
			i++
			var vb strings.Builder
			for i < n {
				if s[i] == '\\' && i+1 < n {
					vb.WriteByte(s[i+1])
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				vb.WriteByte(s[i])
				i++
			}
			val = vb.String()
		} else {
			vStart := i
			for i < n && s[i] != ',' {
				i++
			}
			val = strings.TrimSpace(s[vStart:i])
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}

type rateLimitReader struct {
	ctx   context.Context
	r     io.Reader
	bps   int64
	start time.Time
	total int64
}

func newRateLimitReader(ctx context.Context, r io.Reader, bytesPerSec int64) io.Reader {
	if bytesPerSec <= 0 {
		return r
	}
	return &rateLimitReader{ctx: ctx, r: r, bps: bytesPerSec, start: time.Now()}
}

func (rl *rateLimitReader) Read(p []byte) (int, error) {
	// Cap each read chunk so rate limiting stays smooth even at low rates (e.g. 10K/s).
	maxChunk := int(rl.bps / 4)
	if maxChunk < 1024 {
		maxChunk = 1024
	}
	if len(p) > maxChunk {
		p = p[:maxChunk]
	}
	n, err := rl.r.Read(p)
	if n > 0 {
		rl.total += int64(n)
		wantElapsed := time.Duration(float64(rl.total) / float64(rl.bps) * float64(time.Second))
		if sleep := wantElapsed - time.Since(rl.start); sleep > 0 {
			timer := time.NewTimer(sleep)
			select {
			case <-rl.ctx.Done():
				timer.Stop()
				return n, rl.ctx.Err()
			case <-timer.C:
			}
		}
	}
	return n, err
}

// CertInfo describes one certificate in a TLS chain.
type CertInfo struct {
	Subject   string   `json:"subject"`
	Issuer    string   `json:"issuer"`
	NotBefore string   `json:"not_before"`
	NotAfter  string   `json:"not_after"`
	DaysLeft  int      `json:"days_left"`
	SANs      []string `json:"sans,omitempty"`
	IsCA      bool     `json:"is_ca,omitempty"`
}

// CertReport holds compact TLS handshake and certificate chain inspection results.
type CertReport struct {
	Host        string     `json:"host"`
	RemoteAddr  string     `json:"remote_addr"`
	TLSVersion  string     `json:"tls_version"`
	ALPN        string     `json:"alpn,omitempty"`
	CipherSuite string     `json:"cipher_suite"`
	Verified    bool       `json:"verified"`
	VerifyError string     `json:"verify_error,omitempty"`
	Chain       []CertInfo `json:"chain"`
	DurationMs  int64      `json:"duration_ms"`
}

// InspectCert performs a TLS handshake and inspects the peer certificate chain without HTTP overhead.
func InspectCert(ctx context.Context, rawTarget, serverName string, insecure bool, timeout time.Duration) (*CertReport, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	target := strings.TrimSpace(rawTarget)
	target = strings.TrimPrefix(target, "https://")
	target = strings.TrimPrefix(target, "http://")
	if idx := strings.IndexByte(target, '/'); idx >= 0 {
		target = target[:idx]
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		host = strings.Trim(target, "[]")
		port = "443"
	}
	if host == "" {
		return nil, fmt.Errorf("empty host")
	}
	if serverName == "" {
		serverName = host
	}

	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	t0 := time.Now()
	d := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: timeout},
		Config: &tls.Config{
			ServerName:         serverName,
			InsecureSkipVerify: true, //nolint:gosec // inspect cert even when expired/self-signed, then verify explicitly below
			NextProtos:         []string{"h2", "http/1.1"},
		},
	}
	conn, err := d.DialContext(dialCtx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	tConn := conn.(*tls.Conn)
	state := tConn.ConnectionState()

	rep := &CertReport{
		Host:        net.JoinHostPort(host, port),
		RemoteAddr:  conn.RemoteAddr().String(),
		TLSVersion:  tlsVersionName(state.Version),
		ALPN:        state.NegotiatedProtocol,
		CipherSuite: tls.CipherSuiteName(state.CipherSuite),
		DurationMs:  time.Since(t0).Milliseconds(),
	}

	// Explicit chain verification using system roots so expired/untrusted certs still report full details.
	if len(state.PeerCertificates) > 0 {
		intermediates := x509.NewCertPool()
		for _, ic := range state.PeerCertificates[1:] {
			intermediates.AddCert(ic)
		}
		verifyOpts := x509.VerifyOptions{
			DNSName:       serverName,
			Intermediates: intermediates,
		}
		if _, vErr := state.PeerCertificates[0].Verify(verifyOpts); vErr != nil {
			rep.Verified = false
			rep.VerifyError = vErr.Error()
		} else {
			rep.Verified = true
		}
	}
	if insecure && !rep.Verified && rep.VerifyError != "" {
		rep.VerifyError += " (ignored via -k)"
	}

	for _, c := range state.PeerCertificates {
		subj := c.Subject.CommonName
		if subj == "" && len(c.Subject.Organization) > 0 {
			subj = c.Subject.Organization[0]
		}
		iss := c.Issuer.CommonName
		if iss == "" && len(c.Issuer.Organization) > 0 {
			iss = c.Issuer.Organization[0]
		}
		ci := CertInfo{
			Subject:   subj,
			Issuer:    iss,
			NotBefore: c.NotBefore.UTC().Format("2006-01-02"),
			NotAfter:  c.NotAfter.UTC().Format("2006-01-02"),
			DaysLeft:  int(time.Until(c.NotAfter).Hours() / 24),
			IsCA:      c.IsCA,
		}
		if len(c.DNSNames) > 0 {
			limit := len(c.DNSNames)
			if limit > 12 {
				limit = 12
			}
			ci.SANs = append([]string(nil), c.DNSNames[:limit]...)
		}
		rep.Chain = append(rep.Chain, ci)
	}
	return rep, nil
}

// FormatCertReport renders a compact 5-8 line certificate chain summary (~80 tokens vs 120 lines of openssl).
func FormatCertReport(r *CertReport) string {
	var b strings.Builder
	status := "OK"
	if !r.Verified {
		status = "INVALID"
	}
	fmt.Fprintf(&b, "cert: %s (%s) · %dms · %s", security.StripANSI(r.Host), security.StripANSI(r.RemoteAddr), r.DurationMs, status)
	fmt.Fprintf(&b, "\ntls: %s", security.StripANSI(r.TLSVersion))
	if r.ALPN != "" {
		b.WriteString(" · alpn=" + security.StripANSI(r.ALPN))
	}
	if r.CipherSuite != "" {
		b.WriteString(" · " + security.StripANSI(r.CipherSuite))
	}
	if r.VerifyError != "" {
		fmt.Fprintf(&b, "\nverify_error: %s", security.StripANSI(r.VerifyError))
	}
	for i, c := range r.Chain {
		role := "leaf"
		if i > 0 {
			if c.Subject == c.Issuer {
				role = "root"
			} else {
				role = "intermediate"
			}
		}
		fmt.Fprintf(&b, "\n  [%d %s] cn=%q · issuer=%q · exp=%s (%dd)", i, role, security.StripANSI(c.Subject), security.StripANSI(c.Issuer), c.NotAfter, c.DaysLeft)
		if i == 0 && len(c.SANs) > 0 {
			cleanSANs := make([]string, len(c.SANs))
			for j, s := range c.SANs {
				cleanSANs[j] = security.StripANSI(s)
			}
			fmt.Fprintf(&b, "\n    sans: %s", strings.Join(cleanSANs, ", "))
		}
	}
	return b.String()
}
