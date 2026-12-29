package curl

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lux0ra/pulse/internal/collection"
	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
)

// Parsed represents a curl command converted into Pulse's request structure.
type Parsed struct {
	Method         string
	URL            string
	Headers        map[string]string
	MultiHeaders   []string // preserves repeated headers like -H "X: 1" -H "X: 2"
	Body           string
	DataRaw        bool
	ForceGet       bool
	JSONBody       bool
	FormFields     []string
	UploadFile     string
	BasicAuth      string
	ProxyURL       string
	ProxyUser      string
	Insecure       bool
	Follow         bool
	Fail           bool
	HTTP1          bool
	OutputFile     string
	CookieIn       string
	CookieOut      string
	MaxTime        string
	ConnectTimeout string
	CertFile       string
	KeyFile        string
	CACertFile     string
	UnixSocket     string
	Resolve        []string
	ConnectTo      []string
}

// Parse converts a raw curl command string (from docs or Chrome DevTools "Copy as cURL") into Parsed.
func Parse(command string) (*Parsed, error) {
	tokens := shellSplit(command)
	return ParseTokens(tokens)
}

// expandCurlShortToken splits attached/combined short curl flags like `-XPOST`, `-sSL`, `-HContent-Type: a/b`.
func expandCurlShortTokens(tokens []string) []string {
	valueShorts := "XHduAxUFmowbcDerTCKE"
	out := make([]string, 0, len(tokens))
	afterDashDash := false
	for _, tok := range tokens {
		if afterDashDash || !strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "--") || len(tok) <= 2 {
			if tok == "--" {
				afterDashDash = true
			}
			out = append(out, tok)
			continue
		}
		flags := tok[1:]
		for j := 0; j < len(flags); j++ {
			ch := flags[j]
			out = append(out, "-"+string(ch))
			if strings.IndexByte(valueShorts, ch) >= 0 {
				if j+1 < len(flags) {
					out = append(out, flags[j+1:])
				}
				break
			}
		}
	}
	return out
}

// ParseTokens converts already shell-split argv tokens into Parsed without losing quoting.
func ParseTokens(tokens []string) (*Parsed, error) {
	if len(tokens) == 0 {
		return nil, fmt.Errorf("empty curl command")
	}
	if strings.EqualFold(tokens[0], "curl") || strings.EqualFold(tokens[0], "curl.exe") {
		tokens = tokens[1:]
	}
	tokens = expandCurlShortTokens(tokens)
	p := &Parsed{
		Headers: make(map[string]string),
	}
	afterDashDash := false
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if afterDashDash {
			if p.URL == "" {
				p.URL = tok
			}
			continue
		}
		if tok == "--" {
			afterDashDash = true
			continue
		}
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
		case "-I", "--head":
			p.Method = http.MethodHead
		case "-G", "--get":
			p.ForceGet = true
		case "-H", "--header":
			hv := next()
			if k, v, ok := strings.Cut(hv, ":"); ok {
				ck := strings.TrimSpace(k)
				cv := strings.TrimSpace(v)
				p.Headers[ck] = cv
				p.MultiHeaders = append(p.MultiHeaders, ck+": "+cv)
			}
		case "-d", "--data", "--data-binary", "--data-ascii":
			v := next()
			if p.Body != "" {
				p.Body += "&" + v
			} else {
				p.Body = v
			}
			if p.Method == "" {
				p.Method = http.MethodPost
			}
		case "--data-raw":
			v := next()
			p.DataRaw = true
			if p.Body != "" {
				p.Body += "&" + v
			} else {
				p.Body = v
			}
			if p.Method == "" {
				p.Method = http.MethodPost
			}
		case "--data-urlencode":
			v := next()
			enc := encodeCurlFormParam(v)
			if p.Body != "" {
				p.Body += "&" + enc
			} else {
				p.Body = enc
			}
			if p.Method == "" {
				p.Method = http.MethodPost
			}
		case "--json":
			v := next()
			p.JSONBody = true
			p.Body = v
			if p.Headers["Content-Type"] == "" {
				p.Headers["Content-Type"] = "application/json"
			}
			if p.Method == "" {
				p.Method = http.MethodPost
			}
		case "-F", "--form", "--form-string":
			p.FormFields = append(p.FormFields, next())
			if p.Method == "" {
				p.Method = http.MethodPost
			}
		case "-T", "--upload-file":
			p.UploadFile = next()
			if p.Method == "" {
				p.Method = http.MethodPut
			}
		case "-u", "--user":
			p.BasicAuth = next()
		case "--oauth2-bearer":
			p.Headers["Authorization"] = "Bearer " + next()
		case "-x", "--proxy":
			p.ProxyURL = next()
		case "--socks5":
			p.ProxyURL = "socks5://" + strings.TrimPrefix(next(), "socks5://")
		case "--socks5-hostname":
			p.ProxyURL = "socks5h://" + strings.TrimPrefix(next(), "socks5h://")
		case "-U", "--proxy-user":
			p.ProxyUser = next()
		case "-k", "--insecure":
			p.Insecure = true
		case "-L", "--location":
			p.Follow = true
		case "-f", "--fail", "--fail-with-body":
			p.Fail = true
		case "--http1.1":
			p.HTTP1 = true
		case "--url":
			p.URL = next()
		case "-A", "--user-agent":
			p.Headers["User-Agent"] = next()
		case "-b", "--cookie":
			p.CookieIn = next()
		case "-c", "--cookie-jar":
			p.CookieOut = next()
		case "-e", "--referer":
			p.Headers["Referer"] = next()
		case "-o", "--output":
			p.OutputFile = next()
		case "-m", "--max-time":
			p.MaxTime = next()
		case "--connect-timeout":
			p.ConnectTimeout = next()
		case "--cert", "-E":
			p.CertFile = next()
		case "--key":
			p.KeyFile = next()
		case "--cacert":
			p.CACertFile = next()
		case "--unix-socket":
			p.UnixSocket = next()
		case "--resolve":
			p.Resolve = append(p.Resolve, next())
		case "--connect-to":
			p.ConnectTo = append(p.ConnectTo, next())
		case "-w", "--write-out", "-D", "--dump-header", "-r", "--range", "-C", "--continue-at",
			"--retry", "--retry-delay", "--retry-max-time", "--max-redirs", "--noproxy",
			"--dns-servers", "--interface", "--limit-rate", "--pass", "--pinnedpubkey",
			"-K", "--config", "--netrc-file", "--socks4", "--socks4a", "--tls-max":
			_ = next() // consume value-taking flags cleanly so their value never leaks into p.URL
		case "-s", "-S", "-i", "-v", "-4", "-6", "-O", "-n", "--netrc", "--netrc-optional",
			"--compressed", "--silent", "--show-error", "--http2", "--http3", "--tlsv1.2", "--tlsv1.3", "--globoff", "-g":
			// boolean flags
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
	if p.ForceGet {
		p.Method = http.MethodGet
	}
	if p.Method == "" {
		p.Method = http.MethodGet
	}
	return p, nil
}

func encodeCurlFormParam(v string) string {
	if k, val, ok := strings.Cut(v, "="); ok {
		if k == "" {
			return url.QueryEscape(val)
		}
		return k + "=" + url.QueryEscape(val)
	}
	return url.QueryEscape(v)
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
	if p.CookieIn != "" {
		parts = append(parts, "-b", shellQuote(red.RedactString(p.CookieIn)))
	}
	if p.CookieOut != "" {
		parts = append(parts, "-c", shellQuote(p.CookieOut))
	}
	for _, f := range p.FormFields {
		parts = append(parts, "-F", shellQuote(f))
	}
	if p.UploadFile != "" {
		parts = append(parts, "-T", shellQuote(p.UploadFile))
	}
	if p.Body != "" {
		flag := "-d"
		if p.DataRaw && strings.HasPrefix(p.Body, "@") {
			flag = "--data-raw"
		}
		parts = append(parts, flag, shellQuote(p.Body))
	}
	if p.ForceGet {
		parts = append(parts, "-G")
	}
	if p.OutputFile != "" {
		parts = append(parts, "-o", shellQuote(p.OutputFile))
	}
	if p.MaxTime != "" {
		parts = append(parts, "-m", shellQuote(p.MaxTime))
	}
	if p.ConnectTimeout != "" {
		parts = append(parts, "--connect-timeout", shellQuote(p.ConnectTimeout))
	}
	if p.CertFile != "" {
		parts = append(parts, "--cert", shellQuote(p.CertFile))
	}
	if p.KeyFile != "" {
		parts = append(parts, "--key", shellQuote(p.KeyFile))
	}
	if p.CACertFile != "" {
		parts = append(parts, "--cacert", shellQuote(p.CACertFile))
	}
	if p.UnixSocket != "" {
		parts = append(parts, "--unix-socket", shellQuote(p.UnixSocket))
	}
	for _, r := range p.Resolve {
		parts = append(parts, "--resolve", shellQuote(r))
	}
	for _, ct := range p.ConnectTo {
		parts = append(parts, "--connect-to", shellQuote(ct))
	}
	if p.HTTP1 {
		parts = append(parts, "--http1.1")
	}
	if p.Fail {
		parts = append(parts, "-f")
	}
	if p.Insecure {
		parts = append(parts, "-k")
	}
	if !p.Follow {
		parts = append(parts, "--no-follow")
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

// ExportCurl generates a reproducible, secret-redacted, properly quoted curl command from cached metadata,
// including redacted request headers and request body when recorded.
func ExportCurl(meta store.EntryMeta) string {
	method := meta.Method
	if !isSafeHTTPToken(method) {
		method = shellQuote(method)
	}
	parts := []string{"curl", "-X", method, shellQuote(meta.URL)}
	if len(meta.ReqHeaders) > 0 {
		keys := make([]string, 0, len(meta.ReqHeaders))
		for k := range meta.ReqHeaders {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			for _, v := range meta.ReqHeaders[k] {
				parts = append(parts, "-H", shellQuote(k+": "+v))
			}
		}
	}
	if meta.ReqBody != "" {
		parts = append(parts, "--data-raw", shellQuote(meta.ReqBody))
	}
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

// shellSplit splits a shell command line respecting single quotes, double quotes,
// ANSI-C $'...' quotes (used by Chrome DevTools "Copy as cURL"), and backslash escapes.
func shellSplit(s string) []string {
	s = strings.ReplaceAll(s, "\\\n", " ")
	s = strings.ReplaceAll(s, "\\\r\n", " ")

	var (
		args  []string
		cur   strings.Builder
		inS   bool
		inD   bool
		inAC  bool // ANSI-C $'...'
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
		if inAC {
			if c == '\'' {
				inAC = false
				continue
			}
			if c == '\\' && i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					cur.WriteByte('\n')
				case 'r':
					cur.WriteByte('\r')
				case 't':
					cur.WriteByte('\t')
				case '\'', '"', '\\':
					cur.WriteByte(s[i])
				case 'x':
					if i+2 < len(s) {
						if b, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
							cur.WriteByte(byte(b))
							i += 2
							continue
						}
					}
					cur.WriteString(`\x`)
				case 'u':
					if i+4 < len(s) {
						if r, err := strconv.ParseUint(s[i+1:i+5], 16, 32); err == nil {
							cur.WriteRune(rune(r))
							i += 4
							continue
						}
					}
					cur.WriteString(`\u`)
				default:
					cur.WriteByte('\\')
					cur.WriteByte(s[i])
				}
				continue
			}
			cur.WriteByte(c)
			continue
		}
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
		if c == '$' && i+1 < len(s) && s[i+1] == '\'' {
			inAC = true
			hasTk = true
			i++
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
