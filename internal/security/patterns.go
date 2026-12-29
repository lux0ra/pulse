package security

import (
	"bytes"
	"regexp"
	"strings"
	"sync"
)

type tokenPattern struct {
	prefixes  []string
	prefixesB [][]byte
	expr      string
	repl      string
	replB     []byte
	once      sync.Once
	re        *regexp.Regexp
}

func (p *tokenPattern) compiled() *regexp.Regexp {
	p.once.Do(func() {
		p.re = regexp.MustCompile(p.expr)
	})
	return p.re
}

func (p *tokenPattern) hasPrefixString(s string) bool {
	for _, pre := range p.prefixes {
		if strings.Contains(s, pre) {
			return true
		}
	}
	return false
}

func (p *tokenPattern) hasPrefixBytes(b []byte) bool {
	for _, pre := range p.prefixesB {
		if bytes.Contains(b, pre) {
			return true
		}
	}
	return false
}

// Lazy-compiled secret token patterns: zero regex compilation cost at CLI startup!
var secretTokenPatterns = []*tokenPattern{
	{
		prefixes:  []string{"PRIVATE KEY-----"},
		prefixesB: [][]byte{[]byte("PRIVATE KEY-----")},
		expr:      `-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`,
		repl:      "[REDACTED:PRIVATE_KEY]",
		replB:     []byte("[REDACTED:PRIVATE_KEY]"),
	},
	{
		prefixes:  []string{"github_pat_"},
		prefixesB: [][]byte{[]byte("github_pat_")},
		expr:      `\bgithub_pat_[A-Za-z0-9_]{20,}\b`,
		repl:      "[REDACTED:GITHUB_TOKEN]",
		replB:     []byte("[REDACTED:GITHUB_TOKEN]"),
	},
	{
		prefixes:  []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"},
		prefixesB: [][]byte{[]byte("ghp_"), []byte("gho_"), []byte("ghu_"), []byte("ghs_"), []byte("ghr_")},
		expr:      `\bgh[pousr]_[A-Za-z0-9]{20,}\b`,
		repl:      "[REDACTED:GITHUB_TOKEN]",
		replB:     []byte("[REDACTED:GITHUB_TOKEN]"),
	},
	{
		prefixes:  []string{"AKIA", "ASIA"},
		prefixesB: [][]byte{[]byte("AKIA"), []byte("ASIA")},
		expr:      `\bA(?:KIA|SIA)[0-9A-Z]{16}\b`,
		repl:      "[REDACTED:AWS_KEY]",
		replB:     []byte("[REDACTED:AWS_KEY]"),
	},
	{
		prefixes:  []string{"AIza"},
		prefixesB: [][]byte{[]byte("AIza")},
		expr:      `\bAIza[0-9A-Za-z_-]{35}\b`,
		repl:      "[REDACTED:GOOGLE_KEY]",
		replB:     []byte("[REDACTED:GOOGLE_KEY]"),
	},
	{
		prefixes:  []string{"xox"},
		prefixesB: [][]byte{[]byte("xox")},
		expr:      `\bxox[baprs]-[0-9A-Za-z-]{10,}\b`,
		repl:      "[REDACTED:SLACK_TOKEN]",
		replB:     []byte("[REDACTED:SLACK_TOKEN]"),
	},
	{
		prefixes:  []string{"sk_live_", "sk_test_", "rk_live_"},
		prefixesB: [][]byte{[]byte("sk_live_"), []byte("sk_test_"), []byte("rk_live_")},
		expr:      `\b[sr]k_(?:live|test)_[0-9A-Za-z]{16,}\b`,
		repl:      "[REDACTED:API_KEY]",
		replB:     []byte("[REDACTED:API_KEY]"),
	},
	{
		prefixes:  []string{"sk-"},
		prefixesB: [][]byte{[]byte("sk-")},
		expr:      `\bsk-(?:proj-|ant-api\d*-)?[A-Za-z0-9_-]{20,}\b`,
		repl:      "[REDACTED:API_KEY]",
		replB:     []byte("[REDACTED:API_KEY]"),
	},
}

// RedactPatternsString masks well-known high-confidence secret token formats (GitHub, AWS, OpenAI,
// Anthropic, Stripe, Google, Slack, PEM private keys) even when they appear under unknown field names.
func RedactPatternsString(s string) string {
	if len(s) < 16 {
		return s
	}
	for _, p := range secretTokenPatterns {
		if p.hasPrefixString(s) {
			s = p.compiled().ReplaceAllString(s, p.repl)
		}
	}
	return s
}

// RedactPatternsBytes masks well-known high-confidence secret token formats in a byte slice.
// Zero-allocation fast path when no token prefix is present.
func RedactPatternsBytes(b []byte) []byte {
	if len(b) < 16 {
		return b
	}
	for _, p := range secretTokenPatterns {
		if p.hasPrefixBytes(b) {
			b = p.compiled().ReplaceAll(b, p.replB)
		}
	}
	return b
}
