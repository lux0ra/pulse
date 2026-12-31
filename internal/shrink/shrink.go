package shrink

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lux0ra/pulse/internal/security"
	"github.com/lux0ra/pulse/internal/store"
)

// Options controls how Analyze shrinks an HTTP response body.
type Options struct {
	MaxTokens   int
	HeaderMode  HeaderMode
	SchemaOnly  bool
	DOM         bool
	Meta        bool
	Extract     string // SPA data extraction mode: auto, next, nuxt, ld+json, state, json
	Links       bool   // extract deduplicated links table from HTML
	LinksFilter string // "", "internal", "external"
	Forms       bool   // extract compact form action/method/fields from HTML
	MaxEvents   int    // cap SSE/NDJSON events when > 0 (for live streams)
	Pick        string
	Raw         bool
}

// Analysis holds the token-optimized representation of a response.
type Analysis struct {
	Kind       string     `json:"kind"` // json, html, sse, ndjson, text, binary, empty
	Headers    []HeaderKV `json:"headers,omitempty"`
	OmittedHdr int        `json:"omitted_headers"`
	Schema     string     `json:"schema,omitempty"`
	Sample     string     `json:"sample,omitempty"`
	ErrorHint  string     `json:"error_hint,omitempty"`
	Picked     string     `json:"picked,omitempty"`
	Text       string     `json:"text,omitempty"`
	Truncated  bool       `json:"truncated,omitempty"`
	MatchCount int        `json:"match_count,omitempty"`
	HasCount   bool       `json:"-"`
}

// Analyze consumes body in a streaming fashion and returns a compact Analysis.
func Analyze(meta store.EntryMeta, body io.Reader, opts Options) (*Analysis, error) {
	if opts.HeaderMode == "" {
		opts.HeaderMode = HeadersSignal
	}
	kept, omitted := FilterHeaders(meta.Headers, opts.HeaderMode)
	res := &Analysis{
		Headers:    kept,
		OmittedHdr: omitted,
	}

	if body == nil {
		res.Kind = "empty"
		return res, nil
	}

	ct := strings.ToLower(meta.ContentType)
	br := bufio.NewReaderSize(body, 32*1024)
	// Fast-path known live streaming types with Peek(1) instead of Peek(512) so low-volume
	// live SSE/NDJSON streams with --max-events do not stall waiting for 512 bytes.
	isStreamCT := strings.Contains(ct, "text/event-stream") ||
		strings.Contains(ct, "ndjson") ||
		strings.Contains(ct, "x-json-stream") ||
		strings.Contains(ct, "jsonl") ||
		strings.Contains(ct, "json-lines")
	var peek []byte
	if !opts.Raw && isStreamCT {
		peek, _ = br.Peek(1)
	} else {
		// Peek first 512 bytes to detect empty/binary/JSON/HTML even when Content-Type is missing or wrong.
		peek, _ = br.Peek(512)
	}
	if len(peek) == 0 {
		res.Kind = "empty"
		return res, nil
	}

	kind := detectKind(ct, peek)
	res.Kind = kind

	if opts.Raw {
		maxBytes := 256 * 1024
		if opts.MaxTokens > 0 && opts.MaxTokens*6 < maxBytes {
			maxBytes = opts.MaxTokens * 6
		}
		raw, _ := io.ReadAll(io.LimitReader(br, int64(maxBytes)+1))
		if len(raw) > maxBytes {
			res.Text = SafeUTF8Slice(string(raw), maxBytes)
			res.Truncated = true
		} else {
			res.Text = string(raw)
		}
		return res, nil
	}

	if kind != "html" {
		if opts.Meta {
			res.ErrorHint = fmt.Sprintf("meta error: --meta is only supported for HTML responses (got %s)", kind)
			return res, nil
		}
		if opts.Extract != "" {
			res.ErrorHint = fmt.Sprintf("extract error: --extract is only supported for HTML responses (got %s)", kind)
			return res, nil
		}
		if opts.Links {
			res.ErrorHint = fmt.Sprintf("links error: --links is only supported for HTML responses (got %s)", kind)
			return res, nil
		}
		if opts.Forms {
			res.ErrorHint = fmt.Sprintf("forms error: --forms is only supported for HTML responses (got %s)", kind)
			return res, nil
		}
	}
	if opts.Pick != "" && kind != "json" && kind != "html" && kind != "xml" {
		res.ErrorHint = fmt.Sprintf("pick error: --pick is supported for JSON, HTML (CSS selector), and XML (tag/path) responses (got %s); use --grep", kind)
		return res, nil
	}

	switch kind {
	case "json":
		if opts.Pick != "" {
			val, err := Pick(br, opts.Pick)
			if err != nil {
				res.ErrorHint = "pick error: " + err.Error()
				return res, nil
			}
			res.MatchCount = pickedValueCount(val)
			res.HasCount = true
			res.Picked = FormatPickedCompactOrdered(val, ExtractProjectColumns(opts.Pick))
			return res, nil
		}
		sum, err := SummarizeJSONStream(br)
		if err != nil {
			// Fallback to text snippet if JSON was malformed.
			res.Kind = "text"
			res.Text = readTextPreview(bytes.NewReader(peek), 1200)
			res.ErrorHint = "malformed JSON: " + err.Error()
			return res, nil
		}
		if sum.RootKind == "empty" {
			res.Kind = "empty"
			return res, nil
		}
		res.Schema = sum.Schema
		res.ErrorHint = sum.ErrorHint
		if !opts.SchemaOnly {
			res.Sample = sum.Sample
		}
		return res, nil

	case "html":
		if opts.Extract != "" {
			ex, err := ExtractSPA(br, opts.Extract)
			if err != nil {
				res.ErrorHint = "extract error: " + err.Error()
				return res, nil
			}
			if len(ex.JSONBytes) == 0 {
				res.Text = FormatSPADiagnostics(ex, opts.Extract)
				return res, nil
			}
			if opts.Pick != "" {
				val, err := Pick(bytes.NewReader(ex.JSONBytes), opts.Pick)
				if err != nil {
					res.ErrorHint = fmt.Sprintf("pick error on %s: %v", ex.Source, err)
					return res, nil
				}
				res.MatchCount = pickedValueCount(val)
				res.HasCount = true
				res.Picked = fmt.Sprintf("[%s] %s", ex.Source, FormatPickedCompactOrdered(val, ExtractProjectColumns(opts.Pick)))
				return res, nil
			}
			sum, err := SummarizeJSONStream(bytes.NewReader(ex.JSONBytes))
			if err != nil {
				res.Text = readTextPreview(bytes.NewReader(ex.JSONBytes), 1200)
				return res, nil
			}
			res.Schema = fmt.Sprintf("[%s %s] %s", ex.Source, humanBytes(int64(len(ex.JSONBytes))), sum.Schema)
			if !opts.SchemaOnly {
				res.Sample = sum.Sample
			}
			return res, nil
		}
		if opts.Links {
			txt, cnt := extractHTMLLinksCount(br, meta.URL, opts.LinksFilter, 80)
			res.Text = txt
			res.MatchCount = cnt
			res.HasCount = true
			return res, nil
		}
		if opts.Forms {
			txt, cnt := extractHTMLFormsCount(br, meta.URL)
			res.Text = txt
			res.MatchCount = cnt
			res.HasCount = true
			return res, nil
		}
		if opts.Pick != "" {
			picked, cnt, err := pickHTMLCount(br, opts.Pick)
			if err != nil {
				res.ErrorHint = "pick error: " + err.Error()
				return res, nil
			}
			res.Picked = picked
			res.MatchCount = cnt
			res.HasCount = true
			return res, nil
		}
		maxChars := 3000
		if opts.MaxTokens > 0 {
			maxChars = opts.MaxTokens * 6
		}
		switch {
		case opts.Meta:
			res.Text = HTMLToMeta(br, maxChars)
		case opts.DOM:
			res.Text = HTMLToDOM(br, maxChars)
		default:
			res.Text = HTMLToMarkdown(br, meta.StatusCode, maxChars)
		}
		return res, nil

	case "sse":
		res.Text = SummarizeSSELimit(br, opts.MaxEvents)
		return res, nil

	case "ndjson":
		res.Text = SummarizeNDJSONLimit(br, opts.MaxEvents)
		return res, nil

	case "csv":
		res.Text = SummarizeCSV(br)
		return res, nil

	case "xml":
		if opts.Pick != "" {
			picked, cnt, err := pickXMLCount(br, opts.Pick)
			if err != nil {
				res.ErrorHint = "pick error: " + err.Error()
				return res, nil
			}
			res.Picked = picked
			res.MatchCount = cnt
			res.HasCount = true
			return res, nil
		}
		maxChars := 2400
		if opts.MaxTokens > 0 {
			maxChars = opts.MaxTokens * 5
		}
		res.Text = SummarizeXML(br, maxChars)
		return res, nil

	case "binary":
		mime := ct
		if idx := strings.IndexByte(mime, ';'); idx > 0 {
			mime = strings.TrimSpace(mime[:idx])
		}
		if mime == "" {
			mime = "application/octet-stream"
		}
		size := meta.BodySize
		if size == 0 {
			size, _ = io.Copy(io.Discard, br)
		}
		res.Text = fmt.Sprintf("<binary: %s, size=%s>", mime, humanBytes(size))
		return res, nil

	default: // text, xml, plain
		maxChars := 2400
		if opts.MaxTokens > 0 {
			maxChars = opts.MaxTokens * 5
		}
		res.Text = readTextPreview(br, maxChars)
		return res, nil
	}
}

func detectKind(contentType string, peek []byte) string {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(peek, []byte{0xEF, 0xBB, 0xBF}))
	switch {
	case strings.Contains(contentType, "text/event-stream"):
		return "sse"
	case strings.Contains(contentType, "ndjson"),
		strings.Contains(contentType, "x-json-stream"),
		strings.Contains(contentType, "jsonl"),
		strings.Contains(contentType, "json-lines"):
		return "ndjson"
	case strings.Contains(contentType, "json"):
		if looksLikeNDJSON(trimmed) {
			return "ndjson"
		}
		return "json"
	case strings.Contains(contentType, "html"), strings.Contains(contentType, "xhtml"):
		return "html"
	case strings.Contains(contentType, "text/csv"), strings.Contains(contentType, "tab-separated-values"):
		return "csv"
	case strings.Contains(contentType, "xml"), strings.Contains(contentType, "rss"), strings.Contains(contentType, "atom"), strings.Contains(contentType, "svg"):
		return "xml"
	case strings.HasPrefix(contentType, "image/"),
		strings.HasPrefix(contentType, "audio/"),
		strings.HasPrefix(contentType, "video/"),
		strings.Contains(contentType, "octet-stream"),
		strings.Contains(contentType, "application/pdf"),
		strings.Contains(contentType, "application/zip"),
		strings.Contains(contentType, "application/gzip"),
		strings.Contains(contentType, "application/wasm"):
		return "binary"
	}
	if isLikelyBinary(peek) {
		return "binary"
	}
	if looksLikeNDJSON(trimmed) {
		return "ndjson"
	}
	if len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[') {
		return "json"
	}
	lower := bytes.ToLower(trimmed)
	if bytes.HasPrefix(lower, []byte("<!doctype html")) || bytes.HasPrefix(lower, []byte("<html")) {
		return "html"
	}
	if bytes.HasPrefix(lower, []byte("<?xml")) || bytes.HasPrefix(lower, []byte("<rss")) || bytes.HasPrefix(lower, []byte("<feed")) || bytes.HasPrefix(lower, []byte("<urlset")) || bytes.HasPrefix(lower, []byte("<svg")) {
		return "xml"
	}
	if bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:")) {
		return "sse"
	}
	if isLikelyCSV(trimmed) {
		return "csv"
	}
	return "text"
}

func looksLikeNDJSON(trimmed []byte) bool {
	if len(trimmed) < 5 || trimmed[0] != '{' {
		return false
	}
	nl := bytes.IndexByte(trimmed, '\n')
	if nl <= 0 || nl >= len(trimmed)-1 {
		return false
	}
	line1 := bytes.TrimSpace(trimmed[:nl])
	rest := bytes.TrimSpace(trimmed[nl+1:])
	if len(line1) < 2 || line1[len(line1)-1] != '}' || len(rest) == 0 || rest[0] != '{' {
		return false
	}
	return json.Valid(line1)
}

func isLikelyBinary(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	nonText := 0
	for _, c := range b {
		if c == 0 {
			return true
		}
		if c < 0x09 || (c > 0x0d && c < 0x20) {
			nonText++
		}
	}
	return float64(nonText)/float64(len(b)) > 0.15
}

func readTextPreview(r io.Reader, maxChars int) string {
	if maxChars <= 0 {
		maxChars = 2000
	}
	buf, _ := io.ReadAll(io.LimitReader(r, int64(maxChars)+1))
	s := strings.TrimSpace(string(buf))
	if len(buf) > maxChars {
		s = SafeUTF8Slice(s, maxChars) + "..."
	}
	return s
}

// GrepOptions configures streaming body search.
type GrepOptions struct {
	MaxMatches int
	Regex      bool // strict RE2 regex mode (returns compile error on invalid syntax)
	Fixed      bool // literal case-insensitive substring mode (no regex)
}

// GrepStream searches a cached body in O(1) memory, handling arbitrarily long lines
// (including >1MB minified single-line JSON) without hitting bufio.Scanner limits.
// By default it supports case-insensitive Go RE2 regex (including alternation like `a|b`)
// with automatic fallback to literal substring on invalid regex syntax or URL literals.
func GrepStream(r io.Reader, pattern string, maxMatches int) ([]string, int) {
	matches, total, _ := GrepStreamWithOptions(r, pattern, GrepOptions{MaxMatches: maxMatches})
	return matches, total
}

// GrepStreamWithOptions performs streaming grep with explicit regex/fixed control.
func GrepStreamWithOptions(r io.Reader, pattern string, opts GrepOptions) ([]string, int, error) {
	maxMatches := opts.MaxMatches
	if maxMatches <= 0 {
		maxMatches = 20
	}
	if pattern == "" {
		return nil, 0, nil
	}

	var re *regexp.Regexp
	if !opts.Fixed {
		useRegex := opts.Regex
		if !useRegex {
			// Treat bare URLs without alternation as literal so `?query=1` matches verbatim.
			isBareURL := (strings.HasPrefix(pattern, "http://") || strings.HasPrefix(pattern, "https://")) && !strings.Contains(pattern, "|")
			if !isBareURL && len(pattern) <= 1024 {
				useRegex = true
			}
		}
		if useRegex {
			if len(pattern) > 1024 {
				return nil, 0, fmt.Errorf("grep regex pattern too long (%d > 1024 bytes)", len(pattern))
			}
			compiled, err := regexp.Compile("(?i)" + pattern)
			if err != nil {
				if opts.Regex {
					return nil, 0, fmt.Errorf("invalid grep regex %q: %w", pattern, err)
				}
				// Auto mode falls back gracefully to literal substring on malformed regex (e.g. "[unclosed").
			} else {
				re = compiled
			}
		}
	}

	br := bufio.NewReaderSize(r, 64*1024)
	lowerPat := strings.ToLower(pattern)
	patLen := len(lowerPat)

	var matches []string
	total := 0
	lineNum := 1
	const chunkSize = 64 * 1024
	const snippetContext = 80
	overlap := patLen + snippetContext
	if re != nil && overlap < 256 {
		overlap = 256
	}
	if overlap < 128 {
		overlap = 128
	}

	emitLineMatches := func(lineStr string, ln int, maxEnd int) {
		if re != nil {
			pos := 0
			for pos <= len(lineStr) {
				loc := re.FindStringIndex(lineStr[pos:])
				if loc == nil {
					break
				}
				absStart := pos + loc[0]
				absEnd := pos + loc[1]
				if maxEnd >= 0 && absStart >= maxEnd {
					break
				}
				total++
				matchLen := absEnd - absStart
				if matchLen < 1 {
					matchLen = 1
				}
				if len(matches) < maxMatches {
					matches = append(matches, fmt.Sprintf("L%d: %s", ln, formatGrepSnippet(lineStr, absStart, matchLen)))
				}
				if absEnd > pos {
					pos = absEnd
				} else {
					_, sz := utf8.DecodeRuneInString(lineStr[pos:])
					if sz <= 0 {
						sz = 1
					}
					pos += sz
				}
			}
			return
		}

		lowerLine := strings.ToLower(lineStr)
		// If Unicode case folding changed byte length (e.g. U+0130), slice from lowerLine so offsets always align.
		src := lineStr
		if len(lowerLine) != len(lineStr) {
			src = lowerLine
		}
		pos := 0
		for pos <= len(lowerLine) {
			idx := strings.Index(lowerLine[pos:], lowerPat)
			if idx < 0 {
				break
			}
			absIdx := pos + idx
			if maxEnd >= 0 && absIdx >= maxEnd {
				break
			}
			total++
			if len(matches) < maxMatches {
				matches = append(matches, fmt.Sprintf("L%d: %s", ln, formatGrepSnippet(src, absIdx, patLen)))
			}
			pos = absIdx + patLen
		}
	}

	var carry []byte
	buf := make([]byte, chunkSize)
	for {
		n, err := br.Read(buf)
		if n > 0 {
			data := buf[:n]
			// Process newline-delimited segments; handle arbitrarily long lines via sliding window.
			for len(data) > 0 {
				nl := bytes.IndexByte(data, '\n')
				var seg []byte
				endedLine := false
				if nl >= 0 {
					seg = data[:nl]
					data = data[nl+1:]
					endedLine = true
				} else {
					seg = data
					data = nil
				}

				combined := make([]byte, 0, len(carry)+len(seg))
				combined = append(combined, carry...)
				combined = append(combined, seg...)
				carry = nil

				if endedLine {
					lineStr := strings.TrimRight(string(combined), "\r")
					emitLineMatches(lineStr, lineNum, -1)
					lineNum++
				} else {
					// Partial very long line: search complete chunks while keeping overlap for boundary matches.
					if len(combined) > chunkSize {
						emitLineMatches(string(combined), lineNum, len(combined)-overlap)
						tailStart := len(combined) - overlap
						if tailStart < 0 {
							tailStart = 0
						}
						// Align tailStart to a valid UTF-8 rune boundary so multi-byte chars aren't split.
						for tailStart < len(combined) && (combined[tailStart]&0xC0) == 0x80 {
							tailStart++
						}
						carry = append([]byte(nil), combined[tailStart:]...)
					} else {
						carry = combined
					}
				}
			}
		}
		if err != nil {
			if len(carry) > 0 {
				lineStr := strings.TrimRight(string(carry), "\r")
				emitLineMatches(lineStr, lineNum, -1)
			}
			break
		}
	}
	return matches, total, nil
}

func formatGrepSnippet(line string, matchIdx, patLen int) string {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) <= 200 {
		return trimmed
	}
	// Center a ±80-byte window around matchIdx so minified lines (e.g. single-line <head>) always show the match!
	start := matchIdx - 80
	if start < 0 {
		start = 0
	}
	for start < len(line) && (line[start]&0xC0) == 0x80 {
		start++
	}
	end := matchIdx + patLen + 80
	if end > len(line) {
		end = len(line)
	}
	snippet := SafeUTF8Slice(line[start:end], end-start)
	snippet = strings.TrimSpace(snippet)
	if start > 0 {
		snippet = "..." + snippet
	}
	if end < len(line) {
		snippet += "..."
	}
	return snippet
}

func pickedValueCount(val any) int {
	if val == nil {
		return 0
	}
	if arr, ok := val.([]any); ok {
		return len(arr)
	}
	return 1
}

// ParseLinesRange parses `--lines` specs like "10:40", ":25", "50:", or "20".
func ParseLinesRange(spec string) (int, int, error) {
	spec = strings.TrimSpace(spec)
	if loStr, hiStr, ok := strings.Cut(spec, ":"); ok {
		lo, hi := 1, 0
		if strings.TrimSpace(loStr) != "" {
			v, err := strconv.Atoi(strings.TrimSpace(loStr))
			if err != nil || v < 1 {
				return 0, 0, fmt.Errorf("invalid --lines start %q", loStr)
			}
			lo = v
		}
		if strings.TrimSpace(hiStr) != "" {
			v, err := strconv.Atoi(strings.TrimSpace(hiStr))
			if err != nil || v < lo {
				return 0, 0, fmt.Errorf("invalid --lines end %q", hiStr)
			}
			hi = v
		}
		return lo, hi, nil
	}
	n, err := strconv.Atoi(spec)
	if err != nil || n < 1 {
		return 0, 0, fmt.Errorf("invalid --lines %q (want start:end, e.g. 10:40)", spec)
	}
	return 1, n, nil
}

// SliceLines streams r in O(1) RAM and returns 1-indexed lines [start..end] (end <= 0 means until EOF or maxLines),
// plus the total line count in the stream.
func SliceLines(r io.Reader, start, end int) ([]string, int) {
	if start < 1 {
		start = 1
	}
	br := bufio.NewReaderSize(r, 64*1024)
	var out []string
	lineNum := 0
	for {
		inRange := lineNum+1 >= start && (end <= 0 || lineNum+1 <= end) && len(out) < 400
		capBytes := 1
		if inRange {
			capBytes = 1024
		}
		raw, trunc, err := readLineBounded(br, capBytes)
		if errors.Is(err, io.EOF) {
			break
		}
		lineNum++
		if inRange {
			trimmed := string(raw)
			if len(trimmed) > 400 {
				trimmed = SafeUTF8Slice(trimmed, 397) + "..."
			} else if trunc {
				trimmed += "..."
			}
			out = append(out, fmt.Sprintf("L%d: %s", lineNum, trimmed))
		}
		if err != nil {
			break
		}
	}
	return out, lineNum
}

// TailLines returns the last n lines from r in O(n) bounded memory plus total line count.
func TailLines(r io.Reader, n int) ([]string, int) {
	if n <= 0 {
		n = 20
	}
	if n > 400 {
		n = 400
	}
	br := bufio.NewReaderSize(r, 64*1024)
	ring := make([]string, 0, n)
	lineNum := 0
	for {
		raw, trunc, err := readLineBounded(br, 1024)
		if errors.Is(err, io.EOF) {
			break
		}
		lineNum++
		trimmed := string(raw)
		if len(trimmed) > 400 {
			trimmed = SafeUTF8Slice(trimmed, 397) + "..."
		} else if trunc {
			trimmed += "..."
		}
		entry := fmt.Sprintf("L%d: %s", lineNum, trimmed)
		if len(ring) < n {
			ring = append(ring, entry)
		} else {
			copy(ring, ring[1:])
			ring[n-1] = entry
		}
		if err != nil {
			break
		}
	}
	return ring, lineNum
}

// FormatSetCookies parses Set-Cookie headers into a compact, secret-safe attribute table
// (name, domain, path, flags: HttpOnly/Secure/SameSite/Max-Age) for auth debugging.
func FormatSetCookies(headers map[string][]string) string {
	var rawCookies []string
	for k, vals := range headers {
		if strings.EqualFold(k, "Set-Cookie") {
			rawCookies = append(rawCookies, vals...)
		}
	}
	if len(rawCookies) == 0 {
		return "cookies: (none)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "cookies (%d): name | attrs", len(rawCookies))
	for _, sc := range rawCookies {
		parts := strings.Split(sc, ";")
		name := strings.TrimSpace(parts[0])
		if eq := strings.IndexByte(name, '='); eq > 0 {
			name = strings.TrimSpace(name[:eq])
		}
		name = security.StripANSI(name)
		var attrs []string
		for _, p := range parts[1:] {
			p = security.StripANSI(strings.TrimSpace(p))
			if p != "" {
				attrs = append(attrs, p)
			}
		}
		attrStr := "-"
		if len(attrs) > 0 {
			attrStr = strings.Join(attrs, "; ")
		}
		fmt.Fprintf(&b, "\n  %s | %s", name, attrStr)
	}
	return b.String()
}

// EstimateRawTokens returns the single canonical estimate of raw curl -i tokens for a response
// (shared across CLI, MCP, and TUI to prevent metric drift).
func EstimateRawTokens(bodySize int64, headers map[string][]string) int64 {
	hdrBytes := int64(32) // status line
	for k, vals := range headers {
		for _, v := range vals {
			hdrBytes += int64(len(k) + len(v) + 4)
		}
	}
	return int64(float64(bodySize+hdrBytes) / 3.8)
}

// FormatPickedCompact renders flat arrays of homogeneous objects as a token-efficient
// pipe-delimited table (saving 45-60% tokens over repeated JSON keys/quotes).
func FormatPickedCompact(val any) string {
	return FormatPickedCompactOrdered(val, nil)
}

// FormatPickedCompactOrdered formats a picked value, preserving colOrder if provided.
func FormatPickedCompactOrdered(val any, colOrder []string) string {
	arr, ok := val.([]any)
	if ok && len(arr) >= 2 {
		if tbl, ok := tryFormatTable(arr, colOrder); ok {
			return tbl
		}
	}
	b, err := json.Marshal(val)
	if err != nil {
		return fmt.Sprint(val)
	}
	return string(b)
}

func tryFormatTable(arr []any, colOrder []string) (string, bool) {
	colSet := make(map[string]bool)
	for _, elem := range arr {
		m, ok := elem.(map[string]any)
		if !ok || len(m) == 0 || len(m) > 10 {
			return "", false
		}
		for k, v := range m {
			// Only use table mode for flat scalar cells so nothing loses structure.
			switch x := v.(type) {
			case map[string]any, []any:
				return "", false
			case string:
				if len(x) > 80 || strings.ContainsAny(x, "|\n\r") {
					return "", false
				}
			}
			colSet[k] = true
		}
	}
	if len(colSet) == 0 || len(colSet) > 10 {
		return "", false
	}
	cols := make([]string, 0, len(colSet))
	added := make(map[string]bool, len(colSet))
	// Preserve caller's explicit `{a,b,c}` projection order first.
	for _, c := range colOrder {
		if colSet[c] && !added[c] {
			cols = append(cols, c)
			added[c] = true
		}
	}
	var rest []string
	for k := range colSet {
		if !added[k] {
			rest = append(rest, k)
		}
	}
	for i := 0; i < len(rest); i++ {
		for j := i + 1; j < len(rest); j++ {
			if (rest[j] == "id" && rest[i] != "id") || (rest[i] != "id" && rest[j] != "id" && rest[j] < rest[i]) {
				rest[i], rest[j] = rest[j], rest[i]
			}
		}
	}
	cols = append(cols, rest...)

	var b strings.Builder
	b.WriteString(strings.Join(cols, " | "))
	for _, elem := range arr {
		m := elem.(map[string]any)
		b.WriteByte('\n')
		for i, col := range cols {
			if i > 0 {
				b.WriteString(" | ")
			}
			v, exists := m[col]
			if !exists || v == nil {
				b.WriteString("-")
				continue
			}
			b.WriteString(fmt.Sprint(v))
		}
	}
	return b.String(), true
}
