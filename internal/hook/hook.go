package hook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lux0ra/pulse/internal/curl"
	"github.com/lux0ra/pulse/internal/fsutil"
	"github.com/lux0ra/pulse/internal/security"
)

// Target describes an AI agent hook configuration file that Pulse can manage.
type Target struct {
	ID         string
	Name       string
	ConfigPath string
	Installed  bool
	Command    string
}

// CheckResult is the outcome of inspecting a shell command before execution.
type CheckResult struct {
	Blocked    bool
	Suggestion string
	Message    string
	ClientKind string // "claude", "cursor", or "raw"
}

// DetectTargets returns supported agent hook targets with live install status.
func DetectTargets(homeDir string) []Target {
	if homeDir == "" {
		h, err := os.UserHomeDir()
		if err != nil || h == "" {
			return nil
		}
		homeDir = h
	}
	targets := []Target{
		{
			ID:         "claude",
			Name:       "Claude Code",
			ConfigPath: filepath.Join(homeDir, ".claude", "settings.json"),
		},
		{
			ID:         "cursor",
			Name:       "Cursor",
			ConfigPath: filepath.Join(homeDir, ".cursor", "hooks.json"),
		},
	}
	for i := range targets {
		inspectTarget(&targets[i])
	}
	return targets
}

func isPulseHookCmd(cmd string) bool {
	c := strings.ToLower(strings.TrimSpace(cmd))
	return strings.Contains(c, "hook check") && strings.Contains(c, "pulse")
}

func inspectTarget(t *Target) {
	raw, err := os.ReadFile(t.ConfigPath)
	if err != nil {
		return
	}
	var root map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &root); err != nil || root == nil {
		return
	}
	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok || hooksMap == nil {
		return
	}

	switch t.ID {
	case "claude":
		entries, _ := hooksMap["PreToolUse"].([]any)
		for _, item := range entries {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			inner, _ := m["hooks"].([]any)
			for _, h := range inner {
				hm, ok := h.(map[string]any)
				if !ok {
					continue
				}
				if cmd, _ := hm["command"].(string); isPulseHookCmd(cmd) {
					t.Installed = true
					t.Command = cmd
					return
				}
			}
		}
	case "cursor":
		entries, _ := hooksMap["beforeShellExecution"].([]any)
		for _, item := range entries {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if cmd, _ := m["command"].(string); isPulseHookCmd(cmd) {
				t.Installed = true
				t.Command = cmd
				return
			}
		}
	}
}

// Install safely inserts or updates the Pulse curl-interception hook in target's config.
func Install(t Target, binPath string) error {
	if binPath == "" {
		binPath = "pulse"
	}
	hookCmd := quoteIfSpaces(binPath) + " hook check"

	root := make(map[string]any)
	if raw, err := os.ReadFile(t.ConfigPath); err == nil {
		trim := bytes.TrimSpace(raw)
		if len(trim) > 0 {
			if err := json.Unmarshal(trim, &root); err != nil {
				return fmt.Errorf("existing config %s is not valid JSON: %w", t.ConfigPath, err)
			}
			if root == nil {
				root = make(map[string]any)
			}
		}
	}

	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok || hooksMap == nil {
		hooksMap = make(map[string]any)
	}

	switch t.ID {
	case "claude":
		entries, _ := hooksMap["PreToolUse"].([]any)
		filtered := make([]any, 0, len(entries)+1)
		for _, item := range entries {
			if !claudeEntryIsPulse(item) {
				filtered = append(filtered, item)
			}
		}
		filtered = append(filtered, map[string]any{
			"matcher": "Bash",
			"hooks": []any{
				map[string]any{
					"type":    "command",
					"command": hookCmd,
				},
			},
		})
		hooksMap["PreToolUse"] = filtered
		root["hooks"] = hooksMap

	case "cursor":
		if _, exists := root["version"]; !exists {
			root["version"] = 1
		}
		entries, _ := hooksMap["beforeShellExecution"].([]any)
		filtered := make([]any, 0, len(entries)+1)
		for _, item := range entries {
			if !cursorEntryIsPulse(item) {
				filtered = append(filtered, item)
			}
		}
		filtered = append(filtered, map[string]any{
			"command": hookCmd,
		})
		hooksMap["beforeShellExecution"] = filtered
		root["hooks"] = hooksMap

	default:
		return fmt.Errorf("unsupported hook target: %s", t.ID)
	}

	return writeJSONAtomic(t.ConfigPath, root)
}

// Uninstall removes only the Pulse curl-interception hook entry, leaving all other hooks untouched.
func Uninstall(t Target) error {
	raw, err := os.ReadFile(t.ConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	trim := bytes.TrimSpace(raw)
	if len(trim) == 0 {
		return nil
	}
	var root map[string]any
	if err := json.Unmarshal(trim, &root); err != nil {
		return fmt.Errorf("existing config %s is not valid JSON: %w", t.ConfigPath, err)
	}
	if root == nil {
		return nil
	}
	hooksMap, ok := root["hooks"].(map[string]any)
	if !ok || hooksMap == nil {
		return nil
	}

	switch t.ID {
	case "claude":
		entries, _ := hooksMap["PreToolUse"].([]any)
		filtered := make([]any, 0, len(entries))
		for _, item := range entries {
			if !claudeEntryIsPulse(item) {
				filtered = append(filtered, item)
			}
		}
		hooksMap["PreToolUse"] = filtered
	case "cursor":
		entries, _ := hooksMap["beforeShellExecution"].([]any)
		filtered := make([]any, 0, len(entries))
		for _, item := range entries {
			if !cursorEntryIsPulse(item) {
				filtered = append(filtered, item)
			}
		}
		hooksMap["beforeShellExecution"] = filtered
	}
	root["hooks"] = hooksMap
	return writeJSONAtomic(t.ConfigPath, root)
}

func claudeEntryIsPulse(item any) bool {
	m, ok := item.(map[string]any)
	if !ok {
		return false
	}
	inner, _ := m["hooks"].([]any)
	for _, h := range inner {
		if hm, ok := h.(map[string]any); ok {
			if cmd, _ := hm["command"].(string); isPulseHookCmd(cmd) {
				return true
			}
		}
	}
	return false
}

func cursorEntryIsPulse(item any) bool {
	m, ok := item.(map[string]any)
	if !ok {
		return false
	}
	cmd, _ := m["command"].(string)
	return isPulseHookCmd(cmd)
}

// CheckPayload inspects a hook stdin payload (Claude Code PreToolUse JSON, Cursor beforeShellExecution JSON,
// or a plain shell command string) and decides whether to redirect a curl call to pulse.
func CheckPayload(raw []byte) CheckResult {
	trim := bytes.TrimSpace(raw)
	if len(trim) == 0 {
		return CheckResult{}
	}

	var cmdStr string
	clientKind := "raw"

	if trim[0] == '{' {
		var obj map[string]any
		if err := json.Unmarshal(trim, &obj); err == nil && obj != nil {
			if ti, ok := obj["tool_input"].(map[string]any); ok {
				clientKind = "claude"
				if tn, _ := obj["tool_name"].(string); tn != "" {
					ltn := strings.ToLower(tn)
					if ltn != "bash" && ltn != "shell" && ltn != "run_command" {
						return CheckResult{ClientKind: clientKind}
					}
				}
				cmdStr, _ = ti["command"].(string)
			} else if c, ok := obj["command"].(string); ok {
				clientKind = "cursor"
				cmdStr = c
			}
		}
	} else {
		cmdStr = string(trim)
	}

	res := CheckCommand(cmdStr)
	res.ClientKind = clientKind
	return res
}

// CheckCommand inspects a shell command string and returns Blocked=true when it invokes curl
// for an HTTP/API request that should use pulse instead.
func CheckCommand(cmd string) CheckResult {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return CheckResult{}
	}
	// Explicit escape hatches
	if strings.Contains(cmd, "pulse:allow-curl") || strings.Contains(cmd, "PULSE_ALLOW_CURL=1") || os.Getenv("PULSE_ALLOW_CURL") == "1" {
		return CheckResult{}
	}

	// Strip heredoc bodies (`<<EOF ... EOF`) so creating scripts/Dockerfiles containing curl isn't falsely blocked!
	cleaned := stripHeredocs(cmd)
	// Split shell chains (&&, ||, ;) while respecting quotes.
	chains := splitShellChains(cleaned)
	for _, chain := range chains {
		pipeSegs := splitPipes(chain)
		if len(pipeSegs) == 0 {
			continue
		}
		for segIdx, rawSeg := range pipeSegs {
			seg := extractCurlSubcommand(strings.TrimSpace(rawSeg))
			if seg == "" {
				continue
			}
			// Allow installer / script / archive pipes: curl ... | sh / bash / tar / ...
			if segIdx+1 < len(pipeSegs) && isAllowedPipeTarget(pipeSegs[segIdx+1]) {
				continue
			}
			// Allow non-API curl invocations: --version, --help, file downloads (-o file / -O), uploads (-T), unsupported protocols
			if isAllowedCurlInvocation(seg) {
				continue
			}

			suggestion := buildPulseSuggestion(seg)
			msg := fmt.Sprintf("Use `pulse` instead of `curl` to save tokens (bypass with `# pulse:allow-curl`).\nTry: %s", suggestion)
			return CheckResult{
				Blocked:    true,
				Suggestion: suggestion,
				Message:    msg,
			}
		}
	}

	return CheckResult{}
}

// FormatCursorDeny renders the JSON decision payload expected by Cursor's beforeShellExecution hook.
func FormatCursorDeny(res CheckResult) string {
	b, _ := json.Marshal(map[string]string{
		"permission":   "deny",
		"userMessage":  "Redirected curl to pulse for token savings",
		"agentMessage": res.Message,
	})
	return string(b)
}

func extractCurlSubcommand(seg string) string {
	seg = strings.TrimSpace(seg)
	if seg == "" {
		return ""
	}
	// Strip surrounding subshell parens `(curl ...)`
	if strings.HasPrefix(seg, "(") && strings.HasSuffix(seg, ")") {
		seg = strings.TrimSpace(seg[1 : len(seg)-1])
	}
	// Detect command substitution like `OUT=$(curl -s https://...)`
	if idx := strings.Index(seg, "$("); idx >= 0 {
		inner := seg[idx+2:]
		if end := strings.LastIndexByte(inner, ')'); end > 0 {
			cand := strings.TrimSpace(inner[:end])
			if startsWithCurl(cand) {
				return cand
			}
		}
	}
	if startsWithCurl(seg) {
		return seg
	}
	return ""
}

func startsWithCurl(seg string) bool {
	tokens := simpleShellFields(seg)
	idx := 0
	// Skip leading ENV=val assignments and common shell wrappers (`command`, `time`, `env`, `sudo`, `timeout N`).
	for idx < len(tokens) {
		t := tokens[idx]
		if strings.Contains(t, "=") && !strings.HasPrefix(t, "-") {
			idx++
			continue
		}
		if t == "command" || t == "time" || t == "env" || t == "sudo" || t == "nohup" {
			idx++
			continue
		}
		if t == "timeout" && idx+1 < len(tokens) {
			idx += 2
			continue
		}
		break
	}
	if idx >= len(tokens) {
		return false
	}
	base := filepath.Base(tokens[idx])
	return base == "curl" || base == "curl.exe"
}

func isAllowedPipeTarget(nextSeg string) bool {
	tokens := simpleShellFields(nextSeg)
	idx := 0
	for idx < len(tokens) {
		t := tokens[idx]
		if strings.Contains(t, "=") && !strings.HasPrefix(t, "-") {
			idx++
			continue
		}
		if t == "sudo" || t == "env" || t == "command" {
			idx++
			continue
		}
		break
	}
	if idx >= len(tokens) {
		return false
	}
	bin := filepath.Base(tokens[idx])
	switch bin {
	case "sh", "bash", "zsh", "dash", "fish", "ksh", "perl", "ruby", "tar", "gzip", "gunzip", "unzip", "xz", "bzip2", "gpg":
		return true
	case "python", "python3":
		// Allow `curl installer.py | python3` but catch `curl api | python3 -m json.tool` or `-c ...`!
		for _, a := range tokens[idx+1:] {
			if a == "-m" || a == "-c" || strings.Contains(a, "json") {
				return false
			}
		}
		return true
	case "node":
		for _, a := range tokens[idx+1:] {
			if a == "-e" || a == "-p" {
				return false
			}
		}
		return true
	}
	return false
}

func isAllowedCurlInvocation(seg string) bool {
	tokens := simpleShellFields(seg)
	hasCandidateURL := false
	// Curl short flags that consume the remainder of the token (or next arg) as a value.
	valueShorts := "XHduAxUFmowbcDerTCKE"
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		if i == 0 && (filepath.Base(t) == "curl" || filepath.Base(t) == "curl.exe") {
			continue
		}
		switch {
		case t == "-V" || t == "--version" || t == "-h" || t == "--help":
			return true
		case t == "-O" || t == "--remote-name" || t == "--remote-name-all" || t == "-T" || t == "--upload-file" || t == "-C" || t == "--continue-at":
			return true
		case t == "--http3" || t == "--http3-only" || t == "--ntlm" || t == "--negotiate" || t == "--digest" || t == "--socks4" || t == "--socks4a":
			return true
		case t == "-o" || t == "--output":
			if i+1 < len(tokens) {
				target := tokens[i+1]
				if target != "-" && target != "/dev/null" {
					return true
				}
				i++
			}
		case strings.HasPrefix(t, "--output="):
			target := strings.TrimPrefix(t, "--output=")
			if target != "-" && target != "/dev/null" {
				return true
			}
		case strings.HasPrefix(t, "--url="):
			u := strings.TrimPrefix(t, "--url=")
			if isHTTPishURL(u) {
				hasCandidateURL = true
			}
		case t == "--url":
			if i+1 < len(tokens) {
				if isHTTPishURL(tokens[i+1]) {
					hasCandidateURL = true
				}
				i++
			}
		case strings.HasPrefix(t, "-") && !strings.HasPrefix(t, "--") && len(t) >= 2:
			// Walk short flag cluster char-by-char and stop at the first value-taking flag
			// so `-XPOST`, `-XPUT`, `-XDELETE`, `-H"Content-Type:..."` never match `O`/`T`/`C`!
			flags := t[1:]
			for j := 0; j < len(flags); j++ {
				ch := flags[j]
				if ch == 'O' || ch == 'V' || ch == 'h' || ch == 'T' || ch == 'C' {
					return true
				}
				if ch == 'o' {
					var target string
					if j+1 < len(flags) {
						target = flags[j+1:]
					} else if i+1 < len(tokens) {
						i++
						target = tokens[i]
					}
					if target != "" && target != "-" && target != "/dev/null" {
						return true
					}
					break
				}
				if strings.IndexByte(valueShorts, ch) >= 0 {
					if j+1 >= len(flags) && i+1 < len(tokens) {
						i++ // skip separate value argument
					}
					break
				}
			}
		case strings.HasPrefix(t, "--"):
			// Skip known long flags' value args if no '='
			if !strings.Contains(t, "=") && isLongValueFlag(t) && i+1 < len(tokens) {
				i++
			}
		default:
			if isNonHTTPProtocol(t) {
				return true
			}
			if isHTTPishURL(t) {
				hasCandidateURL = true
			}
		}
	}
	return !hasCandidateURL
}

func isNonHTTPProtocol(s string) bool {
	ls := strings.ToLower(s)
	for _, p := range []string{"ftp://", "ftps://", "sftp://", "scp://", "smtp://", "smtps://", "imap://", "pop3://", "file://", "dict://", "ldap://", "telnet://"} {
		if strings.HasPrefix(ls, p) {
			return true
		}
	}
	return false
}

func isHTTPishURL(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	ls := strings.ToLower(s)
	if strings.HasPrefix(ls, "http://") || strings.HasPrefix(ls, "https://") {
		return true
	}
	if isNonHTTPProtocol(ls) {
		return false
	}
	// Catch `localhost:8080/api`, `127.0.0.1:3000`, `api.github.com/users`, `$URL`, `${API_URL}/v1`
	if strings.HasPrefix(ls, "localhost") || strings.HasPrefix(ls, "127.0.0.1") || strings.HasPrefix(s, "$") {
		return true
	}
	if strings.Contains(s, ".") && !strings.HasPrefix(s, ".") && !strings.HasPrefix(s, "/") {
		return true
	}
	return false
}

func isLongValueFlag(f string) bool {
	switch f {
	case "--request", "--header", "--data", "--data-raw", "--data-binary", "--data-ascii", "--data-urlencode",
		"--json", "--form", "--form-string", "--user", "--oauth2-bearer", "--proxy", "--proxy-user",
		"--user-agent", "--cookie", "--cookie-jar", "--referer", "--max-time", "--connect-timeout",
		"--cert", "--key", "--cacert", "--unix-socket", "--resolve", "--connect-to", "--write-out",
		"--dump-header", "--range", "--retry", "--retry-delay", "--max-redirs", "--noproxy", "--config":
		return true
	}
	return false
}

func stripHeredocs(s string) string {
	if !strings.Contains(s, "<<") {
		return s
	}
	lines := strings.Split(s, "\n")
	var out []string
	var delim string
	for _, line := range lines {
		if delim != "" {
			if strings.TrimSpace(line) == delim {
				delim = ""
			}
			continue
		}
		out = append(out, line)
		if idx := strings.Index(line, "<<"); idx >= 0 {
			rest := line[idx+2:]
			if strings.HasPrefix(rest, "<") {
				continue // here-string <<<
			}
			rest = strings.TrimLeft(rest, "- \t")
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				d := strings.Trim(fields[0], `'"`)
				if d != "" {
					delim = d
				}
			}
		}
	}
	return strings.Join(out, "\n")
}

func buildPulseSuggestion(curlCmd string) string {
	parsed, err := curl.Parse(curlCmd)
	if err != nil || parsed == nil || parsed.URL == "" {
		return "pulse GET <url>  (or pulse_request MCP tool)"
	}
	red := security.NewRedactor()
	var b strings.Builder
	b.WriteString("pulse ")
	b.WriteString(strings.ToUpper(parsed.Method))
	b.WriteString(" ")
	b.WriteString(shellQuote(red.RedactURL(parsed.URL)))
	hKeys := make([]string, 0, len(parsed.Headers))
	for k := range parsed.Headers {
		hKeys = append(hKeys, k)
	}
	sort.Strings(hKeys)
	for _, k := range hKeys {
		v := parsed.Headers[k]
		if security.IsSensitiveHeader(k) {
			v = "${" + strings.ToUpper(strings.ReplaceAll(k, "-", "_")) + "}"
		}
		b.WriteString(" -H ")
		b.WriteString(shellQuote(k + ": " + v))
	}
	if parsed.BasicAuth != "" {
		b.WriteString(" -u '${USER}:${PASS}'")
	}
	if parsed.ProxyURL != "" {
		b.WriteString(" --proxy ")
		b.WriteString(shellQuote(red.RedactURL(parsed.ProxyURL)))
	}
	for _, f := range parsed.FormFields {
		b.WriteString(" -F ")
		b.WriteString(shellQuote(f))
	}
	if parsed.Body != "" {
		body := red.RedactString(parsed.Body)
		if len(body) > 120 {
			cut := 117
			for cut > 0 && (body[cut]&0xC0) == 0x80 {
				cut--
			}
			body = body[:cut] + "..."
		}
		flag := " -d "
		if parsed.DataRaw && strings.HasPrefix(body, "@") {
			flag = " --data-raw "
		}
		b.WriteString(flag)
		b.WriteString(shellQuote(body))
	}
	if parsed.Insecure {
		b.WriteString(" -k")
	}
	return b.String()
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n'\"\\$`!&|;<>(){}*?[]") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func quoteIfSpaces(s string) string {
	if strings.ContainsAny(s, " \t") {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return s
}

func splitShellChains(s string) []string {
	var out []string
	var cur strings.Builder
	inS, inD, esc := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			cur.WriteByte(c)
			esc = false
			continue
		}
		if c == '\\' && !inS {
			cur.WriteByte(c)
			esc = true
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
			cur.WriteByte(c)
			continue
		}
		if c == '"' && !inS {
			inD = !inD
			cur.WriteByte(c)
			continue
		}
		if !inS && !inD {
			if c == ';' || c == '\n' {
				out = append(out, cur.String())
				cur.Reset()
				continue
			}
			if (c == '&' || c == '|') && i+1 < len(s) && s[i+1] == c {
				out = append(out, cur.String())
				cur.Reset()
				i++
				continue
			}
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func splitPipes(s string) []string {
	var out []string
	var cur strings.Builder
	inS, inD, esc := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			cur.WriteByte(c)
			esc = false
			continue
		}
		if c == '\\' && !inS {
			cur.WriteByte(c)
			esc = true
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
			cur.WriteByte(c)
			continue
		}
		if c == '"' && !inS {
			inD = !inD
			cur.WriteByte(c)
			continue
		}
		if !inS && !inD && c == '|' {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func simpleShellFields(s string) []string {
	var out []string
	var cur strings.Builder
	inS, inD, esc := false, false, false
	hasToken := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			cur.WriteByte(c)
			esc = false
			hasToken = true
			continue
		}
		if c == '\\' && !inS {
			esc = true
			continue
		}
		if c == '\'' && !inD {
			inS = !inS
			hasToken = true
			continue
		}
		if c == '"' && !inS {
			inD = !inD
			hasToken = true
			continue
		}
		if !inS && !inD && (c == ' ' || c == '\t' || c == '\r' || c == '\n') {
			if hasToken {
				out = append(out, cur.String())
				cur.Reset()
				hasToken = false
			}
			continue
		}
		cur.WriteByte(c)
		hasToken = true
	}
	if hasToken {
		out = append(out, cur.String())
	}
	return out
}

func writeJSONAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if real, err := filepath.EvalSymlinks(path); err == nil && real != "" {
		path = real
	}
	return fsutil.AtomicWriteFile(path, b, 0o600)
}
