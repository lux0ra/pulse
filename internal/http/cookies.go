package httpclient

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/lux0ra/pulse/internal/fsutil"
	"github.com/lux0ra/pulse/internal/security"
)

// NewCookieJar creates an RFC 6265 cookie jar protected by the Public Suffix List.
func NewCookieJar() (*cookiejar.Jar, error) {
	return cookiejar.New(&cookiejar.Options{
		PublicSuffixList: publicsuffix.List,
	})
}

// IsInlineCookieSpec reports whether a -b/--cookie argument should be treated as an inline
// "name=value; ..." header rather than a file path (matches curl semantics).
func IsInlineCookieSpec(spec string) bool {
	if !strings.Contains(spec, "=") {
		return false
	}
	if _, err := os.Stat(spec); err == nil {
		return false
	}
	return true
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

func newCookieStore() *cookieStore {
	return &cookieStore{byURL: make(map[string][]*http.Cookie)}
}

// loadCookieFile loads either Pulse JSON cookies or curl/wget Netscape cookies.txt into jar.
func loadCookieFile(jar *cookiejar.Jar, path string, redactor *security.Redactor) *cookieStore {
	cs := newCookieStore()
	if path == "" {
		return cs
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cs
	}
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return cs
	}
	now := time.Now()

	// 1. Try Pulse JSON format first.
	if strings.HasPrefix(trimmed, "[") {
		var entries []savedCookie
		if err := json.Unmarshal(data, &entries); err == nil {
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
					if jar != nil {
						jar.SetCookies(u, live)
					}
				}
			}
			return cs
		}
	}

	// 2. Parse Netscape cookies.txt format (tab-separated 7 columns, supports #HttpOnly_ prefix).
	sc := bufio.NewScanner(strings.NewReader(trimmed))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		httpOnly := false
		if strings.HasPrefix(line, "#HttpOnly_") {
			httpOnly = true
			line = strings.TrimPrefix(line, "#HttpOnly_")
		} else if strings.HasPrefix(line, "#") {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) < 7 {
			continue
		}
		domain := strings.TrimSpace(cols[0])
		pathVal := strings.TrimSpace(cols[2])
		secure := strings.EqualFold(strings.TrimSpace(cols[3]), "TRUE")
		expSec, _ := strconv.ParseInt(strings.TrimSpace(cols[4]), 10, 64)
		name := cols[5]
		value := cols[6]
		if domain == "" || name == "" {
			continue
		}
		var exp time.Time
		if expSec > 0 {
			exp = time.Unix(expSec, 0).UTC()
			if exp.Before(now) {
				continue
			}
		}
		host := strings.TrimPrefix(domain, ".")
		scheme := "http"
		if secure {
			scheme = "https"
		}
		u := &url.URL{Scheme: scheme, Host: host, Path: pathVal}
		ck := &http.Cookie{
			Name:     name,
			Value:    value,
			Path:     pathVal,
			Domain:   domain,
			Expires:  exp,
			Secure:   secure,
			HttpOnly: httpOnly,
		}
		if redactor != nil && len(value) >= 6 {
			redactor.Register("COOKIE_"+strings.ToUpper(name), value)
		}
		origin := scheme + "://" + host
		cs.byURL[origin] = append(cs.byURL[origin], ck)
		if jar != nil {
			jar.SetCookies(u, []*http.Cookie{ck})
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
		dom := c.Domain
		if dom == "" {
			dom = u.Hostname()
		}
		byKey[dom+"|"+c.Name+"|"+c.Path] = c
	}
	now := time.Now()
	for _, c := range incoming {
		if c == nil {
			continue
		}
		dom := c.Domain
		if dom == "" {
			dom = u.Hostname()
		}
		key := dom + "|" + c.Name + "|" + c.Path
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

func (cs *cookieStore) save(path string, stdout io.Writer) error {
	if cs == nil || (!cs.changed && path != "-") {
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

	// Write Netscape format if target ends with .txt or is stdout ("-"); JSON otherwise.
	if path == "-" || strings.HasSuffix(strings.ToLower(path), ".txt") {
		var b strings.Builder
		b.WriteString("# Netscape HTTP Cookie File\n")
		for _, entry := range out {
			u, _ := url.Parse(entry.URL)
			defaultHost := ""
			if u != nil {
				defaultHost = u.Hostname()
			}
			for _, ck := range entry.Cookies {
				dom := ck.Domain
				if dom == "" {
					dom = defaultHost
				}
				incSub := "FALSE"
				if strings.HasPrefix(dom, ".") {
					incSub = "TRUE"
				}
				p := ck.Path
				if p == "" {
					p = "/"
				}
				sec := "FALSE"
				if ck.Secure {
					sec = "TRUE"
				}
				var exp int64
				if !ck.Expires.IsZero() {
					exp = ck.Expires.Unix()
				}
				prefix := ""
				if ck.HttpOnly {
					prefix = "#HttpOnly_"
				}
				fmt.Fprintf(&b, "%s%s\t%s\t%s\t%s\t%d\t%s\t%s\n", prefix, dom, incSub, p, sec, exp, ck.Name, ck.Value)
			}
		}
		if path == "-" {
			if stdout == nil {
				stdout = os.Stdout
			}
			_, err := io.WriteString(stdout, b.String())
			return err
		}
		return fsutil.AtomicWriteFile(path, []byte(b.String()), 0o600)
	}

	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return fsutil.AtomicWriteFile(path, b, 0o600)
}

// DefaultNetrcPath returns ~/.netrc (or ~/_netrc on Windows fallback).
func DefaultNetrcPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	p := filepath.Join(home, ".netrc")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	alt := filepath.Join(home, "_netrc")
	if _, err := os.Stat(alt); err == nil {
		return alt
	}
	return p
}

// LookupNetrc looks up login/password for targetHost in a standard .netrc file (strictly opt-in).
func LookupNetrc(path, targetHost string) (login, password string, ok bool) {
	if path == "" {
		path = DefaultNetrcPath()
	}
	if path == "" || targetHost == "" {
		return "", "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", false
	}
	targetHost = strings.ToLower(strings.TrimSpace(targetHost))

	tokens := tokenizeNetrc(string(data))
	var (
		inMatch       bool
		inDefault     bool
		defLogin      string
		defPassword   string
		hasDefault    bool
		matchLogin    string
		matchPassword string
		hasMatch      bool
	)
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch tok {
		case "machine":
			if hasMatch && matchLogin != "" {
				return matchLogin, matchPassword, true
			}
			inDefault = false
			inMatch = false
			if i+1 < len(tokens) {
				i++
				if strings.EqualFold(tokens[i], targetHost) {
					inMatch = true
					hasMatch = true
				}
			}
		case "default":
			if hasMatch && matchLogin != "" {
				return matchLogin, matchPassword, true
			}
			inMatch = false
			inDefault = true
			hasDefault = true
		case "login":
			if i+1 < len(tokens) {
				i++
				if inMatch {
					matchLogin = tokens[i]
				} else if inDefault {
					defLogin = tokens[i]
				}
			}
		case "password":
			if i+1 < len(tokens) {
				i++
				if inMatch {
					matchPassword = tokens[i]
				} else if inDefault {
					defPassword = tokens[i]
				}
			}
		case "account":
			if i+1 < len(tokens) {
				i++
			}
		}
	}
	if hasMatch && matchLogin != "" {
		return matchLogin, matchPassword, true
	}
	if hasDefault && defLogin != "" {
		return defLogin, defPassword, true
	}
	return "", "", false
}

func tokenizeNetrc(src string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(src))
	inMacro := false
	for sc.Scan() {
		line := sc.Text()
		if inMacro {
			if strings.TrimSpace(line) == "" {
				inMacro = false
			}
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "macdef ") || strings.HasPrefix(trimmed, "macdef\t") {
			inMacro = true
			continue
		}
		out = append(out, strings.Fields(trimmed)...)
	}
	return out
}
