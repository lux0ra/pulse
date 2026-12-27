package curl

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
)

// Parsed represents a curl command converted into Pulse's request structure.
type Parsed struct {
	Method    string
	URL       string
	Headers   map[string]string
	Body      string
	BasicAuth string
	ProxyURL  string
	Insecure  bool
	Follow    bool
}

// Parse converts a raw curl command string (from docs or Chrome DevTools "Copy as cURL") into Parsed.
func Parse(command string) (*Parsed, error) {
	tokens := shellSplit(command)
	return ParseTokens(tokens)
}

// ParseTokens converts already shell-split argv tokens into Parsed without losing quoting.
func ParseTokens(tokens []string) (*Parsed, error) {
	if len(tokens) == 0 {
		return nil, fmt.Errorf("empty curl command")
	}
	if strings.EqualFold(tokens[0], "curl") {
		tokens = tokens[1:]
	}
	p := &Parsed{
		Headers: make(map[string]string),
	}
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		// Support --flag=value syntax.
		var inlineVal string
		hasInline := false
		if strings.HasPrefix(tok, "--") {
			if fl, val, ok := strings.Cut(tok, "="); ok {
				tok = fl
				inlineVal = val
				hasInline = true
			}
		}
		next := func() string {
			if hasInline {
				return inlineVal
			}
			if i+1 < len(tokens) {
				i++
				return tokens[i]
			}
			return ""
		}
		switch tok {
		case "-X", "--request":
			p.Method = strings.ToUpper(next())
		case "-H", "--header":
			hv := next()
			if k, v, ok := strings.Cut(hv, ":"); ok {
				p.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		case "-d", "--data", "--data-raw", "--data-binary", "--data-ascii", "--data-urlencode":
			v := next()
			if p.Body != "" {
				p.Body += "&" + v
			} else {
				p.Body = v
			}
			if p.Method == "" {
				p.Method = http.MethodPost
			}
		case "-u", "--user":
			p.BasicAuth = next()
		case "--oauth2-bearer":
			p.Headers["Authorization"] = "Bearer " + next()
		case "-x", "--proxy":
			p.ProxyURL = next()
		case "-U", "--proxy-user":
			_ = next() // consume secret proxy-user arg so it never gets parsed as URL
		case "-k", "--insecure":
			p.Insecure = true
		case "-L", "--location":
			p.Follow = true
		case "--url":
			p.URL = next()
		case "-A", "--user-agent":
			p.Headers["User-Agent"] = next()
		case "-b", "--cookie":
			p.Headers["Cookie"] = next()
		case "-e", "--referer":
			p.Headers["Referer"] = next()
		case "-o", "--output", "-c", "--cookie-jar", "-m", "--max-time", "--connect-timeout", "--cert", "--key", "--cacert", "--unix-socket", "-w", "--write-out":
			_ = next() // consume known value-taking flags cleanly
		case "-s", "-S", "-sS", "-i", "-v", "-f", "--fail", "--compressed", "--silent", "--show-error", "--http2", "--http1.1":
			// ignore boolean output flags
		default:
			if strings.HasPrefix(tok, "-") {
				continue
			}
			if p.URL == "" {
				p.URL = tok
			}
		}
	}
	if p.URL == "" {
		return nil, fmt.Errorf("no URL found in curl command")
	}
	if p.Method == "" {
		p.Method = http.MethodGet
	}
	return p, nil
}

// ToPulseCommand formats a Parsed curl command as a clean, secret-redacted `pulse` CLI invocation.
func (p *Parsed) ToPulseCommand() string {
	red := security.NewRedactor()
	safeURL := red.RedactURL(p.URL)
	parts := []string{"pulse", strings.ToLower(p.Method), shellQuote(safeURL)}
	keys := make([]string, 0, len(p.Headers))
	for k := range p.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := p.Headers[k]
		if security.IsSensitiveHeader(k) {
			val = "${" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")) + "}"
		}
		parts = append(parts, "-H", shellQuote(k+": "+val))
	}
	if p.BasicAuth != "" {
		parts = append(parts, "-u", "'${USER}:${PASS}'")
	}
	if p.ProxyURL != "" {
		parts = append(parts, "--proxy", shellQuote(red.RedactURL(p.ProxyURL)))
	}
	if p.Body != "" {
		parts = append(parts, "-d", shellQuote(p.Body))
	}
	if p.Insecure {
		parts = append(parts, "-k")
	}
	return strings.Join(parts, " ")
}

// ToYAML renders a Parsed curl command as a reusable, secret-redacted Pulse YAML collection snippet.
func (p *Parsed) ToYAML(name string) (string, error) {
	if name == "" {
		name = "imported-request"
	}
	red := security.NewRedactor()
	safeHeaders := make(map[string]string, len(p.Headers))
	for k, v := range p.Headers {
		if security.IsSensitiveHeader(k) {
			safeHeaders[k] = "{{" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")) + "}}"
		} else {
			safeHeaders[k] = v
		}
	}
	spec := collection.RequestSpec{
		Name:    name,
		Method:  p.Method,
		URL:     red.RedactURL(p.URL),
		Headers: safeHeaders,
	}
	if p.Body != "" {
		spec.Body = p.Body
	}
	b, err := yaml.Marshal([]collection.RequestSpec{spec})
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ExportCurl generates a reproducible, secret-redacted, properly quoted curl command from cached metadata.
func ExportCurl(meta store.EntryMeta) string {
	method := meta.Method
	if !isSafeHTTPToken(method) {
		method = shellQuote(method)
	}
	parts := []string{"curl", "-X", method, shellQuote(meta.URL)}
	return strings.Join(parts, " ")
}

func isSafeHTTPToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellSplit splits a shell command line respecting single quotes, double quotes, and backslash escapes.
func shellSplit(s string) []string {
	s = strings.ReplaceAll(s, "\\\n", " ")
	s = strings.ReplaceAll(s, "\\\r\n", " ")

	var (
		args  []string
		cur   strings.Builder
		inS   bool
		inD   bool
		esc   bool
		hasTk bool
	)
	flush := func() {
		if hasTk {
			args = append(args, cur.String())
			cur.Reset()
			hasTk = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			cur.WriteByte(c)
			esc = false
			hasTk = true
			continue
		}
		if inS {
			if c == '\'' {
				inS = false
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		if inD {
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inD = false
			} else {
				cur.WriteByte(c)
			}
			continue
		}
		switch c {
		case '\\':
			esc = true
			hasTk = true
		case '\'':
			inS = true
			hasTk = true
		case '"':
			inD = true
			hasTk = true
		case ' ', '\t', '\n', '\r':
			flush()
		default:
			cur.WriteByte(c)
			hasTk = true
		}
	}
	flush()
	return args
}
