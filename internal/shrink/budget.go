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
func TruncateToTokens(s string, maxTokens int, suffix string) (string, bool) {
	if maxTokens <= 0 || EstimateTokens(s) <= maxTokens {
		return s, false
	}
	suffixToks := EstimateTokens(suffix)
	budget := maxTokens - suffixToks
	if budget <= 1 {
		return strings.TrimSpace(suffix), true
	}
	// Approximate target byte length and refine with binary search over runes.
	approxBytes := budget * 3
	if approxBytes > len(s) {
		approxBytes = len(s)
	}
	// Walk back to valid UTF-8 boundary.
	for approxBytes > 0 && !utf8.RuneStart(s[approxBytes-1]) && approxBytes < len(s) && !utf8.RuneStart(s[approxBytes]) {
		approxBytes--
	}
	cut := safeUTF8Slice(s, approxBytes)
	// Grow while under budget.
	for len(cut) < len(s) {
		nextEnd := len(cut) + 32
		if nextEnd > len(s) {
			nextEnd = len(s)
		}
		cand := safeUTF8Slice(s, nextEnd)
		if EstimateTokens(cand) > budget {
			break
		}
		cut = cand
	}
	// Shrink if still over budget.
	for len(cut) > 0 && EstimateTokens(cut) > budget {
		nextEnd := len(cut) - 16
		if nextEnd < 0 {
			nextEnd = 0
		}
		cut = safeUTF8Slice(s, nextEnd)
	}
	// Prefer cutting at a newline or space near the end if it doesn't discard too much.
	if idx := strings.LastIndexAny(cut, "\n "); idx > len(cut)*3/4 {
		cut = cut[:idx]
	}
	cut = strings.TrimRight(cut, " \t\n\r")
	return cut + suffix, true
}

func safeUTF8Slice(s string, maxBytes int) string {
	if maxBytes >= len(s) {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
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
			remaining = 0
		}
	}
	return strings.Join(out, "\n"), truncated
}
