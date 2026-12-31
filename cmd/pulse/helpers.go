package main

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/lux0ra/pulse/internal/shrink"
)

func isExtractModeToken(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "auto", "spa", "next", "nuxt", "ld+json", "ldjson", "schema", "state", "json":
		return true
	}
	return false
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds %d-byte limit", path, maxBytes)
	}
	return b, nil
}

// parseByteSize parses byte sizes/rates like "1024", "100K", "5M", "1G" (curl-compatible).
func parseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(strings.ToUpper(raw))
	s = strings.TrimSuffix(s, "B")
	if s == "" {
		return 0, fmt.Errorf("empty size")
	}
	mult := int64(1)
	switch s[len(s)-1] {
	case 'K':
		mult = 1024
		s = s[:len(s)-1]
	case 'M':
		mult = 1024 * 1024
		s = s[:len(s)-1]
	case 'G':
		mult = 1024 * 1024 * 1024
		s = s[:len(s)-1]
	}
	v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}
	if mult > 1 && v > (1<<63-1)/mult {
		return 0, fmt.Errorf("byte size %q overflows int64", raw)
	}
	return v * mult, nil
}

func countPickedItems(a *shrink.Analysis) int {
	if a == nil {
		return 0
	}
	if a.HasCount {
		return a.MatchCount
	}
	s := strings.TrimSpace(a.Picked)
	if s == "" {
		s = strings.TrimSpace(a.Text)
	}
	if s == "" || strings.HasPrefix(s, "(0 matches") || strings.Contains(s, "(0 matches)") {
		return 0
	}
	lines := strings.Split(s, "\n")
	// Table output from FormatPickedCompact / ExtractHTMLLinks has a 1-line header.
	if len(lines) >= 2 && strings.Contains(lines[0], " | ") {
		n := len(lines) - 1
		if strings.HasPrefix(lines[len(lines)-1], "...(+") {
			n--
		}
		return n
	}
	n := len(lines)
	if strings.HasPrefix(lines[len(lines)-1], "...(+") {
		n--
	}
	return n
}

// expandConfigFlags parses curl-style `-K <file>` / `--config <file>` arguments (1 level deep, max 1MB).
// Supports `key = "value"`, `key value`, `-H "K: V"`, and `#` comment lines.
func expandConfigFlags(args []string) ([]string, error) {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		var cfgPath string
		switch {
		case a == "-K" || a == "--config":
			if i+1 >= len(args) {
				return nil, fmt.Errorf("missing file for %s", a)
			}
			i++
			cfgPath = args[i]
		case strings.HasPrefix(a, "--config="):
			cfgPath = strings.TrimPrefix(a, "--config=")
		default:
			out = append(out, a)
			continue
		}
		raw, err := readBoundedFile(cfgPath, 1024*1024)
		if err != nil {
			return nil, fmt.Errorf("read config %q: %w", cfgPath, err)
		}
		parsed := parseCurlConfig(string(raw))
		out = append(out, parsed...)
	}
	return out, nil
}

func parseCurlConfig(content string) []string {
	var args []string
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Split first token (option name) and optional value (separated by '=' or whitespace).
		var opt, val string
		var hasVal bool
		if strings.HasPrefix(line, "-") {
			if sp := strings.IndexAny(line, " \t="); sp > 0 {
				opt = strings.TrimSpace(line[:sp])
				val = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line[sp:]), "="))
				hasVal = val != ""
			} else {
				opt = line
			}
		} else {
			if sp := strings.IndexAny(line, " \t="); sp > 0 {
				opt = "--" + strings.TrimSpace(line[:sp])
				val = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line[sp:]), "="))
				hasVal = val != ""
			} else {
				opt = "--" + line
			}
		}
		if opt == "-K" || opt == "--config" {
			continue // forbid recursive config includes
		}
		args = append(args, opt)
		if hasVal {
			if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
				val = unescapeConfigDoubleQuoted(val[1 : len(val)-1])
			} else if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
				val = val[1 : len(val)-1]
			}
			args = append(args, val)
		}
	}
	return args
}

func unescapeConfigDoubleQuoted(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '"', '\\':
				b.WriteByte(s[i+1])
				i++
				continue
			case 'n':
				b.WriteByte('\n')
				i++
				continue
			case 't':
				b.WriteByte('\t')
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
