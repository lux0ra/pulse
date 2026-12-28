package security

import (
	"bytes"
	"regexp"
	"strings"
)

type tokenPattern struct {
	prefix string
	re     *regexp.Regexp
	repl   string
}

var secretTokenPatterns = []tokenPattern{
	{
		prefix: "PRIVATE KEY-----",
		re:     regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`),
		repl:   "[REDACTED:PRIVATE_KEY]",
	},
	{
		prefix: "github_pat_",
		re:     regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
		repl:   "[REDACTED:GITHUB_TOKEN]",
	},
	{
		prefix: "ghp_",
		re:     regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
		repl:   "[REDACTED:GITHUB_TOKEN]",
	},
	{
		prefix: "gho_",
		re:     regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
		repl:   "[REDACTED:GITHUB_TOKEN]",
	},
	{
		prefix: "ghu_",
		re:     regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
		repl:   "[REDACTED:GITHUB_TOKEN]",
	},
	{
		prefix: "ghs_",
		re:     regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
		repl:   "[REDACTED:GITHUB_TOKEN]",
	},
	{
		prefix: "ghr_",
		re:     regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
		repl:   "[REDACTED:GITHUB_TOKEN]",
	},
	{
		prefix: "AKIA",
		re:     regexp.MustCompile(`\bA(?:KIA|SIA)[0-9A-Z]{16}\b`),
		repl:   "[REDACTED:AWS_KEY]",
	},
	{
		prefix: "ASIA",
		re:     regexp.MustCompile(`\bA(?:KIA|SIA)[0-9A-Z]{16}\b`),
		repl:   "[REDACTED:AWS_KEY]",
	},
	{
		prefix: "AIza",
		re:     regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
		repl:   "[REDACTED:GOOGLE_KEY]",
	},
	{
		prefix: "xox",
		re:     regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
		repl:   "[REDACTED:SLACK_TOKEN]",
	},
	{
		prefix: "sk_live_",
		re:     regexp.MustCompile(`\b[sr]k_(?:live|test)_[0-9A-Za-z]{16,}\b`),
		repl:   "[REDACTED:API_KEY]",
	},
	{
		prefix: "sk_test_",
		re:     regexp.MustCompile(`\b[sr]k_(?:live|test)_[0-9A-Za-z]{16,}\b`),
		repl:   "[REDACTED:API_KEY]",
	},
	{
		prefix: "rk_live_",
		re:     regexp.MustCompile(`\b[sr]k_(?:live|test)_[0-9A-Za-z]{16,}\b`),
		repl:   "[REDACTED:API_KEY]",
	},
	{
		prefix: "sk-",
		re:     regexp.MustCompile(`\bsk-(?:proj-|ant-api\d*-)?[A-Za-z0-9_-]{20,}\b`),
		repl:   "[REDACTED:API_KEY]",
	},
}

// RedactPatternsString masks well-known high-confidence secret token formats (GitHub, AWS, OpenAI,
// Anthropic, Stripe, Google, Slack, PEM private keys) even when they appear under unknown field names.
func RedactPatternsString(s string) string {
	if len(s) < 16 {
		return s
	}
	for _, p := range secretTokenPatterns {
		if strings.Contains(s, p.prefix) {
			s = p.re.ReplaceAllString(s, p.repl)
		}
	}
	return s
}

// RedactPatternsBytes masks well-known high-confidence secret token formats in a byte slice.
// Fast zero-allocation path when no token prefix is present.
func RedactPatternsBytes(b []byte) []byte {
	if len(b) < 16 {
		return b
	}
	for _, p := range secretTokenPatterns {
		if bytes.Contains(b, []byte(p.prefix)) {
			b = p.re.ReplaceAll(b, []byte(p.repl))
		}
	}
	return b
}
