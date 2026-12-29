package httpclient

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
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

// ParseResolveSpec parses curl-compatible `--resolve host:port:addr` (supporting IPv6 targets like `host:443:[::1]`).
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
	addr = strings.Trim(addr, "[]")
	if host == "" || port == "" || addr == "" {
		return "", "", fmt.Errorf("invalid --resolve %q (want host:port:ip)", spec)
	}
	return net.JoinHostPort(host, port), net.JoinHostPort(addr, port), nil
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

// SanitizeAcceptEncoding removes unsupported compression tokens (like br, zstd) from
// user-supplied Accept-Encoding headers (e.g. pasted from Chrome DevTools) so servers
// respond with gzip/deflate that Pulse transparently decodes.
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
		case "gzip", "x-gzip", "deflate", "identity":
			kept = append(kept, token)
		}
	}
	if len(kept) == 0 {
		return "gzip, deflate"
	}
	return strings.Join(kept, ", ")
}

// LookupDNS queries A, AAAA, CNAME, MX, NS, and TXT records concurrently for a domain.
func LookupDNS(ctx context.Context, domain, dnsServer string) (*DNSResult, error) {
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
	qCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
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
	fmt.Fprintf(&b, "dns: %s · %dms", d.Domain, d.Duration)
	if d.Server != "" {
		fmt.Fprintf(&b, " · server=%s", d.Server)
	}
	if len(d.A) > 0 {
		fmt.Fprintf(&b, "\nA:     %s", strings.Join(d.A, ", "))
	}
	if len(d.AAAA) > 0 {
		fmt.Fprintf(&b, "\nAAAA:  %s", strings.Join(d.AAAA, ", "))
	}
	if d.CNAME != "" {
		fmt.Fprintf(&b, "\nCNAME: %s", d.CNAME)
	}
	if len(d.NS) > 0 {
		fmt.Fprintf(&b, "\nNS:    %s", strings.Join(d.NS, ", "))
	}
	if len(d.MX) > 0 {
		fmt.Fprintf(&b, "\nMX:    %s", strings.Join(d.MX, ", "))
	}
	if len(d.TXT) > 0 {
		shown := d.TXT
		extra := 0
		if len(shown) > 6 {
			extra = len(shown) - 6
			shown = shown[:6]
		}
		for i, t := range shown {
			if len(t) > 100 {
				t = t[:97] + "..."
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
