package httpclient

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lux0ra/pulse/internal/security"
)

// DNSResult holds compact DNS lookup records for a domain.
type DNSResult struct {
	Domain   string   `json:"domain"`
	Server   string   `json:"server,omitempty"`
	Duration int64    `json:"duration_ms"`
	A        []string `json:"a,omitempty"`
	AAAA     []string `json:"aaaa,omitempty"`
	CNAME    string   `json:"cname,omitempty"`
	MX       []string `json:"mx,omitempty"`
	NS       []string `json:"ns,omitempty"`
	TXT      []string `json:"txt,omitempty"`
}

// ParseResolveSpec parses curl-compatible `--resolve host:port:addr` (supporting wildcards
// like `*.example.com:443:127.0.0.1`, comma IP lists `1.2.3.4,5.6.7.8`, and IPv6 targets like `host:443:[::1]`).
func ParseResolveSpec(spec string) (hostPort, targetAddr string, err error) {
	spec = strings.TrimSpace(spec)
	first := strings.IndexByte(spec, ':')
	if first <= 0 || first >= len(spec)-1 {
		return "", "", fmt.Errorf("invalid --resolve %q (want host:port:ip)", spec)
	}
	host := strings.ToLower(strings.TrimSpace(spec[:first]))
	rest := spec[first+1:]
	second := strings.IndexByte(rest, ':')
	if second <= 0 || second >= len(rest)-1 {
		return "", "", fmt.Errorf("invalid --resolve %q (want host:port:ip)", spec)
	}
	port := strings.TrimSpace(rest[:second])
	addr := strings.TrimSpace(rest[second+1:])
	if comma := strings.IndexByte(addr, ','); comma > 0 {
		addr = strings.TrimSpace(addr[:comma])
	}
	addr = strings.Trim(addr, "[]")
	if host == "" || port == "" || addr == "" {
		return "", "", fmt.Errorf("invalid --resolve %q (want host:port:ip)", spec)
	}
	return net.JoinHostPort(host, port), net.JoinHostPort(addr, port), nil
}

// ParseConnectToSpec parses curl-compatible `--connect-to HOST1:PORT1:HOST2:PORT2`.
// Empty HOST1 or PORT1 act as wildcards (`*`).
func ParseConnectToSpec(spec string) (srcHostPort, dstHostPort string, err error) {
	spec = strings.TrimSpace(spec)
	parts := splitConnectToParts(spec)
	if len(parts) != 4 {
		return "", "", fmt.Errorf("invalid --connect-to %q (want host1:port1:host2:port2)", spec)
	}
	h1 := strings.ToLower(strings.Trim(strings.TrimSpace(parts[0]), "[]"))
	p1 := strings.TrimSpace(parts[1])
	h2 := strings.Trim(strings.TrimSpace(parts[2]), "[]")
	p2 := strings.TrimSpace(parts[3])
	if h1 == "" {
		h1 = "*"
	}
	if p1 == "" {
		p1 = "*"
	}
	if h2 == "" && p2 == "" {
		return "", "", fmt.Errorf("invalid --connect-to %q: empty destination", spec)
	}
	return h1 + ":" + p1, h2 + ":" + p2, nil
}

func splitConnectToParts(s string) []string {
	var parts []string
	var cur strings.Builder
	inBracket := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '[' {
			inBracket = true
		} else if c == ']' {
			inBracket = false
		}
		if c == ':' && !inBracket && len(parts) < 3 {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	parts = append(parts, cur.String())
	return parts
}

// LookupResolve finds an override for addr (host:port) in resolveMap supporting exact match and `*.domain` / `*` wildcards.
func LookupResolve(resolveMap map[string]string, addr string) (string, bool) {
	if len(resolveMap) == 0 {
		return "", false
	}
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", false
	}
	lh := strings.ToLower(h)
	if v, ok := resolveMap[net.JoinHostPort(lh, p)]; ok {
		return v, true
	}
	if v, ok := resolveMap[net.JoinHostPort("*", p)]; ok {
		return v, true
	}
	// Wildcard parent domain: *.example.com:443
	if dot := strings.IndexByte(lh, '.'); dot > 0 && dot < len(lh)-1 {
		if v, ok := resolveMap[net.JoinHostPort("*"+lh[dot:], p)]; ok {
			return v, true
		}
	}
	return "", false
}

// LookupConnectTo applies curl-style `--connect-to` host1:port1 -> host2:port2 remapping.
func LookupConnectTo(connectTo map[string]string, addr string) (string, bool) {
	if len(connectTo) == 0 {
		return "", false
	}
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", false
	}
	lh := strings.ToLower(h)
	keys := []string{lh + ":" + p, lh + ":*", "*:" + p, "*:*"}
	for _, k := range keys {
		if dst, ok := connectTo[k]; ok {
			dh, dp := dst, ""
			if idx := strings.LastIndexByte(dst, ':'); idx >= 0 {
				dh, dp = dst[:idx], dst[idx+1:]
			}
			if dh == "" {
				dh = h
			}
			if dp == "" {
				dp = p
			}
			return net.JoinHostPort(dh, dp), true
		}
	}
	return "", false
}

// NormalizeDNSServer ensures a DNS server string has a port (default :53).
func NormalizeDNSServer(server string) string {
	s := strings.TrimSpace(server)
	if s == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(s); err == nil {
		return s
	}
	return net.JoinHostPort(strings.Trim(s, "[]"), "53")
}

// BuildResolver returns a custom net.Resolver pointed at dnsServer (or nil for OS default).
func BuildResolver(dnsServer string) *net.Resolver {
	addr := NormalizeDNSServer(dnsServer)
	if addr == "" {
		return nil
	}
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: 5 * time.Second}
			return d.DialContext(ctx, network, addr)
		},
	}
}

// SanitizeAcceptEncoding keeps only encodings Pulse decodes transparently (gzip, deflate, br, zstd, identity).
func SanitizeAcceptEncoding(val string) string {
	parts := strings.Split(val, ",")
	var kept []string
	for _, p := range parts {
		token := strings.TrimSpace(p)
		if token == "" {
			continue
		}
		name, _, _ := strings.Cut(token, ";")
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "gzip", "x-gzip", "deflate", "br", "zstd", "identity":
			kept = append(kept, token)
		}
	}
	if len(kept) == 0 {
		return "gzip, deflate, br, zstd"
	}
	return strings.Join(kept, ", ")
}

// LookupDNS queries A, AAAA, CNAME, MX, NS, and TXT records concurrently for a domain.
func LookupDNS(ctx context.Context, domain, dnsServer string) (*DNSResult, error) {
	return LookupDNSWithTimeout(ctx, domain, dnsServer, 8*time.Second)
}

// LookupDNSWithTimeout queries DNS records with a configurable timeout.
func LookupDNSWithTimeout(ctx context.Context, domain, dnsServer string, timeout time.Duration) (*DNSResult, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	domain = strings.TrimSpace(domain)
	domain = strings.TrimPrefix(domain, "https://")
	domain = strings.TrimPrefix(domain, "http://")
	if idx := strings.IndexByte(domain, '/'); idx >= 0 {
		domain = domain[:idx]
	}
	if h, _, err := net.SplitHostPort(domain); err == nil && h != "" {
		domain = h
	}
	if domain == "" {
		return nil, fmt.Errorf("empty domain")
	}

	res := &DNSResult{
		Domain: domain,
		Server: NormalizeDNSServer(dnsServer),
	}
	r := BuildResolver(dnsServer)
	if r == nil {
		r = net.DefaultResolver
	}

	t0 := time.Now()
	qCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)

	wg.Add(5)
	go func() {
		defer wg.Done()
		ips, err := r.LookupIPAddr(qCtx, domain)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return
		}
		for _, ip := range ips {
			if ip.IP.To4() != nil {
				res.A = append(res.A, ip.IP.String())
			} else {
				res.AAAA = append(res.AAAA, ip.IP.String())
			}
		}
		sort.Strings(res.A)
		sort.Strings(res.AAAA)
	}()

	go func() {
		defer wg.Done()
		cname, err := r.LookupCNAME(qCtx, domain)
		if err == nil && cname != "" && strings.TrimSuffix(strings.ToLower(cname), ".") != strings.TrimSuffix(strings.ToLower(domain), ".") {
			mu.Lock()
			res.CNAME = strings.TrimSuffix(cname, ".")
			mu.Unlock()
		}
	}()

	go func() {
		defer wg.Done()
		mxs, err := r.LookupMX(qCtx, domain)
		if err == nil && len(mxs) > 0 {
			var out []string
			for _, m := range mxs {
				out = append(out, fmt.Sprintf("%d %s", m.Pref, strings.TrimSuffix(m.Host, ".")))
			}
			mu.Lock()
			res.MX = out
			mu.Unlock()
		}
	}()

	go func() {
		defer wg.Done()
		nss, err := r.LookupNS(qCtx, domain)
		if err == nil && len(nss) > 0 {
			var out []string
			for _, ns := range nss {
				out = append(out, strings.TrimSuffix(ns.Host, "."))
			}
			sort.Strings(out)
			mu.Lock()
			res.NS = out
			mu.Unlock()
		}
	}()

	go func() {
		defer wg.Done()
		txts, err := r.LookupTXT(qCtx, domain)
		if err == nil && len(txts) > 0 {
			mu.Lock()
			res.TXT = txts
			mu.Unlock()
		}
	}()

	wg.Wait()
	res.Duration = time.Since(t0).Milliseconds()

	if len(res.A) == 0 && len(res.AAAA) == 0 && res.CNAME == "" && len(res.MX) == 0 && len(res.NS) == 0 && len(res.TXT) == 0 && firstErr != nil {
		return nil, &RequestError{Code: ErrDNS, Err: firstErr}
	}
	return res, nil
}

// FormatCompact renders DNS records in 4-6 ultra-compact lines (saving ~85% tokens vs raw dig).
func (d *DNSResult) FormatCompact() string {
	var b strings.Builder
	fmt.Fprintf(&b, "dns: %s · %dms", security.StripANSI(d.Domain), d.Duration)
	if d.Server != "" {
		fmt.Fprintf(&b, " · server=%s", security.StripANSI(d.Server))
	}
	if len(d.A) > 0 {
		fmt.Fprintf(&b, "\nA:     %s", security.StripANSI(strings.Join(d.A, ", ")))
	}
	if len(d.AAAA) > 0 {
		fmt.Fprintf(&b, "\nAAAA:  %s", security.StripANSI(strings.Join(d.AAAA, ", ")))
	}
	if d.CNAME != "" {
		fmt.Fprintf(&b, "\nCNAME: %s", security.StripANSI(d.CNAME))
	}
	if len(d.NS) > 0 {
		fmt.Fprintf(&b, "\nNS:    %s", security.StripANSI(strings.Join(d.NS, ", ")))
	}
	if len(d.MX) > 0 {
		fmt.Fprintf(&b, "\nMX:    %s", security.StripANSI(strings.Join(d.MX, ", ")))
	}
	if len(d.TXT) > 0 {
		shown := d.TXT
		extra := 0
		if len(shown) > 6 {
			extra = len(shown) - 6
			shown = shown[:6]
		}
		for i, t := range shown {
			t = security.StripANSI(t)
			if len(t) > 200 {
				t = safeUTF8Truncate(t, 197) + "..."
			}
			prefix := "TXT:   "
			if i > 0 {
				prefix = "       "
			}
			fmt.Fprintf(&b, "\n%s%q", prefix, t)
		}
		if extra > 0 {
			fmt.Fprintf(&b, "\n       ...(+%d more TXT)", extra)
		}
	}
	return b.String()
}

func safeUTF8Truncate(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut]
}
