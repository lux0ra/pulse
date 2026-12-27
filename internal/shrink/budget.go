package shrink

import (
	"strings"
	"unicode/utf8"
)

// EstimateTokens provides a fast, zero-dependency token estimate calibrated within ~10%
// of BPE tokenizers (cl100k_base / o200k_base) without bundling multi-MB vocabularies.
func EstimateTokens(s string) int {
	if s == "" {
		return 0
	}
	var ascii, nonASCII, punct int
	for _, r := range s {
		if r < 128 {
			ascii++
			if (r >= '!' && r <= '/') || (r >= ':' && r <= '@') || (r >= '[' && r <= '`') || (r >= '{' && r <= '~') {
				punct++
			}
		} else {
			nonASCII++
		}
	}
	// JSON/code with heavy punctuation averages ~3.2 chars/token; prose averages ~4.0 chars/token.
	// Non-ASCII (e.g. Cyrillic/CJK) averages ~1.5-2.0 runes/token.
	ratio := 3.8
	if ascii > 0 && float64(punct)/float64(ascii) > 0.15 {
		ratio = 3.2
	}
	toks := int(float64(ascii)/ratio + float64(nonASCII)*0.65 + 0.99)
	if toks < 1 {
		toks = 1
	}
	return toks
}

// TruncateToTokens trims s to fit within maxTokens on a clean UTF-8 & line/word boundary.
// Guaranteed O(log N) termination on arbitrary (including non-UTF-8) byte sequences.
func TruncateToTokens(s string, maxTokens int, suffix string) (string, bool) {
	if maxTokens <= 0 || EstimateTokens(s) <= maxTokens {
		return s, false
	}
	suffixToks := EstimateTokens(suffix)
	budget := maxTokens - suffixToks
	if budget <= 1 {
		return strings.TrimSpace(suffix), true
	}

	// Binary search the largest byte prefix whose token estimate fits within budget.
	lo, hi := 0, len(s)
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		cand := SafeUTF8Slice(s, mid)
		if EstimateTokens(cand) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	cut := SafeUTF8Slice(s, lo)

	// Prefer cutting at a newline or space near the end if it doesn't discard too much.
	if idx := strings.LastIndexAny(cut, "\n "); idx > len(cut)*3/4 {
		cut = cut[:idx]
	}
	cut = strings.TrimRight(cut, " \t\n\r")
	return cut + suffix, true
}

// SafeUTF8Slice slices s to at most maxBytes without splitting a valid multi-byte UTF-8 rune.
// Bounds backward scan to at most 3 bytes so arbitrary non-UTF-8 continuation bytes cannot loop.
func SafeUTF8Slice(s string, maxBytes int) string {
	if maxBytes >= len(s) {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	// A valid UTF-8 sequence is at most 4 bytes, so at most 3 continuation bytes can precede the cut.
	orig := maxBytes
	steps := 0
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) && steps < 3 {
		maxBytes--
		steps++
	}
	// If we walked back 3 bytes and still aren't at a RuneStart, the bytes are non-UTF-8 binary/Latin-1;
	// keep the original cut index to guarantee monotonic progress.
	if maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		return s[:orig]
	}
	return s[:maxBytes]
}

func safeUTF8Slice(s string, maxBytes int) string {
	return SafeUTF8Slice(s, maxBytes)
}

// BudgetSection is a prioritized piece of output for FitBudget.
type BudgetSection struct {
	Text     string
	Required bool // Required sections are always kept intact.
}

// FitBudget assembles sections under maxTokens. Required sections are reserved first;
// remaining sections consume leftover budget in order and are truncated cleanly if needed.
func FitBudget(sections []BudgetSection, maxTokens int, truncSuffix string) (string, bool) {
	if maxTokens <= 0 {
		var b strings.Builder
		for _, sec := range sections {
			if sec.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(sec.Text)
			}
		}
		return b.String(), false
	}

	requiredTokens := 0
	for _, sec := range sections {
		if sec.Required && sec.Text != "" {
			requiredTokens += EstimateTokens(sec.Text) + 1
		}
	}
	remaining := maxTokens - requiredTokens
	if remaining < 0 {
		remaining = 0
	}

	var out []string
	truncated := false
	appendedSuffix := false
	for _, sec := range sections {
		if sec.Text == "" {
			continue
		}
		if sec.Required {
			out = append(out, sec.Text)
			continue
		}
		if remaining <= 0 {
			truncated = true
			continue
		}
		cost := EstimateTokens(sec.Text)
		if cost <= remaining {
			out = append(out, sec.Text)
			remaining -= cost + 1
		} else {
			trimmed, did := TruncateToTokens(sec.Text, remaining, truncSuffix)
			if trimmed != "" {
				out = append(out, trimmed)
			}
			truncated = truncated || did
			appendedSuffix = appendedSuffix || did
			remaining = 0
		}
	}
	if truncated && !appendedSuffix && truncSuffix != "" {
		out = append(out, strings.TrimSpace(truncSuffix))
	}
	return strings.Join(out, "\n"), truncated
}
